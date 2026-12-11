package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/types"
)

func TestAuthenticatedMCP(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	archive, err := openArchive(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.db.Close()
	bridge, err := newBridge(ctx, archive, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.close()
	bridge.setAccount(types.NewJID("example", types.DefaultUserServer))
	account := bridge.linkedAccount()

	m := message{ChatID: "test@s.whatsapp.net", ID: "first", Text: "A synthetic MCP message", Time: time.Now()}
	for _, record := range []string{account, "another-account"} {
		if _, err := archive.db.ExecContext(ctx, saveMessage, m.values(record)...); err != nil {
			t.Fatal(err)
		}
	}

	token := strings.Repeat("01", 32)
	path := filepath.Join(dir, "agent-tokens")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(newHandler(bridge, path, false))
	defer httpServer.Close()
	endpoint := httpServer.URL + "/mcp"

	checkStatus := func(token, origin string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := httpServer.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("got HTTP %d, want %d", res.StatusCode, want)
		}
	}
	checkStatus("", "", http.StatusUnauthorized)
	checkStatus(strings.Repeat("02", 32), "", http.StatusUnauthorized)
	checkStatus(token, "https://browser.example", http.StatusForbidden)

	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: version}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		DisableStandaloneSSE: true,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 5 {
		t.Fatalf("got %d tools, want 5", len(tools.Tools))
	}
	for _, tool := range tools.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("tool %s is missing its read-only annotation", tool.Name)
		}
	}

	search := func(want int) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "whatsapp_search_messages",
			Arguments: map[string]any{"query": "SYNTHETIC", "limit": 2},
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError {
			t.Fatalf("tool failed: %+v", result.Content)
		}
		data, ok := result.StructuredContent.(map[string]any)
		if !ok {
			t.Fatalf("unexpected content: %#v", result.StructuredContent)
		}
		messages, ok := data["messages"].([]any)
		if !ok || len(messages) != want {
			t.Fatalf("expected %d messages in result, got %#v", want, data)
		}
	}
	search(1)
	revocation := m
	revocation.Text = ""
	revocation.revoked = true
	if _, err := archive.db.ExecContext(ctx, saveMessage, revocation.values(account)...); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.db.ExecContext(ctx, saveMessage, m.values(account)...); err != nil {
		t.Fatal(err)
	}
	search(0)

	if err := os.WriteFile(path, []byte(strings.Repeat("03", 32)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkStatus(token, "", http.StatusUnauthorized)
}

func TestSendMessageTool(t *testing.T) {
	ctx := t.Context()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-send", Version: version}, nil)
	type outbound struct {
		recipient string
		text      string
	}
	sends := make(chan outbound, 8)
	addSendTool(server, func(_ context.Context, recipient types.JID, text string) (sendMessageResult, error) {
		sends <- outbound{recipient.String(), text}
		return sendMessageResult{MessageID: "accepted", ChatID: recipient.String(), Timestamp: time.Now()}, nil
	})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: version}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	for _, tc := range []struct {
		name      string
		recipient string
		text      string
		want      string
	}{
		{"international number", "+12025550123", "  First line\nSecond line  ", "12025550123@s.whatsapp.net"},
		{"direct chat", "12025550123@s.whatsapp.net", "Hello", "12025550123@s.whatsapp.net"},
		{"linked identity", "12345@lid", "Hello", "12345@lid"},
		{"group", "12025550123-1234567890@g.us", "Hello group", "12025550123-1234567890@g.us"},
		{"broadcast", "status@broadcast", "Hello", ""},
		{"extra server", "12345@lid@broadcast", "Hello", ""},
		{"device address", "12025550123:2@s.whatsapp.net", "Hello", ""},
		{"empty text", "+12025550123", " \n ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "whatsapp_send_message",
				Arguments: sendMessageArgs{Recipient: tc.recipient, Text: tc.text},
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if !result.IsError || len(sends) != 0 {
					t.Fatal("invalid arguments reached the sender")
				}
				return
			}
			if result.IsError {
				t.Fatalf("send failed: %+v", result.Content)
			}
			data, ok := result.StructuredContent.(map[string]any)
			if !ok || data["message_id"] != "accepted" || data["chat_id"] != tc.want {
				t.Fatalf("unexpected acknowledgement: %#v", result.StructuredContent)
			}
			select {
			case got := <-sends:
				if got.recipient != tc.want || got.text != tc.text || len(sends) != 0 {
					t.Fatalf("unexpected outbound messages: %+v", got)
				}
			default:
				t.Fatal("sender was never called")
			}
		})
	}
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	copy := req.Clone(req.Context())
	copy.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(copy)
}
