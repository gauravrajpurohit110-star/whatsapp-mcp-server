package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"whatsapp-mcp/config"
	"whatsapp-mcp/whatsapp"
)

const AppVersion = "1.4.0"

type MCPOptions struct {
	ClientMgr     *whatsapp.ClientManager
	Whitelist     *config.WhitelistConfig
	WhitelistPath string
	// Optional hooks for unit testing (default to ClientMgr methods when nil).
	SendTextFunc  func(recipient, message string) (*whatsapp.SendResult, error)
	SendDocFunc   func(recipient, filePath, caption string) (*whatsapp.SendResult, error)
	SendVoiceFunc func(recipient, text, voice string, temperature, durationDelta float64, lang string) (*whatsapp.SendResult, error)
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

func isBroadcastOrNewsletter(target string) bool {
	lower := strings.ToLower(strings.TrimSpace(target))
	return lower == "status@broadcast" ||
		strings.HasSuffix(lower, "@broadcast") ||
		strings.HasSuffix(lower, "@newsletter")
}

func isCanonicalOrPhoneTarget(target string) bool {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, "@g.us") || strings.HasSuffix(lower, "@s.whatsapp.net") || strings.HasSuffix(lower, "@lid") {
		return true
	}
	if strings.Contains(trimmed, "@") {
		return false
	}
	digits := 0
	for _, r := range trimmed {
		if r >= '0' && r <= '9' {
			digits++
		} else if r != '+' && r != '-' && r != ' ' && r != '(' && r != ')' {
			return false
		}
	}
	return digits >= 7
}

func validateSendTarget(permTarget string) error {
	if isBroadcastOrNewsletter(permTarget) {
		return fmt.Errorf("sending to broadcast/status/newsletter target %q is blocked by guardrail", permTarget)
	}
	if !isCanonicalOrPhoneTarget(permTarget) {
		return fmt.Errorf("could not resolve recipient %q to a unique phone number or WhatsApp JID; refusing to guess", permTarget)
	}
	return nil
}

func checkActionPermission(opts *MCPOptions, action, permTarget, preview, whitelistPath string) (bool, string) {
	displayHint := opts.ClientMgr.MsgStore.LookupDisplayName(permTarget)
	return opts.Whitelist.CheckPermissionWithDisplayName(action, permTarget, displayHint, preview, whitelistPath)
}

// resolvePermTarget resolves a chat/contact/group target to a canonical JID for guardrail checks.
// Fail-closed: if a name ambiguously matches multiple distinct contacts/groups (or mixes a group
// with a private contact), returns an error so the wrong person or a group can never bypass checks.
func resolvePermTarget(opts *MCPOptions, target string) (string, error) {
	trimmed := strings.TrimSpace(target)
	candidates := opts.ClientMgr.MsgStore.ResolvePermissionTargets(trimmed)
	if len(candidates) == 0 {
		return trimmed, nil
	}

	var groups, users, lids []string
	seen := make(map[string]bool)
	for _, a := range candidates {
		if seen[a] {
			continue
		}
		seen[a] = true
		switch {
		case strings.HasSuffix(a, "@g.us"):
			groups = append(groups, a)
		case strings.HasSuffix(a, "@s.whatsapp.net"):
			users = append(users, a)
		case strings.HasSuffix(a, "@lid"):
			lids = append(lids, a)
		}
	}

	isExplicitJID := strings.Contains(trimmed, "@")
	if !isExplicitJID {
		if len(groups) > 0 && (len(users) > 0 || len(lids) > 0) {
			return "", fmt.Errorf("ambiguous target %q matches both group (%s) and private contact (%s); pass an explicit JID", target, groups[0], append(users, lids...)[0])
		}
		if len(users) > 1 {
			return "", fmt.Errorf("ambiguous target %q matches multiple contacts (%s); pass a phone number or explicit JID", target, strings.Join(users, ", "))
		}
		if len(groups) > 1 {
			return "", fmt.Errorf("ambiguous target %q matches multiple groups (%s); pass an explicit group JID", target, strings.Join(groups, ", "))
		}
		if len(users) == 0 && len(lids) > 1 {
			return "", fmt.Errorf("ambiguous target %q matches multiple contacts (%s); pass an explicit JID", target, strings.Join(lids, ", "))
		}
		if len(users) == 1 && len(lids) > 0 {
			mappedSet := make(map[string]bool)
			for _, a := range opts.ClientMgr.MsgStore.ResolvePermissionTargets(users[0]) {
				mappedSet[a] = true
			}
			for _, l := range lids {
				if !mappedSet[l] {
					return "", fmt.Errorf("ambiguous target %q matches multiple contacts (%s, %s); pass an explicit JID", target, users[0], l)
				}
			}
		}
	}

	if len(users) > 0 {
		return users[0], nil
	}
	if len(groups) > 0 {
		return groups[0], nil
	}
	if len(lids) > 0 {
		return lids[0], nil
	}
	return candidates[0], nil
}

// isReadAllowedResolved resolves @lid <-> @s.whatsapp.net aliases before checking the whitelist,
// so pre-approved contacts whose messages arrive under @lid are properly recognized.
func isReadAllowedResolved(opts *MCPOptions, chatJID string) bool {
	if opts.Whitelist.IsReadAllowed(chatJID) {
		return true
	}
	aliases := opts.ClientMgr.MsgStore.ResolvePermissionTargets(chatJID)
	for _, a := range aliases {
		if strings.HasSuffix(a, "@s.whatsapp.net") || strings.HasSuffix(a, "@g.us") {
			if opts.Whitelist.IsReadAllowed(a) {
				return true
			}
		}
	}
	return false
}

func CreateServer(opts *MCPOptions) *server.MCPServer {
	s := server.NewMCPServer("whatsapp-mcp", AppVersion)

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
		if !ok || strings.TrimSpace(recipient) == "" {
			return mcp.NewToolResultError("missing required parameter: recipient"), nil
		}
		message, ok := args["message"].(string)
		if !ok || message == "" {
			return mcp.NewToolResultError("missing required parameter: message"), nil
		}

		permTarget, err := resolvePermTarget(opts, recipient)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := validateSendTarget(permTarget); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}
		allowed, reason := checkActionPermission(opts, "send_message", permTarget, message, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		sendFn := opts.SendTextFunc
		if sendFn == nil {
			sendFn = opts.ClientMgr.SendMessage
		}
		res, err := sendFn(permTarget, message)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to send message: %v", err)), nil
		}

		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 3. Tool: send_whatsapp_document
	sendDocTool := mcp.NewTool("send_whatsapp_document",
		mcp.WithDescription("Upload and send a local file/document to a WhatsApp contact or group. Enforces guardrail authorization."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("Recipient phone number, contact name, or group JID")),
		mcp.WithString("file_path", mcp.Required(), mcp.Description("Absolute path to the local file to send (max 100 MB)")),
		mcp.WithString("caption", mcp.Description("Optional caption for the document")),
	)
	s.AddTool(sendDocTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		recipient, ok := args["recipient"].(string)
		if !ok || strings.TrimSpace(recipient) == "" {
			return mcp.NewToolResultError("missing required parameter: recipient"), nil
		}
		filePath, ok := args["file_path"].(string)
		if !ok || strings.TrimSpace(filePath) == "" {
			return mcp.NewToolResultError("missing required parameter: file_path"), nil
		}
		caption, _ := args["caption"].(string)

		preview := fmt.Sprintf("[Document: %s] %s", filePath, caption)
		permTarget, err := resolvePermTarget(opts, recipient)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := validateSendTarget(permTarget); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}
		allowed, reason := checkActionPermission(opts, "send_message", permTarget, preview, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		sendDocFn := opts.SendDocFunc
		if sendDocFn == nil {
			sendDocFn = opts.ClientMgr.SendDocument
		}
		res, err := sendDocFn(permTarget, filePath, caption)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to send document: %v", err)), nil
		}

		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 3b. Tool: send_whatsapp_voice_message
	sendVoiceTool := mcp.NewTool("send_whatsapp_voice_message",
		mcp.WithDescription("Synthesize expressive speech using Gradium Phonon (optional custom voice via PHONON_VOICE_PATH) and send it as a native WhatsApp voice note (PTT). Supports expressive punctuation (!, ?, ..., —), numbers/times/dates, temperature (0.1-0.9), and multilingual mode (en, hi, etc.). Enforces guardrail authorization."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("Recipient phone number, contact name, or group JID")),
		mcp.WithString("text", mcp.Required(), mcp.Description("Expressive text to synthesize into speech (use punctuation like !, ?, ..., — for natural prosody)")),
		mcp.WithString("voice", mcp.Description("Optional voice name or .safetensors path (defaults to PHONON_VOICE_PATH env var or built-in voice)")),
		mcp.WithNumber("temperature", mcp.Description("Expressiveness/variation 0.1-0.9 (default: 0.55; 0.3 calm, 0.7+ expressive)")),
		mcp.WithNumber("duration_delta", mcp.Description("Optional speaking pace adjustment in seconds (e.g. -0.2 faster, +0.2 slower)")),
		mcp.WithString("lang", mcp.Description("Language code: en, hi, fr, de, es, etc. (default: en; hi uses native phonon-40m-hi; other non-en use phonon-40m-multilingual)")),
	)
	s.AddTool(sendVoiceTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		recipient, ok := args["recipient"].(string)
		if !ok || strings.TrimSpace(recipient) == "" {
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
		permTarget, err := resolvePermTarget(opts, recipient)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := validateSendTarget(permTarget); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}
		allowed, reason := checkActionPermission(opts, "send_message", permTarget, preview, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		sendVoiceFn := opts.SendVoiceFunc
		if sendVoiceFn == nil {
			sendVoiceFn = opts.ClientMgr.SendVoiceMessage
		}
		res, err := sendVoiceFn(permTarget, text, voice, temperature, durationDelta, lang)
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
		if !ok || strings.TrimSpace(chatTarget) == "" {
			return mcp.NewToolResultError("missing required parameter: chat_jid"), nil
		}

		limit := 20
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		unreadOnly, _ := args["unread_only"].(bool)

		// Resolve unambiguously so a substring group match can never shadow a private contact
		permTarget, err := resolvePermTarget(opts, chatTarget)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		allowed, reason := checkActionPermission(opts, "read_chat", permTarget, "", opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		messages, err := opts.ClientMgr.MsgStore.GetChatMessages(permTarget, limit, unreadOnly)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Database error: %v", err)), nil
		}

		resp := map[string]interface{}{
			"success":     true,
			"chat":        permTarget,
			"unread_only": unreadOnly,
			"count":       len(messages),
			"messages":    messages,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 5. Tool: get_unread_messages
	unreadTool := mcp.NewTool("get_unread_messages",
		mcp.WithDescription("Returns unread incoming WhatsApp messages across groups and pre-approved private chats (excludes status updates and newsletters)."),
		mcp.WithNumber("limit", mcp.Description("Max unread messages to return (default: 50, max: 200)")),
	)
	s.AddTool(unreadTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		limit := 50
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}

		filtered, err := opts.ClientMgr.MsgStore.GetUnreadMessagesFiltered(limit, func(chatJID string) bool {
			return isReadAllowedResolved(opts, chatJID)
		})
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Database error: %v", err)), nil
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

		filtered, err := opts.ClientMgr.MsgStore.SearchMessagesFiltered(query, limit, func(chatJID string) bool {
			return isReadAllowedResolved(opts, chatJID)
		})
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Search error: %v", err)), nil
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
			if !isReadAllowedResolved(opts, chats[i].ChatJID) {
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
		mcp.WithDescription("Update or add contact/group permissions (always_allow_read, always_allow_send) in whitelist.json. Granting new permissions requires live user confirmation."),
		mcp.WithString("phone_number", mcp.Required(), mcp.Description("Phone number with country code or group JID")),
		mcp.WithString("name", mcp.Description("Contact or group display name")),
		mcp.WithBoolean("always_allow_read", mcp.Description("Whether AI is authorized to read messages")),
		mcp.WithBoolean("always_allow_send", mcp.Description("Whether AI is authorized to send messages")),
	)
	s.AddTool(updateTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		phone, ok := args["phone_number"].(string)
		if !ok || strings.TrimSpace(phone) == "" {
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

		permTarget, err := resolvePermTarget(opts, phone)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// Prevent AI / prompt injection from silently granting permanent access without user approval
		granting := (allowRead != nil && *allowRead) || (allowSend != nil && *allowSend)
		if granting {
			preview := fmt.Sprintf("always_allow_read=%v, always_allow_send=%v", ptrBoolStr(allowRead), ptrBoolStr(allowSend))
			allowed, reason := checkActionPermission(opts, "update_whitelist", permTarget, preview, "")
			if !allowed {
				return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
			}
		}

		storeKey, prev, existed := opts.Whitelist.SnapshotKey(permTarget)
		updated := opts.Whitelist.UpdateContact(permTarget, name, allowRead, allowSend)
		if err := opts.Whitelist.Save(opts.WhitelistPath); err != nil {
			opts.Whitelist.RestoreKey(storeKey, prev, existed)
			return mcp.NewToolResultError(fmt.Sprintf("Failed saving whitelist: %v", err)), nil
		}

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
		if !ok || strings.TrimSpace(group) == "" {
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
		if !ok || strings.TrimSpace(chatTarget) == "" {
			return mcp.NewToolResultError("missing required parameter: chat_jid"), nil
		}
		count := 50
		if c, ok := args["count"].(float64); ok && c > 0 {
			count = int(c)
		}

		permTarget, err := resolvePermTarget(opts, chatTarget)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		allowed, reason := checkActionPermission(opts, "read_chat", permTarget, "", opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		res, err := opts.ClientMgr.RequestChatHistory(ctx, permTarget, count)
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
		if !ok || strings.TrimSpace(msgID) == "" {
			return mcp.NewToolResultError("missing required parameter: message_id"), nil
		}
		saveDir, _ := args["save_dir"].(string)

		mediaRec, err := opts.ClientMgr.MsgStore.GetMediaInfo(msgID)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Message not found: %v", err)), nil
		}

		permTarget, err := resolvePermTarget(opts, mediaRec.ChatJID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		allowed, reason := checkActionPermission(opts, "read_chat", permTarget, "", opts.WhitelistPath)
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

func ptrBoolStr(b *bool) string {
	if b == nil {
		return "unchanged"
	}
	if *b {
		return "true"
	}
	return "false"
}

type authFailureLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

func (l *authFailureLimiter) isBlocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := time.Now().Add(-1 * time.Minute)
	entries := l.failures[ip]
	var kept []time.Time
	for _, t := range entries {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.failures, ip)
		return false
	}
	l.failures[ip] = kept
	return len(kept) >= 20
}

func (l *authFailureLimiter) recordFailure(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.failures) > 1000 {
		l.failures = make(map[string][]time.Time)
	}
	l.failures[ip] = append(l.failures[ip], time.Now())
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func RunStdio(s *server.MCPServer) error {
	return server.ServeStdio(s)
}

func RunHTTP(s *server.MCPServer, addr string, bearerToken string) error {
	return RunHTTPWithContext(context.Background(), s, addr, bearerToken)
}

func RunHTTPWithContext(ctx context.Context, s *server.MCPServer, addr string, bearerToken string) error {
	if !isLoopbackAddr(addr) {
		fmt.Fprintf(os.Stderr, "WARNING: Binding HTTP server to non-loopback address %s without TLS. Place behind an HTTPS reverse proxy!\n", addr)
	}

	sseServer := server.NewSSEServer(s)
	streamServer := server.NewStreamableHTTPServer(s)
	limiter := &authFailureLimiter{failures: make(map[string][]time.Time)}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","service":"whatsapp-mcp","version":"` + AppVersion + `"}`))
	})
	mux.Handle("/mcp", streamServer)
	mux.Handle("/mcp/", streamServer)
	mux.Handle("/", sseServer)

	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path == "/health" {
			mux.ServeHTTP(w, r)
			return
		}

		clientIP := r.RemoteAddr
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			clientIP = host
		}
		if limiter.isBlocked(clientIP) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limited","message":"Too many failed auth attempts"}`))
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
			limiter.recordFailure(clientIP)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","message":"Valid Bearer token required"}`))
			return
		}

		// Behind a reverse proxy / HTTPS tunnel, normalize Host after Bearer token auth
		// so mcp-go localhost protection accepts tunneled requests.
		r.Host = addr
		mux.ServeHTTP(w, r)
	})

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           protected,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "WhatsApp MCP HTTP/SSE server listening on http://%s (Endpoints: /sse, /mcp, /health)\n", addr)
		err := httpServer.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	}
}

func RunStdioWithIO(ctx context.Context, s *server.MCPServer, in io.Reader, out io.Writer) error {
	return server.NewStdioServer(s).Listen(ctx, in, out)
}
