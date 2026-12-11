package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const statusLifetime = 24 * time.Hour

type statusUpdate struct {
	ID         string    `json:"id"`
	SenderID   string    `json:"sender_id"`
	SenderName string    `json:"sender_name,omitempty"`
	PostedAt   time.Time `json:"posted_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	FromMe     bool      `json:"from_me"`
	Kind       string    `json:"kind"`
	Text       string    `json:"text,omitempty"`

	revoked bool
}

type statusListResult struct {
	Statuses []statusUpdate `json:"statuses"`
}

type statusPostArgs struct {
	Text string `json:"text" jsonschema:"text to publish to the linked account's current WhatsApp Status audience"`
}

func (a *archive) initStatuses(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS status_updates (
			account TEXT NOT NULL,
			sender_id TEXT NOT NULL,
			id TEXT NOT NULL,
			sender_name TEXT NOT NULL,
			posted_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			from_me INTEGER NOT NULL,
			kind TEXT NOT NULL,
			body TEXT NOT NULL,
			revoked INTEGER NOT NULL,
			PRIMARY KEY (account, sender_id, id)
		) WITHOUT ROWID;
		CREATE INDEX IF NOT EXISTS status_updates_expiry ON status_updates(expires_at);
	`)
	return err
}

func (a *archive) purgeExpiredStatuses(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if _, err := a.db.ExecContext(ctx, "DELETE FROM status_updates WHERE expires_at <= ?", time.Now().Unix()); err != nil && ctx.Err() == nil {
			log.Print("Could not purge expired WhatsApp Status updates")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *archive) saveStatus(ctx context.Context, account string, status statusUpdate) error {
	if account == "" || !status.ExpiresAt.After(time.Now()) {
		return nil
	}
	if status.FromMe {
		status.SenderID = account
	}
	_, err := a.db.ExecContext(ctx, `
		INSERT INTO status_updates (account, sender_id, id, sender_name, posted_at, expires_at, from_me, kind, body, revoked)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (account, sender_id, id) DO UPDATE SET
			body = '', kind = '', revoked = 1, expires_at = MAX(status_updates.expires_at, excluded.expires_at)
		WHERE excluded.revoked = 1
	`, account, status.SenderID, status.ID, status.SenderName, status.PostedAt.Unix(), status.ExpiresAt.Unix(),
		status.FromMe, status.Kind, status.Text, status.revoked)
	return err
}

func (a *archive) listStatuses(ctx context.Context, account string, page pageArgs) ([]statusUpdate, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT id, sender_id, sender_name, posted_at, expires_at, from_me, kind, body
		FROM status_updates
		WHERE account = ? AND revoked = 0 AND expires_at > ?
		ORDER BY posted_at DESC, sender_id, id LIMIT ? OFFSET ?
	`, account, time.Now().Unix(), page.Limit, page.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]statusUpdate, 0, page.Limit)
	for rows.Next() {
		var status statusUpdate
		var postedAt, expiresAt int64
		if err := rows.Scan(&status.ID, &status.SenderID, &status.SenderName, &postedAt, &expiresAt,
			&status.FromMe, &status.Kind, &status.Text); err != nil {
			return nil, err
		}
		status.PostedAt = time.Unix(postedAt, 0).UTC()
		status.ExpiresAt = time.Unix(expiresAt, 0).UTC()
		items = append(items, status)
	}
	return items, rows.Err()
}

func (b *bridge) cacheStatusEvent(ctx context.Context, account string, evt *events.Message) {
	status, ok := parseStatusEvent(evt)
	if ok {
		if err := b.archive.saveStatus(ctx, account, status); err != nil && ctx.Err() == nil {
			log.Print("Could not cache a WhatsApp Status update")
		}
	}
}

func parseStatusEvent(evt *events.Message) (statusUpdate, bool) {
	info := evt.Info
	if info.Chat != types.StatusBroadcastJID || info.ID == "" || info.Timestamp.Unix() <= 0 ||
		(!info.IsFromMe && info.Sender.IsEmpty()) || evt.IsViewOnce {
		return statusUpdate{}, false
	}
	status := statusUpdate{
		ID:         info.ID,
		SenderID:   info.Sender.ToNonAD().String(),
		SenderName: info.PushName,
		PostedAt:   info.Timestamp.UTC(),
		ExpiresAt:  info.Timestamp.Add(statusLifetime).UTC(),
		FromMe:     info.IsFromMe,
	}
	if evt.SourceWebMsg.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE {
		status.revoked = true
		return status, true
	}
	content := evt.Message
	if protocol := content.GetProtocolMessage(); protocol != nil {
		if protocol.GetType() != waE2E.ProtocolMessage_REVOKE || protocol.GetKey().GetID() == "" {
			return statusUpdate{}, false
		}
		status.ID = protocol.GetKey().GetID()
		status.revoked = true
		return status, true
	}
	var infoContext *waE2E.ContextInfo
	switch {
	case content.GetConversation() != "":
		status.Kind, status.Text = "text", content.GetConversation()
	case content.GetExtendedTextMessage() != nil:
		part := content.GetExtendedTextMessage()
		if part.GetViewOnce() || strings.TrimSpace(part.GetText()) == "" {
			return statusUpdate{}, false
		}
		status.Kind, status.Text, infoContext = "text", part.GetText(), part.GetContextInfo()
	case content.GetImageMessage() != nil:
		part := content.GetImageMessage()
		if part.GetViewOnce() {
			return statusUpdate{}, false
		}
		status.Kind, status.Text, infoContext = "image", part.GetCaption(), part.GetContextInfo()
	case content.GetVideoMessage() != nil:
		part := content.GetVideoMessage()
		if part.GetViewOnce() {
			return statusUpdate{}, false
		}
		status.Kind, status.Text, infoContext = "video", part.GetCaption(), part.GetContextInfo()
	case content.GetAudioMessage() != nil:
		status.Kind, infoContext = "audio", content.GetAudioMessage().GetContextInfo()
	default:
		return statusUpdate{}, false
	}
	if expiresIn := time.Duration(infoContext.GetExpiration()) * time.Second; expiresIn > 0 && expiresIn < statusLifetime {
		status.ExpiresAt = status.PostedAt.Add(expiresIn)
	}
	if timestamp := evt.SourceWebMsg.GetEphemeralExpirationTimestamp(); timestamp > 0 {
		expiry := time.Unix(int64(timestamp), 0).UTC()
		if expiry.Before(status.ExpiresAt) {
			status.ExpiresAt = expiry
		}
	}
	return status, true
}

func (b *bridge) addStatusReadTool(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "whatsapp_list_statuses",
		Description: "List unexpired WhatsApp Status updates received by the linked device, including text, captions and media type. This does not mark them as viewed.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args pageArgs) (*mcp.CallToolResult, statusListResult, error) {
		account, page, err := b.queryArgs(args)
		if err != nil {
			return nil, statusListResult{}, err
		}
		items, err := b.archive.listStatuses(ctx, account, page)
		if err != nil {
			return nil, statusListResult{}, errors.New("could not read cached WhatsApp Status updates")
		}
		return nil, statusListResult{Statuses: items}, nil
	})
}

func (b *bridge) addStatusPostTool(server *mcp.Server, send messageSender) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "whatsapp_post_status",
		Description: "Publish a text Status immediately to the linked WhatsApp account's current Status audience. Use only with the user's authorization to post the supplied text.",
		Annotations: writeTool,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args statusPostArgs) (*mcp.CallToolResult, sendMessageResult, error) {
		if strings.TrimSpace(args.Text) == "" {
			return nil, sendMessageResult{}, errors.New("text must contain a status")
		}
		account := b.linkedAccount()
		if account == "" {
			return nil, sendMessageResult{}, errors.New("WhatsApp is unlinked")
		}
		result, err := send(ctx, types.StatusBroadcastJID, &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text:           &args.Text,
				TextArgb:       new(uint32(0xFFFFFFFF)),
				BackgroundArgb: new(uint32(0xFF075E54)),
				Font:           waE2E.ExtendedTextMessage_SYSTEM.Enum(),
			},
		})
		if err != nil {
			return nil, sendMessageResult{}, err
		}
		if err := b.archive.saveStatus(ctx, account, statusUpdate{
			ID: result.MessageID, FromMe: true, Kind: "text", Text: args.Text,
			PostedAt: result.Timestamp, ExpiresAt: result.Timestamp.Add(statusLifetime),
		}); err != nil && ctx.Err() == nil {
			log.Print("Could not cache the posted WhatsApp Status")
		}
		return nil, result, nil
	})
}
