package main

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestCacheAndForwardDocument(t *testing.T) {
	ctx := t.Context()
	a, err := openArchive(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	info := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: types.NewJID("1234", types.GroupServer)},
			ID:            "schedule",
			Timestamp:     time.Now(),
		},
		Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			DirectPath:    new("/test/schedule?cdn=1"),
			FileName:      new("schedule.pdf"),
			Mimetype:      new("application/pdf"),
			FileLength:    new(uint64(80)),
			MediaKey:      bytes.Repeat([]byte{1}, 32),
			FileSHA256:    bytes.Repeat([]byte{2}, 32),
			FileEncSHA256: bytes.Repeat([]byte{3}, 32),
		}},
	}
	m, ok := archiveMessage(info)
	if !ok || m.media == nil {
		t.Fatal("document without a caption was not archived")
	}
	if _, err := a.db.ExecContext(ctx, saveMessage, m.values("test-account")...); err != nil {
		t.Fatal(err)
	}
	page, err := a.listMessages(ctx, "test-account", m.ChatID, "", pageArgs{Limit: 1})
	if err != nil || len(page) != 1 || page[0].Attachment == nil || page[0].Attachment.Filename != "schedule.pdf" {
		t.Fatalf("attachment missing from message list: %v, %+v", err, page)
	}
	_, ref, err := a.messageContent(ctx, "test-account", m.ChatID, m.ID)
	if err != nil || ref == nil || !ref.valid() {
		t.Fatalf("download reference is unavailable: %v", err)
	}
	payload := forwardedAttachment(ref, "", "application/pdf", whatsmeow.UploadResponse{
		DirectPath: "/test/reupload", FileLength: 80,
	})
	doc := payload.GetDocumentMessage()
	if doc.GetFileName() != "schedule.pdf" || doc.GetDirectPath() != "/test/reupload" || !doc.GetContextInfo().GetIsForwarded() {
		t.Fatal("forwarded document lost its attachment metadata or forwarding marker")
	}
	m.revoked, m.media = true, nil
	if _, err := a.db.ExecContext(ctx, saveMessage, m.values("test-account")...); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.messageContent(ctx, "test-account", m.ChatID, m.ID); err == nil {
		t.Fatal("revoked attachment remains available")
	}
}

func TestReadPhotoAndPDF(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	photo, _, err := readAttachment(t.Context(), &attachmentRef{}, encoded.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	block, ok := photo.Content[0].(*mcp.ImageContent)
	if !ok || block.MIMEType != "image/png" || !bytes.Equal(block.Data, encoded.Bytes()) {
		t.Fatal("photo was not returned as MCP image content")
	}

	var text strings.Builder
	if err := extractPDF(bytes.NewReader(schedulePDF()), &text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), "Presentation schedule") {
		t.Fatalf("expected schedule text, got %q", text.String())
	}
}

func schedulePDF() []byte {
	var file bytes.Buffer
	file.WriteString("%PDF-1.4\n")
	stream := "BT /F1 12 Tf 30 40 Td (Presentation schedule) Tj ET"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 100] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
	}
	offsets := make([]int, 0, len(objects))
	for i, object := range objects {
		offsets = append(offsets, file.Len())
		fmt.Fprintf(&file, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := file.Len()
	fmt.Fprintf(&file, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&file, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&file, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return file.Bytes()
}
