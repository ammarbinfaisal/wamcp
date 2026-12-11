# WhatsApp MCP

`wamcp` connects a WhatsApp account to MCP clients over Streamable HTTP. It links as a companion device using [whatsmeow](https://github.com/tulir/whatsmeow) and stores synced text and captions in a local SQLite database. Agents can check connection status, list chats, read messages, and search the cache. Sending text to individuals and groups is opt-in.

## Build

Use Go 1.26 or later. Build for the host or cross-compile the ARM64 executable for Termux on Android or GrapheneOS.

```sh
mkdir -p dist
CGO_ENABLED=0 go build -trimpath -o dist/wamcp .
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/wamcp-android-arm64 .
go test ./...
```

## Link WhatsApp

Run the executable on the host that will keep the linked session. On Termux, install it in the app’s private home directory.

```sh
./dist/wamcp --issue-token
./dist/wamcp --pair-qr
```

In WhatsApp, open **Linked devices → Link a device** and scan the terminal QR code. Use `--pair` to get a linking code by phone number. After pairing, run `wamcp` to reconnect. The bridge stores the linked-device keys, cached message text, and agent tokens in `~/.wamcp` by default. Use `--data-dir` to select a different directory.

## Connect an agent

The local endpoint is `http://127.0.0.1:8765/mcp`. Use `--port` to change the port. For remote clients, put the loopback endpoint behind an HTTPS reverse proxy or a Cloudflare Tunnel and set the origin Host header to the loopback address and port.

Issue a token separately for each agent and configure it to send `Authorization: Bearer <agent token>` on each MCP request. Remove a token's line from `~/.wamcp/agent-tokens` to revoke it. Start with `--enable-send` to give authenticated agents access to `whatsapp_send_message`. The tool takes a chat ID or international phone number as `recipient` and the message body as `text`.
