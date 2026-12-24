package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"whatsapp-mcp/config"
	"whatsapp-mcp/server"
	"whatsapp-mcp/whatsapp"
)

var (
	version = "1.0.0"
)

func main() {
	exeDir, _ := os.Executable()
	baseDir := filepath.Dir(exeDir)

	defaultDB := filepath.Join(baseDir, "neonize_session.sqlite3")
	defaultWhitelist := filepath.Join(baseDir, "whitelist.json")

	dbPath := flag.String("db", defaultDB, "Path to the WhatsApp SQLite database session file")
	whitelistPath := flag.String("whitelist", defaultWhitelist, "Path to whitelist.json permissions file")
	pairQR := flag.Bool("pair-qr", false, "Start in pairing mode to display QR code in terminal")
	listGroups := flag.Bool("list-groups", false, "List all joined WhatsApp groups")
	getGroup := flag.String("get-group", "", "Get participant list and details for a group name or JID")
	showVersion := flag.Bool("version", false, "Display version and exit")
	httpAddr := flag.String("http", "", "Run MCP over HTTP/SSE+StreamableHTTP (e.g. 127.0.0.1:8080) instead of stdio")
	httpToken := flag.String("token", "", "Bearer token for HTTP mode (defaults to WHATSAPP_MCP_TOKEN env or persistent .mcp_token)")
	flag.Parse()

	if *showVersion {
		fmt.Printf("whatsapp-mcp version %s\n", version)
		os.Exit(0)
	}

	// Preserve real stdout for MCP JSON-RPC when running in server mode, and redirect
	// os.Stdout -> os.Stderr so third-party libraries (e.g. libsignal) cannot corrupt stdio.
	isCLIMode := *listGroups || *getGroup != "" || *pairQR
	mcpOut := os.Stdout
	if !isCLIMode {
		os.Stdout = os.Stderr
	}

	// Load whitelist permissions
	wl, err := config.LoadWhitelist(*whitelistPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed loading whitelist: %v. Using defaults.\n", err)
	}

	// Initialize WhatsApp Client Manager
	clientMgr, err := whatsapp.NewClientManager(*dbPath, *pairQR)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing WhatsApp client: %v\n", err)
		os.Exit(1)
	}
	defer clientMgr.Close()

	if *listGroups {
		time.Sleep(2 * time.Second)
		ctx := context.Background()
		groups, err := clientMgr.ListGroups(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing groups: %v\n", err)
			os.Exit(1)
		}
		data, _ := json.MarshalIndent(groups, "", "  ")
		fmt.Println(string(data))
		return
	}

	if *getGroup != "" {
		time.Sleep(2 * time.Second)
		ctx := context.Background()
		detail, err := clientMgr.GetGroupParticipants(ctx, *getGroup)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting group: %v\n", err)
			os.Exit(1)
		}
		data, _ := json.MarshalIndent(detail, "", "  ")
		fmt.Println(string(data))
		return
	}

	// If only pairing QR, block until terminated
	if *pairQR {
		fmt.Fprintln(os.Stderr, "Waiting for QR scan... Press Ctrl+C when done.")
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		<-sigChan
		return
	}

	// Build MCP Server
	mcpServer := server.CreateServer(&server.MCPOptions{
		ClientMgr:     clientMgr,
		Whitelist:     wl,
		WhitelistPath: *whitelistPath,
	})

	// Handle graceful shutdown in background
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		cancel()
		clientMgr.Close()
		os.Exit(0)
	}()

	// Run MCP over HTTP/SSE if --http is specified, otherwise Stdio
	if *httpAddr != "" {
		token := strings.TrimSpace(*httpToken)
		if token == "" {
			token = strings.TrimSpace(os.Getenv("WHATSAPP_MCP_TOKEN"))
		}
		if token == "" {
			tokenPath := filepath.Join(baseDir, ".mcp_token")
			if b, err := os.ReadFile(tokenPath); err == nil {
				token = strings.TrimSpace(string(b))
			}
			if token == "" {
				buf := make([]byte, 24)
				_, _ = rand.Read(buf)
				token = "wmcp_" + hex.EncodeToString(buf)
				_ = os.WriteFile(tokenPath, []byte(token+"\n"), 0600)
			}
		}
		fmt.Fprintf(os.Stderr, "Bearer Token: %s\n", token)
		if err := server.RunHTTP(mcpServer, *httpAddr, token); err != nil {
			fmt.Fprintf(os.Stderr, "MCP HTTP server exited with error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Run MCP over standard I/O (Stdio) using the preserved JSON-RPC stdout
	if err := server.RunStdioWithIO(ctx, mcpServer, os.Stdin, mcpOut); err != nil {
		fmt.Fprintf(os.Stderr, "MCP server exited with error: %v\n", err)
		os.Exit(1)
	}
}
