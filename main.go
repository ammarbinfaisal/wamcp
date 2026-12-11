package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const version = "0.3.0"

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	syscall.Umask(0o077)
	if len(os.Args) == 2 && os.Args[1] == "--extract-attachment-pdf" {
		debug.SetMemoryLimit(128 << 20)
		if err := extractPDF(os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dataDir := flag.String("data-dir", filepath.Join(home, ".wamcp"), "private directory for WhatsApp state and agent tokens")
	port := flag.Uint("port", 8765, "loopback MCP port")
	pairPhone := flag.Bool("pair", false, "prompt for a phone number and display a linking code")
	pairQR := flag.Bool("pair-qr", false, "display a QR code for linking from another device")
	pairQRFile := flag.String("pair-qr-file", "", "write a temporary linking QR code as a PNG")
	issueToken := flag.Bool("issue-token", false, "generate and append a new agent bearer token")
	enableSend := flag.Bool("enable-send", false, "allow authenticated agents to send and forward WhatsApp text")
	enableStatus := flag.Bool("enable-status", false, "cache and list WhatsApp Status updates, and allow posting when sending is enabled")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if *port == 0 || *port > 65535 || flag.NArg() != 0 ||
		(*pairPhone && (*pairQR || *pairQRFile != "")) || (*pairQR && *pairQRFile != "") {
		flag.Usage()
		return errors.New("invalid arguments")
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		return err
	}
	tokenFile := filepath.Join(*dataDir, "agent-tokens")
	if *issueToken {
		return issueAgentToken(tokenFile)
	}
	if _, err := readAgentTokens(tokenFile); err != nil {
		return fmt.Errorf("agent tokens (create with --issue-token): %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	archive, err := openArchive(ctx, *dataDir)
	if err != nil {
		return err
	}
	defer func() {
		stop()
		archive.db.Close()
	}()
	bridge, err := newBridge(ctx, archive, *enableStatus)
	if err != nil {
		return err
	}
	defer bridge.close()
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	defer listener.Close()

	server := &http.Server{
		Handler:           newHandler(bridge, tokenFile, *enableSend),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      75 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	defer server.Close()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			server.Close()
		}
	}()
	log.Printf("MCP listening on http://%s/mcp", listener.Addr())
	if err := bridge.connect(ctx, *pairPhone, *pairQR, *pairQRFile); err != nil && ctx.Err() == nil {
		return err
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func issueAgentToken(path string) error {
	var secret [32]byte
	rand.Read(secret[:])
	token := hex.EncodeToString(secret[:])
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := fmt.Fprintln(file, token); err != nil {
		return err
	}
	fmt.Println(token)
	return nil
}

func readAgentTokens(path string) ([][32]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var tokens [][32]byte
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		token, ok := decodeToken(line)
		if !ok {
			return nil, errors.New("expected one 64-digit hexadecimal token per line")
		}
		tokens = append(tokens, token)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, errors.New("no agent tokens configured")
	}
	return tokens, nil
}

func decodeToken(s string) (token [32]byte, ok bool) {
	if len(s) != hex.EncodedLen(len(token)) {
		return token, false
	}
	_, err := hex.Decode(token[:], []byte(s))
	return token, err == nil
}

func newHandler(bridge *bridge, tokenFile string, enableSend bool) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "whatsapp", Version: version}, nil)
	bridge.addTools(server)
	bridge.addReadAttachmentTool(server, bridge.downloadAttachment)
	if bridge.captureStatus {
		bridge.addStatusReadTool(server)
	}
	if enableSend {
		addSendTool(server, bridge.sendText)
		bridge.addForwardTool(server, bridge.sendPayload, bridge.prepareForwardedAttachment)
		if bridge.captureStatus {
			bridge.addStatusPostTool(server, bridge.sendPayload)
		}
	}
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: 64 << 10,
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// This endpoint is for server-side MCP clients. Reject browser origins.
		if len(r.Header.Values("Origin")) != 0 {
			http.Error(w, "Forbidden origin", http.StatusForbidden)
			return
		}
		scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		provided, valid := decodeToken(value)
		authorized := 0
		if valid && strings.EqualFold(scheme, "Bearer") && len(r.Header.Values("Authorization")) == 1 {
			tokens, err := readAgentTokens(tokenFile)
			if err == nil {
				for _, token := range tokens {
					authorized |= subtle.ConstantTimeCompare(provided[:], token[:])
				}
			}
		}
		if authorized == 0 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="whatsapp-mcp"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		transport.ServeHTTP(w, r)
	})
	return mux
}
