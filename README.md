# WhatsApp MCP

`wamcp` connects a WhatsApp account to MCP clients over Streamable HTTP. It links as a companion device using [whatsmeow](https://github.com/tulir/whatsmeow) and stores synced messages and attachment references in a local SQLite database. Agents can read and search messages, view photos, and extract text from attached files. Sending, forwarding, and WhatsApp Status access are opt-in.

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

Issue a token separately for each agent and configure it to send `Authorization: Bearer <agent token>` on each MCP request. Remove a token's line from `~/.wamcp/agent-tokens` to revoke it.

- `whatsapp_read_attachment` reads photos and extracts text from PDFs, DOCX files, CSVs, and plain text files attached to cached chat messages. PDFs need a text layer.
- Start with `--enable-send` to enable `whatsapp_send_message` and `whatsapp_forward_message`. Forwarding uses the source chat and message IDs and preserves cached photos and documents. Set `require_attachment` when the actual file is mandatory.
- Start with `--enable-status` to cache and list the text, captions, and media types of unexpired WhatsApp Status updates the companion receives. With both flags enabled, `whatsapp_post_status` posts a text update to the account's current WhatsApp Status audience.

Files forwarded from the cache can be up to 32 MiB. The read tool handles files up to 12 MiB and returns photos up to 5 MiB inline. Attachment access requires a synced reference and a download still available from WhatsApp. Older cached messages may only contain text or captions.
