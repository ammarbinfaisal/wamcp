package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type bridge struct {
	archive       *archive
	client        *whatsmeow.Client
	handler       uint32
	captureStatus bool

	mu      sync.RWMutex
	account string
}

func newBridge(ctx context.Context, a *archive, captureStatus bool) (*bridge, error) {
	if captureStatus {
		if err := a.initStatuses(ctx); err != nil {
			return nil, fmt.Errorf("initialize WhatsApp Status cache: %w", err)
		}
	}
	container := sqlstore.NewWithDB(a.db, "sqlite", nil)
	if err := container.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("upgrade WhatsApp store: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("read WhatsApp linked device: %w", err)
	}
	b := &bridge{archive: a, client: whatsmeow.NewClient(device, nil), captureStatus: captureStatus}
	b.client.InitialAutoReconnect = true
	b.setAccount(device.GetJID())
	b.handler = b.client.AddEventHandler(func(evt any) { b.onEvent(ctx, evt) })
	if captureStatus {
		go a.purgeExpiredStatuses(ctx)
	}
	return b, nil
}

func (b *bridge) close() {
	b.client.Disconnect()
	b.client.RemoveEventHandler(b.handler)
}

func (b *bridge) setAccount(id types.JID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.account = ""
	if !id.IsEmpty() {
		b.account = id.ToNonAD().String()
	}
}

func (b *bridge) linkedAccount() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.account
}

func (b *bridge) sendText(ctx context.Context, recipient types.JID, text string) (sendMessageResult, error) {
	return b.sendPayload(ctx, recipient, &waE2E.Message{Conversation: &text})
}

func (b *bridge) sendPayload(ctx context.Context, recipient types.JID, payload *waE2E.Message) (sendMessageResult, error) {
	if b.linkedAccount() == "" || !b.client.IsLoggedIn() {
		return sendMessageResult{}, errors.New("WhatsApp is disconnected")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	response, err := b.client.SendMessage(ctx, recipient, payload, whatsmeow.SendRequestExtra{
		CheckPermissions: true,
	})
	switch {
	case errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp):
		return sendMessageResult{}, errors.New("the recipient could not be found on WhatsApp")
	case errors.Is(err, whatsmeow.ErrNoPermissionInGroup):
		return sendMessageResult{}, errors.New("this account does not have permission to send messages in that group")
	case err != nil:
		return sendMessageResult{}, errors.New("WhatsApp did not confirm the send. Check the chat before trying again.")
	}
	return sendMessageResult{
		MessageID: response.ID,
		ChatID:    response.Chat.String(),
		Timestamp: response.Timestamp.UTC(),
	}, nil
}

func (b *bridge) connect(ctx context.Context, pairPhone, pairQR bool, qrFile string) error {
	if qrFile != "" {
		defer os.Remove(qrFile)
	}
	if b.linkedAccount() != "" {
		return b.client.ConnectContext(ctx)
	}
	if !pairPhone && !pairQR && qrFile == "" {
		return errors.New("WhatsApp is unlinked. Run with --pair or --pair-qr in the terminal")
	}

	var number string
	if pairPhone {
		fmt.Print("WhatsApp number with country code: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return fmt.Errorf("read phone number: %w", err)
		}
		number = strings.TrimSpace(line)
		digits := strings.TrimPrefix(number, "+")
		if len(digits) < 7 || len(digits) > 15 || digits[0] == '0' || strings.ContainsFunc(digits, func(r rune) bool {
			return r < '0' || r > '9'
		}) {
			return errors.New("enter an international WhatsApp number with its country code")
		}
	}
	qr, err := b.client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := b.client.ConnectContext(ctx); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case item, open := <-qr:
			if !open {
				return errors.New("WhatsApp closed the pairing session")
			}
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				if pairQR || qrFile != "" {
					q, err := qrcode.New(item.Code, qrcode.Low)
					if err != nil {
						return err
					}
					if qrFile == "" {
						fmt.Println(q.ToSmallString(false))
					} else if err := writePairQR(q, qrFile); err != nil {
						return fmt.Errorf("write linking QR: %w", err)
					}
				} else if number != "" {
					code, err := b.client.PairPhone(ctx, number, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
					if err != nil {
						return fmt.Errorf("request WhatsApp linking code: %w", err)
					}
					fmt.Printf("In WhatsApp, open Linked devices > Link a device > Link with phone number instead. Enter %s\n", code)
					number = ""
				}
			case whatsmeow.QRChannelSuccess.Event:
				return nil
			default:
				if item.Error != nil {
					return fmt.Errorf("WhatsApp pairing failed: %w", item.Error)
				}
				return fmt.Errorf("WhatsApp pairing ended: %s", item.Event)
			}
		}
	}
}

func writePairQR(code *qrcode.QRCode, path string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".pairing-*.png")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encodeErr := code.Write(360, file)
	if err := file.Close(); err != nil {
		return err
	}
	if encodeErr != nil {
		return encodeErr
	}
	return os.Rename(file.Name(), path)
}

func (b *bridge) onEvent(ctx context.Context, event any) {
	switch evt := event.(type) {
	case *events.PairSuccess:
		b.setAccount(evt.ID)
		log.Print("WhatsApp device linked")
	case *events.Connected:
		log.Print("WhatsApp connected")
	case *events.Disconnected:
		log.Print("WhatsApp disconnected")
	case *events.LoggedOut:
		b.setAccount(types.EmptyJID)
		log.Print("WhatsApp unlinked. Restart with --pair to relink.")
	case *events.StreamReplaced:
		log.Print("WhatsApp session moved to another process")
	case *events.ClientOutdated:
		log.Print("WhatsApp rejected this client version")
	case *events.Message:
		account := b.linkedAccount()
		if b.captureStatus && evt.Info.Chat == types.StatusBroadcastJID {
			b.cacheStatusEvent(ctx, account, evt)
			return
		}
		m, ok := archiveMessage(evt)
		if account != "" && ok {
			if _, err := b.archive.db.ExecContext(ctx, saveMessage, m.values(account)...); err != nil && ctx.Err() == nil {
				log.Print("Could not save a WhatsApp message")
			}
		}
	case *events.HistorySync:
		b.importHistory(ctx, evt.Data)
	}
}

func (b *bridge) importHistory(ctx context.Context, data *waHistorySync.HistorySync) {
	account := b.linkedAccount()
	if account == "" {
		return
	}
	if b.captureStatus {
		for _, web := range data.GetStatusV3Messages() {
			if web == nil || web.GetKey().GetRemoteJID() != types.StatusBroadcastJID.String() {
				continue
			}
			if evt, err := b.client.ParseWebMessage(types.StatusBroadcastJID, web); err == nil {
				b.cacheStatusEvent(ctx, account, evt)
			}
		}
	}
	for _, conversation := range data.GetConversations() {
		chat, err := types.ParseJID(conversation.GetID())
		if err != nil || !supportedChat(chat) {
			continue
		}
		name := conversation.GetDisplayName()
		if name == "" {
			name = conversation.GetName()
		}
		messages := make([]message, 0, len(conversation.GetMessages()))
		for _, item := range conversation.GetMessages() {
			web := item.GetMessage()
			if web == nil || web.GetMessageTimestamp() == 0 || web.GetEphemeralExpirationTimestamp() != 0 {
				continue
			}
			// History in a disappearing-message chat may omit the per-message wrapper.
			if conversation.GetEphemeralExpiration() != 0 && web.GetMessageStubType() != waWeb.WebMessageInfo_REVOKE {
				continue
			}
			evt, err := b.client.ParseWebMessage(chat, web)
			if err != nil {
				continue
			}
			if m, ok := archiveMessage(evt); ok {
				messages = append(messages, m)
			}
		}
		if err := b.archive.addHistory(ctx, account, chat.ToNonAD().String(), name, messages); err != nil {
			if ctx.Err() == nil {
				log.Print("Could not import WhatsApp conversation history")
			}
			return
		}
	}
}

func supportedChat(id types.JID) bool {
	return id.User != "" && (id.Server == types.DefaultUserServer || id.Server == types.HiddenUserServer || id.Server == types.GroupServer)
}

func archiveMessage(evt *events.Message) (message, bool) {
	info := evt.Info
	if !supportedChat(info.Chat) || info.ID == "" || info.Timestamp.IsZero() || evt.IsEphemeral || evt.IsViewOnce {
		return message{}, false
	}
	m := message{
		ChatID:     info.Chat.ToNonAD().String(),
		ID:         info.ID,
		SenderID:   info.Sender.ToNonAD().String(),
		SenderName: info.PushName,
		Time:       info.Timestamp,
		FromMe:     info.IsFromMe,
	}
	content := evt.Message
	protocol := content.GetProtocolMessage()
	if evt.SourceWebMsg.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE {
		m.revoked = true
		return m, true
	}
	if protocol != nil {
		key := protocol.GetKey()
		if key.GetID() == "" {
			return message{}, false
		}
		m.ID = key.GetID()
		switch protocol.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			m.revoked = true
			return m, true
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			content = protocol.GetEditedMessage()
			m.changedAt = protocol.GetTimestampMS()
			if m.changedAt == 0 {
				m.changedAt = info.Timestamp.UnixMilli()
			}
		default:
			return message{}, false
		}
	} else if evt.IsEdit {
		// ParseWebMessage unwraps historical edits before returning them.
		m.changedAt = info.Timestamp.UnixMilli()
	}
	if content.GetImageMessage().GetViewOnce() || content.GetVideoMessage().GetViewOnce() || content.GetExtendedTextMessage().GetViewOnce() {
		return message{}, false
	}
	m.Text = messageText(content)
	m.media = messageAttachment(content)
	return m, m.Text != "" || m.media != nil
}

func messageText(msg *waE2E.Message) string {
	type textPart struct {
		body string
		info *waE2E.ContextInfo
	}
	for _, part := range []textPart{
		{msg.GetConversation(), nil},
		{msg.GetExtendedTextMessage().GetText(), msg.GetExtendedTextMessage().GetContextInfo()},
		{msg.GetImageMessage().GetCaption(), msg.GetImageMessage().GetContextInfo()},
		{msg.GetVideoMessage().GetCaption(), msg.GetVideoMessage().GetContextInfo()},
		{msg.GetDocumentMessage().GetCaption(), msg.GetDocumentMessage().GetContextInfo()},
	} {
		if strings.TrimSpace(part.body) != "" && part.info.GetExpiration() == 0 {
			return part.body
		}
	}
	return ""
}
