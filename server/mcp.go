package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"whatsapp-mcp/config"
	"whatsapp-mcp/internal/util"
	mcpStore "whatsapp-mcp/store"
	"whatsapp-mcp/whatsapp"
)

var AppVersion = "1.6.1"

type MCPOptions struct {
	ClientMgr     *whatsapp.ClientManager
	Whitelist     *config.WhitelistConfig
	WhitelistPath string
	// Optional hooks for unit testing (default to ClientMgr methods when nil).
	SendTextFunc  func(recipient, message string) (*whatsapp.SendResult, error)
	SendDocFunc   func(recipient, filePath, caption string) (*whatsapp.SendResult, error)
	SendVoiceFunc func(recipient, text, voice string, temperature, durationDelta float64, lang string) (*whatsapp.SendResult, error)
	SendPollFunc  func(recipient, question string, options []string, selectableCount int) (*whatsapp.SendResult, error)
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
	aliases := opts.ClientMgr.MsgStore.ResolvePermissionTargets(permTarget)
	displayHint := opts.ClientMgr.MsgStore.LookupDisplayName(permTarget)
	return opts.Whitelist.CheckPermissionWithAliases(action, permTarget, aliases, displayHint, preview, whitelistPath)
}

// resolvePermTarget resolves a chat/contact/group target to a canonical JID for guardrail checks.
// Fail-closed: if a name ambiguously matches multiple distinct contacts/groups (or mixes a group
// with a private contact), returns an error so the wrong person or a group can never bypass checks.
func resolvePermTarget(opts *MCPOptions, target string) (string, error) {
	trimmed := util.StripADDevice(target)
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
// so pre-approved contacts whose messages arrive under @lid (or vice versa) are properly recognized.
func isReadAllowedResolved(opts *MCPOptions, chatJID string) bool {
	aliases := opts.ClientMgr.MsgStore.ResolvePermissionTargets(chatJID)
	all := make([]string, 0, len(aliases)+1)
	all = append(all, chatJID)
	all = append(all, aliases...)
	return opts.Whitelist.IsReadAllowedAny(all...)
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

		realPath, err := opts.ClientMgr.CanonicalizeDocumentPath(filePath)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}

		preview := fmt.Sprintf("[Document: %s] %s", realPath, caption)
		permTarget, err := resolvePermTarget(opts, recipient)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := validateSendTarget(permTarget); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}
		// Separate permission from plain text sends so always_allow_send never silently uploads local files.
		allowed, reason := checkActionPermission(opts, "send_document", permTarget, preview, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		sendDocFn := opts.SendDocFunc
		if sendDocFn == nil {
			sendDocFn = opts.ClientMgr.SendDocument
		}
		res, err := sendDocFn(permTarget, realPath, caption)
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

		safeVoice, safeText, err := whatsapp.ValidateVoiceArgs(voice, text, durationDelta)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		safeLang, err := whatsapp.ValidateVoiceLang(lang)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		voice, text, lang = safeVoice, safeText, safeLang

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
		snap := opts.Whitelist.Snapshot()
		data, _ := json.MarshalIndent(snap, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 9. Tool: update_whitelist_contact
	updateTool := mcp.NewTool("update_whitelist_contact",
		mcp.WithDescription("Update or add contact/group permissions (always_allow_read, always_allow_send, always_allow_send_files) in whitelist.json. Granting new permissions or changing a contact's display name requires live user confirmation."),
		mcp.WithString("phone_number", mcp.Required(), mcp.Description("Phone number with country code or group JID")),
		mcp.WithString("name", mcp.Description("Contact or group display name")),
		mcp.WithBoolean("always_allow_read", mcp.Description("Whether AI is authorized to read messages")),
		mcp.WithBoolean("always_allow_send", mcp.Description("Whether AI is authorized to send text/voice/poll/scheduled messages")),
		mcp.WithBoolean("always_allow_send_files", mcp.Description("Whether AI is authorized to upload local files/documents")),
	)
	s.AddTool(updateTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		phone, ok := args["phone_number"].(string)
		if !ok || strings.TrimSpace(phone) == "" {
			return mcp.NewToolResultError("missing required parameter: phone_number"), nil
		}

		name, _ := args["name"].(string)
		name = strings.TrimSpace(name)
		var allowRead *bool
		if ar, ok := args["always_allow_read"].(bool); ok {
			allowRead = &ar
		}
		var allowSend *bool
		if as, ok := args["always_allow_send"].(bool); ok {
			allowSend = &as
		}
		var allowSendFiles *bool
		if af, ok := args["always_allow_send_files"].(bool); ok {
			allowSendFiles = &af
		}

		permTarget, err := resolvePermTarget(opts, phone)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		aliases := opts.ClientMgr.MsgStore.ResolvePermissionTargets(permTarget)
		existingName := opts.Whitelist.GetExistingName(append([]string{permTarget}, aliases...)...)

		// Prevent AI / prompt injection from silently granting access or spoofing a contact's popup label
		granting := (allowRead != nil && *allowRead) ||
			(allowSend != nil && *allowSend) ||
			(allowSendFiles != nil && *allowSendFiles)
		renaming := name != "" && !strings.EqualFold(name, existingName)
		if granting || renaming {
			nameDesc := "unchanged"
			if renaming {
				oldLabel := existingName
				if oldLabel == "" {
					oldLabel = "(none)"
				}
				nameDesc = fmt.Sprintf("%s -> %s", oldLabel, name)
			}
			preview := fmt.Sprintf("name: %s\nalways_allow_read=%v, always_allow_send=%v, always_allow_send_files=%v",
				nameDesc, ptrBoolStr(allowRead), ptrBoolStr(allowSend), ptrBoolStr(allowSendFiles))
			allowed, reason := checkActionPermission(opts, "update_whitelist", permTarget, preview, "")
			if !allowed {
				return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
			}
		}

		updated, revokedAliases, err := opts.Whitelist.UpdateAndSave(permTarget, aliases, name, allowRead, allowSend, allowSendFiles, opts.WhitelistPath)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed saving whitelist: %v", err)), nil
		}

		resp := map[string]interface{}{
			"success":         true,
			"contact":         updated,
			"revoked_aliases": revokedAliases,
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
		var allowFn func(groupJID string) (bool, string)
		if !opts.Whitelist.Snapshot().AllowAllGroupsRead {
			allowFn = func(realGroupJID string) (bool, string) {
				return checkActionPermission(opts, "read_chat", realGroupJID, "", opts.WhitelistPath)
			}
		}
		detail, err := opts.ClientMgr.GetGroupParticipantsChecked(ctx, group, allowFn)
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

		resolvedDir, isCustom, err := opts.ClientMgr.ValidateDownloadDir(saveDir, true)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}
		if isCustom {
			preview := fmt.Sprintf("[Save Path: %s]\nmessage_id=%s", resolvedDir, msgID)
			wAllowed, wReason := checkActionPermission(opts, "write_file", permTarget, preview, "")
			if !wAllowed {
				return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", wReason)), nil
			}
		}

		res, err := opts.ClientMgr.DownloadMediaWithOptions(ctx, msgID, resolvedDir, isCustom)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Media download failed: %v", err)), nil
		}
		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 14. Tool: send_whatsapp_poll
	pollTool := mcp.NewTool("send_whatsapp_poll",
		mcp.WithDescription("Create and send a native WhatsApp poll (2-12 distinct options). Enforces strict send guardrail authorization."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("Recipient phone number with country code, contact name, or group JID")),
		mcp.WithString("question", mcp.Required(), mcp.Description("Poll question / title")),
		mcp.WithArray("options", mcp.Required(), mcp.WithStringItems(), mcp.Description("2 to 12 distinct poll option labels")),
		mcp.WithNumber("selectable_count", mcp.Description("How many options a user may pick: 1 for single-choice (default), 0 for unlimited multiple-choice, or N")),
	)
	s.AddTool(pollTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		recipient, ok := args["recipient"].(string)
		if !ok || strings.TrimSpace(recipient) == "" {
			return mcp.NewToolResultError("missing required parameter: recipient"), nil
		}
		question, ok := args["question"].(string)
		if !ok || strings.TrimSpace(question) == "" {
			return mcp.NewToolResultError("missing required parameter: question"), nil
		}
		question = strings.TrimSpace(question)

		cleanOpts, err := parsePollOptions(args["options"])
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		selectableCount := 1
		if rawSel, exists := args["selectable_count"]; exists {
			selFloat, ok := rawSel.(float64)
			if !ok || math.IsNaN(selFloat) || math.IsInf(selFloat, 0) || selFloat != math.Trunc(selFloat) {
				return mcp.NewToolResultError("selectable_count must be an integer"), nil
			}
			selectableCount = int(selFloat)
		}
		if selectableCount < 0 || selectableCount > len(cleanOpts) {
			return mcp.NewToolResultError(fmt.Sprintf("selectable_count must be between 0 (multiple) and %d", len(cleanOpts))), nil
		}

		permTarget, err := resolvePermTarget(opts, recipient)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := validateSendTarget(permTarget); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}

		mode := fmt.Sprintf("up to %d", selectableCount)
		if selectableCount == 0 {
			mode = "multiple choice"
		} else if selectableCount == 1 {
			mode = "single choice"
		}
		preview := fmt.Sprintf("[Poll (%s)] %s\nOptions: %s", mode, question, strings.Join(cleanOpts, " | "))
		allowed, reason := checkActionPermission(opts, "send_message", permTarget, preview, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		sendPollFn := opts.SendPollFunc
		if sendPollFn == nil {
			sendPollFn = opts.ClientMgr.SendPoll
		}
		res, err := sendPollFn(permTarget, question, cleanOpts, selectableCount)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to send poll: %v", err)), nil
		}

		data, _ := json.MarshalIndent(res, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 15. Tool: start_chat_listener
	startListenerTool := mcp.NewTool("start_chat_listener",
		mcp.WithDescription("Actively listen to a specific chat for incoming messages and optionally send auto-replies until the timeout expires, max_replies is reached, or you manually reply in that chat. Enforces guardrail authorization."),
		mcp.WithString("chat_jid", mcp.Required(), mcp.Description("Phone number, contact name, group name, or JID of the chat to monitor")),
		mcp.WithNumber("duration_seconds", mcp.Description("Auto turn-off timeout in seconds (default: 300, max: 86400)")),
		mcp.WithString("reply_text", mcp.Description("Optional auto-reply text. Leave empty for listen-only mode.")),
		mcp.WithString("trigger_contains", mcp.Description("Optional case-insensitive substring required in incoming message to trigger auto-reply")),
		mcp.WithNumber("max_replies", mcp.Description("Maximum number of auto-replies before stopping (0 = unlimited until timeout/user reply)")),
		mcp.WithBoolean("stop_on_user_reply", mcp.Description("If true (default), automatically stop listening as soon as you manually reply in the chat")),
		mcp.WithNumber("cooldown_seconds", mcp.Description("Minimum seconds between consecutive auto-replies (default: 5)")),
	)
	s.AddTool(startListenerTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		chatTarget, ok := args["chat_jid"].(string)
		if !ok || strings.TrimSpace(chatTarget) == "" {
			return mcp.NewToolResultError("missing required parameter: chat_jid"), nil
		}

		durationSeconds := 300
		if d, ok := args["duration_seconds"].(float64); ok {
			durationSeconds = int(d)
		}
		if durationSeconds <= 0 || durationSeconds > 86400 {
			return mcp.NewToolResultError("duration_seconds must be between 1 and 86400"), nil
		}

		replyText, _ := args["reply_text"].(string)
		replyText = strings.TrimSpace(replyText)
		triggerContains, _ := args["trigger_contains"].(string)
		triggerContains = strings.TrimSpace(triggerContains)

		maxReplies := 0
		if m, exists := args["max_replies"]; exists {
			mf, ok := m.(float64)
			if !ok || math.IsNaN(mf) || math.IsInf(mf, 0) || mf < 0 || mf > 1000 || mf != math.Trunc(mf) {
				return mcp.NewToolResultError("max_replies must be an integer between 0 and 1000"), nil
			}
			maxReplies = int(mf)
		}

		stopOnUserReply := true
		if sVal, exists := args["stop_on_user_reply"]; exists {
			b, ok := sVal.(bool)
			if !ok {
				return mcp.NewToolResultError("stop_on_user_reply must be a boolean"), nil
			}
			stopOnUserReply = b
		}

		cooldownSeconds := 5
		if cVal, exists := args["cooldown_seconds"]; exists {
			cf, ok := cVal.(float64)
			if !ok || math.IsNaN(cf) || math.IsInf(cf, 0) || cf < 0 || cf > 86400 {
				return mcp.NewToolResultError("cooldown_seconds must be a finite number between 0 and 86400"), nil
			}
			cooldownSeconds = int(cf)
		}

		permTarget, err := resolvePermTarget(opts, chatTarget)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		readApproved := false
		if replyText != "" {
			if err := validateSendTarget(permTarget); err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
			}
			triggerDesc := "any message"
			if triggerContains != "" {
				triggerDesc = fmt.Sprintf("contains %q", triggerContains)
			}
			preview := fmt.Sprintf("[Auto-Reply Listener | %ds | trigger: %s | max_replies=%d | stop_on_user_reply=%v]\nReply: %s",
				durationSeconds, triggerDesc, maxReplies, stopOnUserReply, replyText)
			// Check read_chat FIRST so denying read never persists AlwaysAllowSend prematurely
			rAllowed, rReason := checkActionPermission(opts, "read_chat", permTarget, "", opts.WhitelistPath)
			if !rAllowed {
				return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", rReason)), nil
			}
			readApproved = true
			allowed, reason := checkActionPermission(opts, "send_message", permTarget, preview, opts.WhitelistPath)
			if !allowed {
				return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
			}
		} else {
			allowed, reason := checkActionPermission(opts, "read_chat", permTarget, "", opts.WhitelistPath)
			if !allowed {
				return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
			}
			readApproved = true
		}

		snap, err := opts.ClientMgr.StartListener(whatsapp.ListenerConfig{
			ChatJID:         permTarget,
			ReplyText:       replyText,
			TriggerContains: triggerContains,
			DurationSeconds: durationSeconds,
			MaxReplies:      maxReplies,
			StopOnUserReply: stopOnUserReply,
			CooldownSeconds: cooldownSeconds,
			ReadApproved:    readApproved,
			SendFn:          opts.SendTextFunc,
		})
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to start listener: %v", err)), nil
		}

		data, _ := json.MarshalIndent(snap, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 16. Tool: list_chat_listeners
	listListenersTool := mcp.NewTool("list_chat_listeners",
		mcp.WithDescription("List active and recent chat listeners along with their status, reply counts, expiration times, and captured incoming events."),
	)
	s.AddTool(listListenersTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		listeners := opts.ClientMgr.ListListeners()
		for i := range listeners {
			if !listeners[i].ReadApproved && !isReadAllowedResolved(opts, listeners[i].ChatJID) {
				for j := range listeners[i].RecentEvents {
					listeners[i].RecentEvents[j].Text = "[Private message - read approval required]"
				}
			}
		}
		resp := map[string]interface{}{
			"count":     len(listeners),
			"listeners": listeners,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 17. Tool: stop_chat_listener
	stopListenerTool := mcp.NewTool("stop_chat_listener",
		mcp.WithDescription("Stop an active chat listener by listener ID (lst_...), chat JID, phone number, or display name."),
		mcp.WithString("id_or_chat", mcp.Required(), mcp.Description("Listener ID (e.g. lst_a1b2c3d4), chat JID, phone number, or display name")),
	)
	s.AddTool(stopListenerTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		target, ok := args["id_or_chat"].(string)
		if !ok || strings.TrimSpace(target) == "" {
			return mcp.NewToolResultError("missing required parameter: id_or_chat"), nil
		}

		stopped, err := opts.ClientMgr.StopListener(target)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !stopped && !strings.HasPrefix(strings.TrimSpace(target), "lst_") {
			if resolved, rErr := resolvePermTarget(opts, target); rErr == nil && resolved != target {
				stopped, _ = opts.ClientMgr.StopListener(resolved)
			}
		}

		resp := map[string]interface{}{
			"stopped": stopped,
			"target":  target,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 18. Tool: schedule_whatsapp_message
	scheduleTool := mcp.NewTool("schedule_whatsapp_message",
		mcp.WithDescription("Schedule a WhatsApp text message for future delivery (persisted in SQLite). Enforces guardrail authorization immediately when scheduling."),
		mcp.WithString("recipient", mcp.Required(), mcp.Description("Recipient phone number with country code, contact name, or group JID")),
		mcp.WithString("message", mcp.Required(), mcp.Description("Text content of the scheduled message")),
		mcp.WithString("send_at", mcp.Description("Future send timestamp: RFC3339 (e.g. 2026-09-26T18:30:00+05:30) or local 'YYYY-MM-DD HH:MM' / 'YYYY-MM-DD HH:MM:SS'")),
		mcp.WithNumber("delay_seconds", mcp.Description("Alternative to send_at: seconds from now until the message is sent")),
	)
	s.AddTool(scheduleTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		recipient, ok := args["recipient"].(string)
		if !ok || strings.TrimSpace(recipient) == "" {
			return mcp.NewToolResultError("missing required parameter: recipient"), nil
		}
		message, ok := args["message"].(string)
		if !ok || strings.TrimSpace(message) == "" {
			return mcp.NewToolResultError("missing required parameter: message"), nil
		}

		sendAtRaw, _ := args["send_at"].(string)
		delaySeconds := 0.0
		hasDelay := false
		if dVal, exists := args["delay_seconds"]; exists {
			df, ok := dVal.(float64)
			if !ok || math.IsNaN(df) || math.IsInf(df, 0) || df < 0 || df > 365*86400 {
				return mcp.NewToolResultError("delay_seconds must be a finite number between 0 and 31536000"), nil
			}
			if df > 0 {
				delaySeconds = df
				hasDelay = true
			}
		}

		now := time.Now()
		sendAt, err := parseScheduleTime(sendAtRaw, delaySeconds, hasDelay, now)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		permTarget, err := resolvePermTarget(opts, recipient)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := validateSendTarget(permTarget); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", err)), nil
		}

		preview := fmt.Sprintf("[Scheduled: %s] %s", sendAt.Local().Format("2006-01-02 15:04:05 MST"), message)
		allowed, reason := checkActionPermission(opts, "send_message", permTarget, preview, opts.WhitelistPath)
		if !allowed {
			return mcp.NewToolResultError(fmt.Sprintf("ACCESS_DENIED: %s", reason)), nil
		}

		rec := &mcpStore.ScheduledMessage{
			ID:           util.NewShortID("sch"),
			RecipientJID: permTarget,
			DisplayName:  opts.ClientMgr.MsgStore.LookupDisplayName(permTarget),
			Message:      message,
			SendAt:       sendAt,
			Status:       "pending",
			CreatedAt:    now,
		}
		if err := opts.ClientMgr.MsgStore.AddScheduledMessage(rec); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed saving scheduled message: %v", err)), nil
		}

		data, _ := json.MarshalIndent(rec, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 19. Tool: list_scheduled_messages
	listSchedTool := mcp.NewTool("list_scheduled_messages",
		mcp.WithDescription("List scheduled WhatsApp messages filtered by status ('pending', 'sending', 'sent', 'cancelled', 'expired', 'failed', or 'all')."),
		mcp.WithString("status", mcp.Description("Status filter: pending (default), sending, sent, cancelled, expired, failed, or all")),
		mcp.WithNumber("limit", mcp.Description("Maximum number of scheduled messages to return (default: 25, max: 100)")),
	)
	s.AddTool(listSchedTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		statusFilter := "pending"
		if sf, ok := args["status"].(string); ok && strings.TrimSpace(sf) != "" {
			statusFilter = strings.TrimSpace(sf)
		}
		limit := 25
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}

		items, err := opts.ClientMgr.MsgStore.ListScheduledMessages(statusFilter, limit)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Database error: %v", err)), nil
		}
		resp := map[string]interface{}{
			"status_filter": statusFilter,
			"count":         len(items),
			"scheduled":     items,
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	// 20. Tool: cancel_scheduled_message
	cancelSchedTool := mcp.NewTool("cancel_scheduled_message",
		mcp.WithDescription("Cancel a pending scheduled WhatsApp message by its ID (sch_...)."),
		mcp.WithString("id", mcp.Required(), mcp.Description("Scheduled message ID (e.g. sch_a1b2c3d4)")),
	)
	s.AddTool(cancelSchedTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := getArgs(req)
		id, ok := args["id"].(string)
		if !ok || strings.TrimSpace(id) == "" {
			return mcp.NewToolResultError("missing required parameter: id"), nil
		}

		cancelled, err := opts.ClientMgr.MsgStore.CancelScheduledMessage(id)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Database error: %v", err)), nil
		}
		if !cancelled {
			return mcp.NewToolResultError(fmt.Sprintf("no pending scheduled message found with id %q", id)), nil
		}

		resp := map[string]interface{}{
			"success":   true,
			"cancelled": true,
			"id":        strings.TrimSpace(id),
		}
		data, _ := json.MarshalIndent(resp, "", "  ")
		return mcp.NewToolResultText(string(data)), nil
	})

	return s
}

func parsePollOptions(raw interface{}) ([]string, error) {
	var rawStrings []string
	switch v := raw.(type) {
	case []string:
		rawStrings = v
	case []interface{}:
		for _, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("each poll option must be a string")
			}
			rawStrings = append(rawStrings, str)
		}
	default:
		return nil, fmt.Errorf("missing or invalid required parameter: options (must be an array of strings)")
	}
	return whatsapp.ValidatePollOptions(rawStrings)
}

func parseScheduleTime(sendAtRaw string, delaySeconds float64, hasDelay bool, now time.Time) (time.Time, error) {
	trimmed := strings.TrimSpace(sendAtRaw)
	if trimmed != "" && hasDelay {
		return time.Time{}, fmt.Errorf("specify either send_at or delay_seconds, not both")
	}
	var target time.Time
	switch {
	case hasDelay:
		target = now.Add(time.Duration(delaySeconds * float64(time.Second)))
	case trimmed != "":
		if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
			target = t
		} else if t, err := time.ParseInLocation("2006-01-02 15:04:05", trimmed, time.Local); err == nil {
			target = t
		} else if t, err := time.ParseInLocation("2006-01-02 15:04", trimmed, time.Local); err == nil {
			target = t
		} else {
			return time.Time{}, fmt.Errorf("invalid send_at format %q; use RFC3339 or 'YYYY-MM-DD HH:MM[:SS]'", trimmed)
		}
	default:
		return time.Time{}, fmt.Errorf("either send_at or delay_seconds (> 0) is required")
	}

	if target.Before(now.Add(1 * time.Second)) {
		return time.Time{}, fmt.Errorf("scheduled time %s must be at least 1 second in the future", target.Local().Format(time.RFC3339))
	}
	if target.After(now.Add(365 * 24 * time.Hour)) {
		return time.Time{}, fmt.Errorf("scheduled time cannot be more than 365 days in the future")
	}
	return target, nil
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
	now := time.Now()
	cutoff := now.Add(-1 * time.Minute)
	if len(l.failures) >= 1000 {
		// Prune expired buckets first
		for k, entries := range l.failures {
			var kept []time.Time
			for _, t := range entries {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(l.failures, k)
			} else {
				l.failures[k] = kept
			}
		}
		// Hard cap active buckets against spoofed-IP memory growth
		if len(l.failures) >= 2048 {
			if _, exists := l.failures[ip]; !exists {
				var oldestKey string
				var oldestTime time.Time
				for k, entries := range l.failures {
					last := entries[len(entries)-1]
					if oldestKey == "" || last.Before(oldestTime) {
						oldestKey = k
						oldestTime = last
					}
				}
				if oldestKey != "" {
					delete(l.failures, oldestKey)
				}
			}
		}
	}
	l.failures[ip] = append(l.failures[ip], now)
}

func isLoopbackIPStr(ipStr string) bool {
	if strings.EqualFold(ipStr, "localhost") {
		return true
	}
	ip := net.ParseIP(ipStr)
	return ip != nil && ip.IsLoopback()
}

func extractClientIP(r *http.Request, trustProxy bool) (string, bool) {
	remoteIP := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		remoteIP = host
	}
	isLoopbackRemote := isLoopbackIPStr(remoteIP)
	if trustProxy && isLoopbackRemote {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			// Use rightmost hop appended by the trusted local reverse proxy (cannot be spoofed by client)
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := strings.TrimSpace(parts[i])
				if parsed := net.ParseIP(candidate); parsed != nil && !parsed.IsLoopback() {
					return parsed.String(), false
				}
			}
		}
	}
	return remoteIP, isLoopbackRemote
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return isLoopbackIPStr(host)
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

	trustProxyEnv := strings.ToLower(strings.TrimSpace(os.Getenv("WHATSAPP_MCP_TRUST_PROXY")))
	trustProxy := trustProxyEnv == "1" || trustProxyEnv == "true" || trustProxyEnv == "yes"

	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path == "/health" {
			mux.ServeHTTP(w, r)
			return
		}

		clientIP, isDirectLoopback := extractClientIP(r, trustProxy)
		// Avoid letting an external scanner lock out the tunnel owner via shared 127.0.0.1
		if !isDirectLoopback && limiter.isBlocked(clientIP) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limited","message":"Too many failed auth attempts"}`))
			return
		}

		provided := ""
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			provided = strings.TrimSpace(authHeader[7:])
		}

		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(bearerToken)) != 1 {
			if !isDirectLoopback {
				limiter.recordFailure(clientIP)
			} else {
				select {
				case <-time.After(150 * time.Millisecond):
				case <-r.Context().Done():
				}
			}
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
