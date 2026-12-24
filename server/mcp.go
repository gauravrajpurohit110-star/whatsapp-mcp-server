package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"whatsapp-mcp/config"
	"whatsapp-mcp/store"
	"whatsapp-mcp/whatsapp"
)

type MCPOptions struct {
	ClientMgr     *whatsapp.ClientManager
	Whitelist     *config.WhitelistConfig
	WhitelistPath string
}

func getArgs(req mcp.CallToolRequest) map[string]interface{} {
	if m, ok := req.Params.Arguments.(map[string]interface{}); ok {
		return m
	}
	if m, ok := req.Params.Arguments.(map[string]any); ok {
		res := make(map[string]interface{})
		for k, v := range m {
			res[k] = v
		}
		return res
	}
	return make(map[string]interface{})
}

func resolvePermTarget(opts *MCPOptions, target string) string {
	aliases := opts.ClientMgr.MsgStore.ResolveJIDAliases(target)
	for _, a := range aliases {
		if strings.HasSuffix(a, "@g.us") {
			return a
		}
	}
	for _, a := range aliases {
		if strings.HasSuffix(a, "@s.whatsapp.net") {
			return a
		}
	}
	return target
}

func CreateServer(opts *MCPOptions) *server.MCPServer {
	s := server.NewMCPServer("whatsapp-mcp", "1.2.0")

	// 1. Tool: get_whatsapp_status
	statusTool := mcp.NewTool("get_whatsapp_status",
		mcp.WithDescription("Returns WhatsApp session status, connection health, unread count, and message database statistics."),
	)
	s.AddTool(statusTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		status := opts.ClientMgr.GetStatus()
		data, _ := json.MarshalIndent(status, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 2. Tool: send_whatsapp_message
	sendTool := mcp.NewTool("send_whatsapp_message",
		mcp.WithDescription("Send a WhatsApp message instantly via persistent WebSocket connection to a phone number, contact name, or group JID. Enforces guardrail authorization."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("Recipient phone number with country code (e.g. 15551234567), contact name, or full group JID (e.g. 120363...@g.us)")),
		mcp.WithString("message", mcp.Required(), mcp.Description("Plain text content of the message to send")),
	)
	s.AddTool(sendTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		recipient, ok := args["recipient"].(string)
		if !ok || recipient == "" {
			return mcp.NewToolResultError("missing required parameter: recipient"), nil
		}
		message, ok := args["message"].(string)
		if !ok || message == "" {
			return mcp.NewToolResultError("missing required parameter: message"), nil
		}

		permTarget := resolvePermTarget(opts, recipient)
		allowed, reason := opts.Whitelist.CheckPermission("send_message", permTarget, message, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		res, err := opts.ClientMgr.SendMessage(recipient, message)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to send message: %v", err)), nil
		}

		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 3. Tool: send_whatsapp_document
	sendDocTool := mcp.NewTool("send_whatsapp_document",
		mcp.WithDescription("Upload and send a local file/document to a WhatsApp contact or group. Enforces guardrail authorization."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("Recipient 10-digit number, contact name, or group JID")),
		mcp.WithString("file_path", mcp.Required(), mcp.Description("Absolute path to the local file to send")),
		mcp.WithString("caption", mcp.Description("Optional caption for the document")),
	)
	s.AddTool(sendDocTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		recipient, ok := args["recipient"].(string)
		if !ok || recipient == "" {
			return mcp.NewToolResultError("missing required parameter: recipient"), nil
		}
		filePath, ok := args["file_path"].(string)
		if !ok || filePath == "" {
			return mcp.NewToolResultError("missing required parameter: file_path"), nil
		}
		caption, _ := args["caption"].(string)

		preview := fmt.Sprintf("[Document: %s] %s", filePath, caption)
		permTarget := resolvePermTarget(opts, recipient)
		allowed, reason := opts.Whitelist.CheckPermission("send_message", permTarget, preview, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		res, err := opts.ClientMgr.SendDocument(recipient, filePath, caption)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to send document: %v", err)), nil
		}

		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 3b. Tool: send_whatsapp_voice_message
	sendVoiceTool := mcp.NewTool("send_whatsapp_voice_message",
		mcp.WithDescription("Synthesize expressive speech using Gradium Phonon (optional custom voice via PHONON_VOICE_PATH) and send it as a native WhatsApp voice note (PTT). Supports expressive punctuation (!, ?, ..., —), numbers/times/dates, temperature (0.1-0.9), and multilingual mode (en, hi, etc.). Enforces guardrail authorization."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("Recipient 10-digit number, contact name, or group JID")),
		mcp.WithString("text", mcp.Required(), mcp.Description("Expressive text to synthesize into speech (use punctuation like !, ?, ..., — for natural prosody)")),
		mcp.WithString("voice", mcp.Description("Optional voice name or .safetensors path (defaults to PHONON_VOICE_PATH env var or built-in voice)")),
		mcp.WithNumber("temperature", mcp.Description("Expressiveness/variation 0.1-0.9 (default: 0.55; 0.3 calm, 0.7+ expressive)")),
		mcp.WithNumber("duration_delta", mcp.Description("Optional speaking pace adjustment in seconds (e.g. -0.2 faster, +0.2 slower)")),
		mcp.WithString("lang", mcp.Description("Language code: en, hi, fr, de, es, etc. (default: en; hi uses native phonon-40m-hi f32; other non-en use phonon-40m-multilingual)")),
	)
	s.AddTool(sendVoiceTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		recipient, ok := args["recipient"].(string)
		if !ok || recipient == "" {
			return mcp.NewToolResultError("missing required parameter: recipient"), nil
		}
		text, ok := args["text"].(string)
		if !ok || text == "" {
			return mcp.NewToolResultError("missing required parameter: text"), nil
		}
		voice, _ := args["voice"].(string)
		lang, _ := args["lang"].(string)
		temperature := 0.55
		if tVal, ok := args["temperature"].(float64); ok && tVal > 0 {
			temperature = tVal
		}
		durationDelta := 0.0
		if dVal, ok := args["duration_delta"].(float64); ok {
			durationDelta = dVal
		}

		preview := fmt.Sprintf("[Voice Message] %s", text)
		permTarget := resolvePermTarget(opts, recipient)
		allowed, reason := opts.Whitelist.CheckPermission("send_message", permTarget, preview, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		res, err := opts.ClientMgr.SendVoiceMessage(recipient, text, voice, temperature, durationDelta, lang)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to send voice message: %v", err)), nil
		}

		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 4. Tool: read_chat_messages
	readTool := mcp.NewTool("read_chat_messages",
		mcp.WithDescription("Reads synced messages from a specific WhatsApp chat, contact, or group. Supports filtering to unread messages only."),
		mcp.WithString("chat_jid", mcp.Required(), mcp.Description("Phone number, contact name, group name, or JID of the chat")),
		mcp.WithNumber("limit", mcp.Description("Number of recent messages to return (default: 20, max: 200)")),
		mcp.WithBoolean("unread_only", mcp.Description("If true, return only unread incoming messages")),
	)
	s.AddTool(readTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		chatTarget, ok := args["chat_jid"].(string)
		if !ok || chatTarget == "" {
			return mcp.NewToolResultError("missing required parameter: chat_jid"), nil
		}

		limit := 20
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		unreadOnly, _ := args["unread_only"].(bool)

		// Resolve aliases so group names (e.g. "Project Team"), push names, and @lid map properly before guardrail check
		permTarget := resolvePermTarget(opts, chatTarget)

		allowed, reason := opts.Whitelist.CheckPermission("read_chat", permTarget, "", opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		messages, err := opts.ClientMgr.MsgStore.GetChatMessages(chatTarget, limit, unreadOnly)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Database error: %v", err)), nil
		}

		resp := map[string]interface{}{
			"success":     true,
			"chat":        chatTarget,
			"unread_only": unreadOnly,
			"count":       len(messages),
			"messages":    messages,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 5. Tool: get_unread_messages
	unreadTool := mcp.NewTool("get_unread_messages",
		mcp.WithDescription("Returns unread incoming WhatsApp messages across groups and pre-approved private chats."),
		mcp.WithNumber("limit", mcp.Description("Max unread messages to return (default: 50, max: 200)")),
	)
	s.AddTool(unreadTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		limit := 50
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}

		raw, err := opts.ClientMgr.MsgStore.GetUnreadMessages(limit)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Database error: %v", err)), nil
		}

		var filtered []store.MessageRecord
		for _, m := range raw {
			if opts.Whitelist.IsReadAllowed(m.ChatJID) {
				filtered = append(filtered, m)
			}
		}

		resp := map[string]interface{}{
			"success":  true,
			"count":    len(filtered),
			"messages": filtered,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 6. Tool: search_messages
	searchTool := mcp.NewTool("search_messages",
		mcp.WithDescription("Search across authorized WhatsApp messages (groups and pre-approved contacts) for keywords or phrases."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Keyword or phrase to search for")),
		mcp.WithNumber("limit", mcp.Description("Max search results (default: 20)")),
	)
	s.AddTool(searchTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		query, ok := args["query"].(string)
		if !ok || query == "" {
			return mcp.NewToolResultError("missing required parameter: query"), nil
		}

		limit := 20
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}

		raw, err := opts.ClientMgr.MsgStore.SearchMessages(query, limit)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Search error: %v", err)), nil
		}

		var filtered []store.MessageRecord
		for _, m := range raw {
			if opts.Whitelist.IsReadAllowed(m.ChatJID) {
				filtered = append(filtered, m)
			}
		}

		resp := map[string]interface{}{
			"query":   query,
			"matches": len(filtered),
			"results": filtered,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 7. Tool: list_recent_chats
	recentTool := mcp.NewTool("list_recent_chats",
		mcp.WithDescription("Lists recent active conversations with last message preview (redacted for unapproved private chats), unread count, and timestamps."),
		mcp.WithNumber("limit", mcp.Description("Number of conversations to list (default: 15)")),
		mcp.WithBoolean("unread_only", mcp.Description("If true, return only chats with unread messages")),
	)
	s.AddTool(recentTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		limit := 15
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		unreadOnly, _ := args["unread_only"].(bool)

		chats, err := opts.ClientMgr.MsgStore.GetRecentChats(limit, unreadOnly)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Database error: %v", err)), nil
		}

		for i := range chats {
			if !opts.Whitelist.IsReadAllowed(chats[i].ChatJID) {
				chats[i].LastMessage = "[Private chat - approval required]"
			}
		}

		data, _ := json.MarshalIndent(chats, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 8. Tool: list_whitelist
	whitelistTool := mcp.NewTool("list_whitelist",
		mcp.WithDescription("View all contacts and their current permissions in the WhatsApp whitelist."),
	)
	s.AddTool(whitelistTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		data, _ := json.MarshalIndent(opts.Whitelist, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 9. Tool: update_whitelist_contact
	updateTool := mcp.NewTool("update_whitelist_contact",
		mcp.WithDescription("Update or add contact/group permissions (always_allow_read, always_allow_send) in whitelist.json."),
		mcp.WithString("phone_number", mcp.Required(), mcp.Description("10-digit/international phone number or group JID")),
		mcp.WithString("name", mcp.Description("Contact or group display name")),
		mcp.WithBoolean("always_allow_read", mcp.Description("Whether AI is authorized to read messages")),
		mcp.WithBoolean("always_allow_send", mcp.Description("Whether AI is authorized to send messages")),
	)
	s.AddTool(updateTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		phone, ok := args["phone_number"].(string)
		if !ok || phone == "" {
			return mcp.NewToolResultError("missing required parameter: phone_number"), nil
		}

		name, _ := args["name"].(string)
		var allowRead *bool
		if ar, ok := args["always_allow_read"].(bool); ok {
			allowRead = &ar
		}
		var allowSend *bool
		if as, ok := args["always_allow_send"].(bool); ok {
			allowSend = &as
		}

		updated := opts.Whitelist.UpdateContact(phone, name, allowRead, allowSend)
		_ = opts.Whitelist.Save(opts.WhitelistPath)

		resp := map[string]interface{}{
			"success": true,
			"contact": updated,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 10. Tool: list_whatsapp_groups
	groupsTool := mcp.NewTool("list_whatsapp_groups",
		mcp.WithDescription("List all joined WhatsApp groups with their subject name, topic, and JID."),
	)
	s.AddTool(groupsTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		groups, err := opts.ClientMgr.ListGroups(ctx)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed listing groups: %v", err)), nil
		}
		data, _ := json.MarshalIndent(groups, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 11. Tool: get_group_participants
	participantsTool := mcp.NewTool("get_group_participants",
		mcp.WithDescription("Get the full list of participants (students/members) for a WhatsApp group by name or JID, including push names and contact names."),
		mcp.WithString("group", mcp.Required(), mcp.Description("Group name (e.g. 'Project Team') or group JID (e.g. 120363...@g.us)")),
	)
	s.AddTool(participantsTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		group, ok := args["group"].(string)
		if !ok || group == "" {
			return mcp.NewToolResultError("missing required parameter: group"), nil
		}
		detail, err := opts.ClientMgr.GetGroupParticipants(ctx, group)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed getting group details: %v", err)), nil
		}
		data, _ := json.MarshalIndent(detail, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 12. Tool: sync_chat_history (On-demand per-chat history sync)
	syncTool := mcp.NewTool("sync_chat_history",
		mcp.WithDescription("On-demand: requests older message history (including file/media metadata) for a single specific chat from your phone."),
		mcp.WithString("chat_jid", mcp.Required(), mcp.Description("Phone number, contact name, group name, or JID of the chat")),
		mcp.WithNumber("count", mcp.Description("Number of older messages to request from phone (default: 50, max: 500)")),
	)
	s.AddTool(syncTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		chatTarget, ok := args["chat_jid"].(string)
		if !ok || chatTarget == "" {
			return mcp.NewToolResultError("missing required parameter: chat_jid"), nil
		}
		count := 50
		if c, ok := args["count"].(float64); ok && c > 0 {
			count = int(c)
		}

		permTarget := resolvePermTarget(opts, chatTarget)
		allowed, reason := opts.Whitelist.CheckPermission("read_chat", permTarget, "", opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		res, err := opts.ClientMgr.RequestChatHistory(ctx, chatTarget, count)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("History sync failed: %v", err)), nil
		}
		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 13. Tool: download_media (On-demand file retrieval)
	downloadTool := mcp.NewTool("download_media",
		mcp.WithDescription("Downloads and decrypts an attached file, image, video, or audio from a specific message ID into local storage."),
		mcp.WithString("message_id", mcp.Required(), mcp.Description("The WhatsApp message ID (from read_chat_messages where has_media is true)")),
		mcp.WithString("save_dir", mcp.Description("Optional directory path to save the file (defaults to whatsapp-mcp/downloads)")),
	)
	s.AddTool(downloadTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		msgID, ok := args["message_id"].(string)
		if !ok || msgID == "" {
			return mcp.NewToolResultError("missing required parameter: message_id"), nil
		}
		saveDir, _ := args["save_dir"].(string)

		mediaRec, err := opts.ClientMgr.MsgStore.GetMediaInfo(msgID)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Message not found: %v", err)), nil
		}

		permTarget := resolvePermTarget(opts, mediaRec.ChatJID)
		allowed, reason := opts.Whitelist.CheckPermission("read_chat", permTarget, "", opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		res, err := opts.ClientMgr.DownloadMedia(ctx, msgID, saveDir)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Media download failed: %v", err)), nil
		}
		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	return s
}

func RunStdio(s *server.MCPServer) error {
	return server.ServeStdio(s)
}

func RunHTTP(s *server.MCPServer, addr string, bearerToken string) error {
	sseServer := server.NewSSEServer(s)
	streamServer := server.NewStreamableHTTPServer(s)

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","service":"whatsapp-mcp"}`))
	})
	mux.Handle("/mcp", streamServer)
	mux.Handle("/mcp/", streamServer)
	mux.Handle("/", sseServer)

	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			// Behind a reverse proxy / HTTPS tunnel (localhost.run, cloudflared, etc.),
		// normalize Host after Bearer token auth so mcp-go localhost protection accepts tunneled requests.
		r.Host = addr
		mux.ServeHTTP(w, r)
			return
		}

		provided := ""
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			provided = strings.TrimSpace(authHeader[7:])
		} else if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
			provided = strings.TrimSpace(apiKey)
		}

		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(bearerToken)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","message":"Valid Bearer token required"}`))
			return
		}

		// Behind a reverse proxy / HTTPS tunnel (localhost.run, cloudflared, etc.),
		// normalize Host after Bearer token auth so mcp-go localhost protection accepts tunneled requests.
		r.Host = addr
		mux.ServeHTTP(w, r)
	})

	fmt.Fprintf(os.Stderr, "WhatsApp MCP HTTP/SSE server listening on http://%s (Endpoints: /sse, /mcp)\n", addr)
	return http.ListenAndServe(addr, protected)
}

func RunStdioWithIO(ctx context.Context, s *server.MCPServer, in io.Reader, out io.Writer) error {
	return server.NewStdioServer(s).Listen(ctx, in, out)
}
