package main

import (
	"context"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestForwardAndStatusTools(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, err := openArchive(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	b, err := newBridge(ctx, a, true)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	b.setAccount(types.NewJID("owner", types.DefaultUserServer))
	account := b.linkedAccount()
	now := time.Now().UTC().Truncate(time.Second)
	notice := message{ChatID: "1234@g.us", ID: "notice", Time: now, Text: "Project notice"}
	if _, err := a.db.ExecContext(ctx, saveMessage, notice.values(account)...); err != nil {
		t.Fatal(err)
	}
	other := notice
	other.ID = "other-account"
	if _, err := a.db.ExecContext(ctx, saveMessage, other.values("another-account")...); err != nil {
		t.Fatal(err)
	}

	sender := types.NewJID("123", types.HiddenUserServer)
	b.cacheStatusEvent(ctx, account, fakeStatus("current", sender, now.Add(-time.Minute), false))
	b.cacheStatusEvent(ctx, account, fakeStatus("old", sender, now.Add(-25*time.Hour), false))
	b.cacheStatusEvent(ctx, "another-account", fakeStatus("private", sender, now, false))
	b.cacheStatusEvent(ctx, account, fakeStatus("once", sender, now, true))
	deleted := fakeStatus("revoked", sender, now, false)
	revokeEvent := fakeStatus("revoke-event", sender, now, false)
	revokeEvent.Message = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(),
		Key:  &waCommon.MessageKey{ID: new("revoked")},
	}}
	b.cacheStatusEvent(ctx, account, revokeEvent)
	b.cacheStatusEvent(ctx, account, deleted)

	type outbound struct {
		to      types.JID
		payload *waE2E.Message
	}
	sends := make(chan outbound, 3)
	send := func(_ context.Context, to types.JID, payload *waE2E.Message) (sendMessageResult, error) {
		sends <- outbound{to: to, payload: payload}
		return sendMessageResult{MessageID: "acknowledged", ChatID: to.String(), Timestamp: now}, nil
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: version}, nil)
	b.addForwardTool(server, send, nil)
	b.addStatusReadTool(server)
	b.addStatusPostTool(server, send)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: version}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args any, wantError bool) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError != wantError {
			t.Fatalf("%s error = %t, wanted %t", name, result.IsError, wantError)
		}
		return result
	}
	checkOutbound := func(to types.JID, text string, forwarded bool) {
		t.Helper()
		select {
		case got := <-sends:
			part := got.payload.GetExtendedTextMessage()
			if got.to != to || part.GetText() != text || part.GetContextInfo().GetIsForwarded() != forwarded {
				t.Fatalf("unexpected outbound WhatsApp payload: %+v", got)
			}
		default:
			t.Fatal("tool did not dispatch the message")
		}
	}
	list := func(want int) {
		t.Helper()
		result := call("whatsapp_list_statuses", pageArgs{}, false)
		data, ok := result.StructuredContent.(map[string]any)
		if !ok {
			t.Fatalf("invalid status result: %#v", result.StructuredContent)
		}
		items, ok := data["statuses"].([]any)
		if !ok || len(items) != want {
			t.Fatalf("want %d status updates, got %#v", want, items)
		}
	}
	list(1)
	forward := forwardMessageArgs{SourceChatID: notice.ChatID, MessageID: other.ID, Recipient: "5678@g.us"}
	call("whatsapp_forward_message", forward, true)
	forward.MessageID, forward.RequireAttachment = notice.ID, true
	call("whatsapp_forward_message", forward, true)
	call("whatsapp_post_status", statusPostArgs{Text: " "}, true)
	if len(sends) != 0 {
		t.Fatal("rejected operations dispatched a message")
	}
	forward.RequireAttachment = false
	call("whatsapp_forward_message", forward, false)
	checkOutbound(types.NewJID("5678", types.GroupServer), notice.Text, true)
	call("whatsapp_post_status", statusPostArgs{Text: "A new status"}, false)
	checkOutbound(types.StatusBroadcastJID, "A new status", false)
	list(2)
}

func fakeStatus(id string, sender types.JID, postedAt time.Time, viewOnce bool) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: types.StatusBroadcastJID, Sender: sender},
			ID:            id,
			Timestamp:     postedAt,
		},
		Message:    &waE2E.Message{Conversation: new("A status")},
		IsViewOnce: viewOnce,
	}
}
