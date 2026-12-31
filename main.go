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

func waitForConnection(clientMgr *whatsapp.ClientManager, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if clientMgr.WAClient != nil && clientMgr.WAClient.IsConnected() {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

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
		fmt.Printf("whatsapp-mcp version %s\n", server.AppVersion)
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
		fmt.Fprintf(os.Stderr, "Warning: failed loading whitelist: %v. Failing closed (no pre-approved access).\n", err)
		if wl == nil {
			wl = &config.WhitelistConfig{
				AllowAllGroupsRead: false,
				Contacts:           make(map[string]config.ContactPermission),
			}
		}
	}

	exitCode := 0
	defer func() {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
	}()
	// Initialize WhatsApp Client Manager
	clientMgr, err := whatsapp.NewClientManager(*dbPath, *pairQR)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing WhatsApp client: %v\n", err)
		os.Exit(1)
	}
	tokenPath := filepath.Join(baseDir, ".mcp_token")
	clientMgr.SetSensitivePaths(*dbPath, *whitelistPath, tokenPath)
	defer clientMgr.Close()

	if *listGroups {
		waitForConnection(clientMgr, 10*time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		groups, err := clientMgr.ListGroups(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing groups: %v\n", err)
			exitCode = 1
			return
		}
		data, _ := json.MarshalIndent(groups, "", "  ")
		fmt.Println(string(data))
		return
	}

	if *getGroup != "" {
		waitForConnection(clientMgr, 10*time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		detail, err := clientMgr.GetGroupParticipants(ctx, *getGroup)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting group: %v\n", err)
			exitCode = 1
			return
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

	// Graceful shutdown: cancel context so transports & scheduler drain cleanly and defers execute
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start persisted scheduled-message dispatcher (1s lightweight ticker)
	clientMgr.StartScheduler(ctx)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		cancel()
		time.AfterFunc(5*time.Second, func() {
			os.Exit(1)
		})
	}()

	// Run MCP over HTTP/SSE if --http is specified, otherwise Stdio
	if *httpAddr != "" {
		token := strings.TrimSpace(*httpToken)
		tokenSource := "--token flag"
		if token == "" {
			token = strings.TrimSpace(os.Getenv("WHATSAPP_MCP_TOKEN"))
			tokenSource = "WHATSAPP_MCP_TOKEN env"
		}
		if token == "" {
			tokenSource = tokenPath
			if b, err := os.ReadFile(tokenPath); err == nil {
				token = strings.TrimSpace(string(b))
			}
			if token == "" {
				buf := make([]byte, 24)
				if _, err := rand.Read(buf); err != nil {
					fmt.Fprintf(os.Stderr, "Failed generating bearer token: %v\n", err)
					exitCode = 1
					return
				}
				token = "wmcp_" + hex.EncodeToString(buf)
				if err := os.WriteFile(tokenPath, []byte(token+"\n"), 0600); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed persisting bearer token to %s: %v\n", tokenPath, err)
				} else {
					fmt.Fprintf(os.Stderr, "Generated new Bearer token and saved to %s (mode 0600)\n", tokenPath)
				}
			}
		}
		fmt.Fprintf(os.Stderr, "Bearer auth enabled (source: %s)\n", tokenSource)
		if err := server.RunHTTPWithContext(ctx, mcpServer, *httpAddr, token); err != nil {
			fmt.Fprintf(os.Stderr, "MCP HTTP server exited with error: %v\n", err)
			exitCode = 1
			return
		}
		return
	}

	// Run MCP over standard I/O (Stdio) using the preserved JSON-RPC stdout
	if err := server.RunStdioWithIO(ctx, mcpServer, os.Stdin, mcpOut); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "MCP server exited with error: %v\n", err)
		exitCode = 1
	}
}
