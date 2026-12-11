package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type archive struct{ db *sql.DB }

type message struct {
	ChatID     string          `json:"chat_id"`
	ID         string          `json:"id"`
	SenderID   string          `json:"sender_id"`
	SenderName string          `json:"sender_name,omitempty"`
	Time       time.Time       `json:"timestamp"`
	FromMe     bool            `json:"from_me"`
	Text       string          `json:"text"`
	Attachment *attachmentInfo `json:"attachment,omitempty"`

	changedAt int64
	revoked   bool
	media     *attachmentRef
}

type chat struct {
	ID       string    `json:"id"`
	Name     string    `json:"name,omitempty"`
	LastAt   time.Time `json:"last_message_at"`
	Messages int       `json:"message_count"`
}

type pageArgs struct {
	Limit  int `json:"limit,omitempty" jsonschema:"number of items to return, default 20 and maximum 100"`
	Offset int `json:"offset,omitempty" jsonschema:"number of items to skip, default 0"`
}

func (p pageArgs) validate() (pageArgs, error) {
	if p.Limit == 0 {
		p.Limit = 20
	}
	if p.Limit < 0 || p.Limit > 100 || p.Offset < 0 {
		return pageArgs{}, errors.New("limit must be 1–100 and offset must be nonnegative")
	}
	return p, nil
}

func openArchive(ctx context.Context, dir string) (*archive, error) {
	path, err := filepath.Abs(filepath.Join(dir, "whatsapp.db"))
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: path}
	uri.RawQuery = url.Values{
		"_pragma": {"foreign_keys(1)", "busy_timeout(5000)", "journal_mode(WAL)"},
	}.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS messages (
			account TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			id TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			sender_name TEXT NOT NULL,
			sent_at INTEGER NOT NULL,
			from_me INTEGER NOT NULL,
			body TEXT NOT NULL,
			attachment BLOB,
			changed_at INTEGER NOT NULL,
			revoked INTEGER NOT NULL,
			PRIMARY KEY (account, chat_id, id)
		) WITHOUT ROWID;
		CREATE INDEX IF NOT EXISTS messages_by_chat
			ON messages(account, chat_id, sent_at DESC, id DESC) WHERE revoked = 0;
		CREATE INDEX IF NOT EXISTS messages_by_time
			ON messages(account, sent_at DESC, chat_id DESC, id DESC) WHERE revoked = 0;
		CREATE TABLE IF NOT EXISTS chat_names (
			account TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			name TEXT NOT NULL,
			PRIMARY KEY (account, chat_id)
		) WITHOUT ROWID;
	`)
	if err != nil {
		db.Close()
		return nil, err
	}
	var hasAttachment bool
	err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('messages') WHERE name = 'attachment')").Scan(&hasAttachment)
	if err == nil && !hasAttachment {
		_, err = db.ExecContext(ctx, "ALTER TABLE messages ADD COLUMN attachment BLOB")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &archive{db: db}, nil
}

const saveMessage = `
	INSERT INTO messages (account, chat_id, id, sender_id, sender_name, sent_at, from_me, body, changed_at, revoked, attachment)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (account, chat_id, id) DO UPDATE SET
		body = excluded.body,
		changed_at = excluded.changed_at,
		revoked = excluded.revoked,
		attachment = excluded.attachment
	WHERE messages.revoked = 0
		AND (excluded.revoked = 1 OR excluded.changed_at > messages.changed_at
			OR (excluded.changed_at = messages.changed_at AND messages.attachment IS NULL AND excluded.attachment IS NOT NULL))
`

func (m message) values(account string) []any {
	return []any{account, m.ChatID, m.ID, m.SenderID, m.SenderName, m.Time.Unix(), m.FromMe, m.Text, m.changedAt, m.revoked, m.media}
}

func (a *archive) addHistory(ctx context.Context, account, chatID, name string, messages []message) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if name != "" {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO chat_names VALUES (?, ?, ?)
			ON CONFLICT (account, chat_id) DO UPDATE SET name = excluded.name
		`, account, chatID, name)
		if err != nil {
			return err
		}
	}
	stmt, err := tx.PrepareContext(ctx, saveMessage)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, m := range messages {
		if _, err := stmt.ExecContext(ctx, m.values(account)...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (a *archive) messageContent(ctx context.Context, account, chatID, messageID string) (string, *attachmentRef, error) {
	var body string
	var media attachmentRef
	err := a.db.QueryRowContext(ctx, `
		SELECT body, attachment FROM messages
		WHERE account = ? AND chat_id = ? AND id = ? AND revoked = 0
	`, account, chatID, messageID).Scan(&body, &media)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, errors.New("the source message is unavailable in the cache")
	}
	if err != nil {
		return "", nil, errors.New("could not read the source message")
	}
	if media.Kind == "" {
		return body, nil, nil
	}
	return body, &media, nil
}

func (a *archive) listChats(ctx context.Context, account string, page pageArgs) ([]chat, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT m.chat_id, COALESCE(n.name, ''), MAX(m.sent_at), COUNT(*)
		FROM messages m
		LEFT JOIN chat_names n ON n.account = m.account AND n.chat_id = m.chat_id
		WHERE m.account = ? AND m.revoked = 0
		GROUP BY m.chat_id
		ORDER BY MAX(m.sent_at) DESC, m.chat_id DESC LIMIT ? OFFSET ?
	`, account, page.Limit, page.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	chats := make([]chat, 0, page.Limit)
	for rows.Next() {
		var c chat
		var timestamp int64
		if err := rows.Scan(&c.ID, &c.Name, &timestamp, &c.Messages); err != nil {
			return nil, err
		}
		c.LastAt = time.Unix(timestamp, 0).UTC()
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

func (a *archive) listMessages(ctx context.Context, account, chatID, query string, page pageArgs) ([]message, error) {
	query = strings.TrimSpace(query)
	statement := `
		SELECT chat_id, id, sender_id, sender_name, sent_at, from_me, body, attachment
		FROM messages WHERE account = ? AND revoked = 0
	`
	args := []any{account}
	if chatID != "" {
		statement += " AND chat_id = ?"
		args = append(args, chatID)
	}
	if query != "" {
		statement += " AND instr(lower(body), lower(?)) > 0"
		args = append(args, query)
	}
	statement += " ORDER BY sent_at DESC, chat_id DESC, id DESC LIMIT ? OFFSET ?"
	args = append(args, page.Limit, page.Offset)
	rows, err := a.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := make([]message, 0, page.Limit)
	for rows.Next() {
		var m message
		var timestamp int64
		var media attachmentRef
		if err := rows.Scan(&m.ChatID, &m.ID, &m.SenderID, &m.SenderName, &timestamp, &m.FromMe, &m.Text, &media); err != nil {
			return nil, err
		}
		if media.Kind != "" {
			m.Attachment = &media.attachmentInfo
		}
		m.Time = time.Unix(timestamp, 0).UTC()
		messages = append(messages, m)
	}
	return messages, rows.Err()
}
