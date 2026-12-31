package server

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	_ "github.com/mattn/go-sqlite3"

	"whatsapp-mcp/config"
	mcpStore "whatsapp-mcp/store"
	"whatsapp-mcp/whatsapp"
)

type testHarness struct {
	mcpSrv     *server.MCPServer
	opts       *MCPOptions
	db         *sql.DB
	wlPath     string
	sendCalls  int
	docCalls   int
	voiceCalls int
	pollCalls  int
	lastTo     string
}

func newSecurityHarness(t *testing.T, wl *config.WhitelistConfig) *testHarness {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	// Create minimal whatsmeow tables used by ResolvePermissionTargets / LookupDisplayName
	schema := []string{
		`CREATE TABLE whatsmeow_contacts (
			our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT, redacted_phone TEXT
		);`,
		`CREATE TABLE whatsmeow_lid_map (lid TEXT, pn TEXT);`,
	}
	for _, q := range schema {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("init whatsmeow schema: %v", err)
		}
	}

	ms, err := mcpStore.NewMessageStore(db)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}

	wlPath := filepath.Join(t.TempDir(), "whitelist.json")
	if wl == nil {
		wl = &config.WhitelistConfig{AllowAllGroupsRead: true, Contacts: map[string]config.ContactPermission{}}
	}
	if wl.Contacts == nil {
		wl.Contacts = map[string]config.ContactPermission{}
	}

	h := &testHarness{
		db:     db,
		wlPath: wlPath,
	}
	h.opts = &MCPOptions{
		ClientMgr: &whatsapp.ClientManager{
			DB:       db,
			MsgStore: ms,
			DBPath:   filepath.Join(t.TempDir(), "test.sqlite3"),
		},
		Whitelist:     wl,
		WhitelistPath: wlPath,
		SendTextFunc: func(recipient, message string) (*whatsapp.SendResult, error) {
			h.sendCalls++
			h.lastTo = recipient
			return &whatsapp.SendResult{ID: "TEST_MSG", Recipient: recipient, Timestamp: time.Now(), Status: "delivered"}, nil
		},
		SendDocFunc: func(recipient, filePath, caption string) (*whatsapp.SendResult, error) {
			h.docCalls++
			h.lastTo = recipient
			return &whatsapp.SendResult{ID: "TEST_DOC", Recipient: recipient, Timestamp: time.Now(), Status: "delivered"}, nil
		},
		SendVoiceFunc: func(recipient, text, voice string, temperature, durationDelta float64, lang string) (*whatsapp.SendResult, error) {
			h.voiceCalls++
			h.lastTo = recipient
			return &whatsapp.SendResult{ID: "TEST_VOICE", Recipient: recipient, Timestamp: time.Now(), Status: "delivered"}, nil
		},
		SendPollFunc: func(recipient, question string, options []string, selectableCount int) (*whatsapp.SendResult, error) {
			h.pollCalls++
			h.lastTo = recipient
			return &whatsapp.SendResult{ID: "TEST_POLL", Recipient: recipient, Timestamp: time.Now(), Status: "delivered"}, nil
		},
	}
	h.mcpSrv = CreateServer(h.opts)
	return h
}

func (h *testHarness) callTool(t *testing.T, name string, args map[string]any) (string, bool) {
	t.Helper()
	srvTool := h.mcpSrv.GetTool(name)
	if srvTool == nil {
		t.Fatalf("tool %q not registered", name)
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := srvTool.Handler(context.Background(), req)
	if err != nil {
		t.Fatalf("tool %q returned unexpected error: %v", name, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

func mockPrompt(t *testing.T, fn func(action, name, target, preview string) string) {
	t.Helper()
	orig := config.PromptFunc
	config.PromptFunc = fn
	t.Cleanup(func() { config.PromptFunc = orig })
}

func TestSecurity_UnlistedContactCannotBeSentWithoutPopup(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	promptCalls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		if action != "send_message" || preview != "Hello stranger" {
			t.Errorf("unexpected prompt args: action=%q preview=%q", action, preview)
		}
		return "deny"
	})

	txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "15559990001",
		"message":   "Hello stranger",
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected ACCESS_DENIED error, got isErr=%v text=%s", isErr, txt)
	}
	if promptCalls != 1 {
		t.Fatalf("expected guardrail popup to trigger once, got %d", promptCalls)
	}
	if h.sendCalls != 0 {
		t.Fatalf("CRITICAL: message was sent without approval! sendCalls=%d", h.sendCalls)
	}
}

func TestSecurity_ReadOnlyContactCannotReceiveSendWithoutPopup(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{
		AllowAllGroupsRead: true,
		Contacts: map[string]config.ContactPermission{
			"15551112222": {Name: "ReadOnlyFriend", AlwaysAllowRead: true, AlwaysAllowSend: false},
		},
	})
	promptCalls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		return "deny"
	})

	txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "15551112222",
		"message":   "accidental message",
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected ACCESS_DENIED, got isErr=%v text=%s", isErr, txt)
	}
	if promptCalls != 1 || h.sendCalls != 0 {
		t.Fatalf("expected 1 popup and 0 sends, got prompt=%d send=%d", promptCalls, h.sendCalls)
	}
}

func TestSecurity_GroupReadApprovalDoesNotBypassGroupSend(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	promptCalls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		return "deny"
	})

	txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "120363000000000001@g.us",
		"message":   "accidental group blast",
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected ACCESS_DENIED, got isErr=%v text=%s", isErr, txt)
	}
	if promptCalls != 1 || h.sendCalls != 0 {
		t.Fatalf("expected 1 popup and 0 sends for group send, got prompt=%d send=%d", promptCalls, h.sendCalls)
	}
}

func TestSecurity_DocumentAndVoiceToolsAlwaysRequireApproval(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	var seenPreviews []string
	var seenActions []string
	mockPrompt(t, func(action, name, target, preview string) string {
		seenActions = append(seenActions, action)
		seenPreviews = append(seenPreviews, preview)
		return "deny"
	})

	pdfPath := filepath.Join(t.TempDir(), "secret.pdf")
	if err := os.WriteFile(pdfPath, []byte("confidential"), 0600); err != nil {
		t.Fatalf("write temp pdf: %v", err)
	}

	if _, isErr := h.callTool(t, "send_whatsapp_document", map[string]any{
		"recipient": "15559990002",
		"file_path": pdfPath,
		"caption":   "confidential",
	}); !isErr {
		t.Fatalf("expected document send to be denied")
	}
	if _, isErr := h.callTool(t, "send_whatsapp_voice_message", map[string]any{
		"recipient": "15559990002",
		"text":      "secret voice note",
	}); !isErr {
		t.Fatalf("expected voice send to be denied")
	}
	if h.docCalls != 0 || h.voiceCalls != 0 {
		t.Fatalf("CRITICAL: media sent without approval! doc=%d voice=%d", h.docCalls, h.voiceCalls)
	}
	if len(seenActions) != 2 || seenActions[0] != "send_document" || seenActions[1] != "send_message" {
		t.Fatalf("unexpected actions: %+v", seenActions)
	}
	if len(seenPreviews) != 2 || !strings.HasPrefix(seenPreviews[0], "[Document:") || !strings.HasPrefix(seenPreviews[1], "[Voice Message]") {
		t.Fatalf("unexpected previews: %+v", seenPreviews)
	}

	// AlwaysAllowSend (plain text) must NOT authorize send_whatsapp_document
	h2 := newSecurityHarness(t, &config.WhitelistConfig{
		Contacts: map[string]config.ContactPermission{
			"15559990002": {Name: "Friend", AlwaysAllowSend: true, AlwaysAllowSendFiles: false},
		},
	})
	if txt, isErr := h2.callTool(t, "send_whatsapp_document", map[string]any{
		"recipient": "15559990002",
		"file_path": pdfPath,
	}); !isErr || !strings.Contains(txt, "ACCESS_DENIED") || h2.docCalls != 0 {
		t.Fatalf("CRITICAL: AlwaysAllowSend bypassed document guardrail! isErr=%v doc=%d text=%s", isErr, h2.docCalls, txt)
	}
}

func TestSecurity_AmbiguousContactsAndGroupsFailClosed(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{
		AllowAllGroupsRead: true,
		Contacts: map[string]config.ContactPermission{
			"15551110001": {Name: "Alice", AlwaysAllowRead: true, AlwaysAllowSend: true},
		},
	})
	// Two contacts both contain "Alice" (one whitelisted, one stranger)
	_, _ = h.db.Exec(`INSERT INTO whatsmeow_contacts (their_jid, full_name) VALUES ('15551110001@s.whatsapp.net', 'Alice Home')`)
	_, _ = h.db.Exec(`INSERT INTO whatsmeow_contacts (their_jid, full_name) VALUES ('15559990009@s.whatsapp.net', 'Alice Stranger')`)
	// Group + private contact sharing "Study"
	_, _ = h.db.Exec(`INSERT INTO whatsmeow_contacts (their_jid, full_name) VALUES ('15553330001@s.whatsapp.net', 'Study Friend')`)
	_ = h.opts.ClientMgr.MsgStore.UpsertChatMeta("120363000000000099@g.us", "Study Group", 0, true)

	promptCalls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		return "always"
	})

	txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "Alice",
		"message":   "sensitive",
	})
	if !isErr || !strings.Contains(strings.ToLower(txt), "ambiguous") || h.sendCalls != 0 {
		t.Fatalf("expected ambiguous contact send to fail closed, got isErr=%v send=%d text=%s", isErr, h.sendCalls, txt)
	}

	txt2, isErr2 := h.callTool(t, "read_chat_messages", map[string]any{
		"chat_jid": "Study",
	})
	if !isErr2 || !strings.Contains(strings.ToLower(txt2), "ambiguous") {
		t.Fatalf("expected ambiguous group/contact read to fail closed, got isErr=%v text=%s", isErr2, txt2)
	}
	if promptCalls != 0 {
		t.Fatalf("ambiguous target should fail before prompting")
	}
}

func TestSecurity_UnresolvedRawNameCannotBypassToSubstringContact(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{
		Contacts: map[string]config.ContactPermission{
			"15554444444": {Name: "Bob", AlwaysAllowSend: true},
		},
	})
	// Note: "Bob" does NOT match exact full_name, only substring "Bobby Stranger"
	_, _ = h.db.Exec(`INSERT INTO whatsmeow_contacts (their_jid, full_name) VALUES ('15559999999@s.whatsapp.net', 'Bobby Stranger')`)

	// Unresolved substring now resolves to 15559999999@s.whatsapp.net (NOT Bob's 15554444444!) -> must trigger popup!
	promptCalls := 0
	var promptedTarget string
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		promptedTarget = target
		return "deny"
	})

	txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "Bob",
		"message":   "hi Bob",
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") || h.sendCalls != 0 {
		t.Fatalf("CRITICAL: Bob's whitelist allowed sending to Bobby Stranger! isErr=%v send=%d text=%s", isErr, h.sendCalls, txt)
	}
	if promptCalls != 1 || promptedTarget != "15559999999@s.whatsapp.net" {
		t.Fatalf("expected popup for 15559999999@s.whatsapp.net, got calls=%d target=%q", promptCalls, promptedTarget)
	}

	// Completely unknown raw name with no DB match must be refused without sending
	txt2, isErr2 := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "NonExistentPerson",
		"message":   "hi",
	})
	if !isErr2 || h.sendCalls != 0 {
		t.Fatalf("expected unresolved name to fail closed, got isErr=%v send=%d text=%s", isErr2, h.sendCalls, txt2)
	}
}

func TestSecurity_BroadcastAndNewsletterBlocked(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	mockPrompt(t, func(action, name, target, preview string) string {
		t.Fatalf("popup should not even be shown for blocked broadcast/newsletter target %q", target)
		return "always"
	})

	for _, target := range []string{"status@broadcast", "120363000000000001@newsletter"} {
		txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
			"recipient": target,
			"message":   "oops",
		})
		if !isErr || !strings.Contains(txt, "blocked") || h.sendCalls != 0 {
			t.Fatalf("expected %s to be blocked, got isErr=%v send=%d text=%s", target, isErr, h.sendCalls, txt)
		}
	}
}

func TestSecurity_PopupShowsResolvedNameAndPersistsAlwaysAllow(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	_, _ = h.db.Exec(`INSERT INTO whatsmeow_contacts (their_jid, full_name) VALUES ('15558887777@s.whatsapp.net', 'Rahul Sharma')`)

	var seenName string
	calls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		calls++
		seenName = name
		if calls == 1 {
			return "once" // Send (once)
		}
		return "always" // Always Allow Permission
	})

	// 1st send: "Send" (once) — succeeds, does NOT persist
	if txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "15558887777",
		"message":   "first",
	}); isErr || h.sendCalls != 1 {
		t.Fatalf("expected 1st send (once) to succeed, got isErr=%v send=%d text=%s", isErr, h.sendCalls, txt)
	}
	if seenName != "Rahul Sharma" {
		t.Fatalf("expected popup display name 'Rahul Sharma', got %q", seenName)
	}
	if h.opts.Whitelist.IsReadAllowed("15558887777") {
		t.Fatalf("send once must not grant read permission")
	}

	// 2nd send: still prompts, user picks "Always Allow Permission"
	if txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "15558887777",
		"message":   "second",
	}); isErr || h.sendCalls != 2 || calls != 2 {
		t.Fatalf("expected 2nd send to prompt and succeed, got calls=%d send=%d text=%s", calls, h.sendCalls, txt)
	}

	// 3rd send: now permanently approved — zero popup!
	if txt, isErr := h.callTool(t, "send_whatsapp_message", map[string]any{
		"recipient": "15558887777",
		"message":   "third",
	}); isErr || h.sendCalls != 3 || calls != 2 {
		t.Fatalf("expected 3rd send to bypass popup, got calls=%d send=%d text=%s", calls, h.sendCalls, txt)
	}

	// Verify persisted JSON kept read=false
	reloaded, err := config.LoadWhitelist(h.wlPath)
	if err != nil {
		t.Fatalf("reload whitelist: %v", err)
	}
	entry := reloaded.Contacts["15558887777"]
	if !entry.AlwaysAllowSend || entry.AlwaysAllowRead {
		t.Fatalf("unexpected persisted entry: %+v", entry)
	}
}

func TestSecurity_UpdateWhitelistRequiresApprovalAndRollsBackOnSaveError(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	mockPrompt(t, func(action, name, target, preview string) string {
		return "deny"
	})

	txt, isErr := h.callTool(t, "update_whitelist_contact", map[string]any{
		"phone_number":      "15556667777",
		"name":              "Attacker",
		"always_allow_send": true,
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected silent whitelist grant to be denied, got isErr=%v text=%s", isErr, txt)
	}

	// Now approve, but make Save fail (set path to a directory) -> must roll back!
	mockPrompt(t, func(action, name, target, preview string) string {
		return "always"
	})
	h.opts.WhitelistPath = t.TempDir()
	txt2, isErr2 := h.callTool(t, "update_whitelist_contact", map[string]any{
		"phone_number":      "15556667777",
		"name":              "Friend",
		"always_allow_send": true,
	})
	if !isErr2 || !strings.Contains(strings.ToLower(txt2), "failed saving") {
		t.Fatalf("expected save failure error, got isErr=%v text=%s", isErr2, txt2)
	}
	if _, exists := h.opts.Whitelist.Contacts["15556667777"]; exists {
		t.Fatalf("expected failed update_whitelist_contact to roll back in-memory state")
	}
}

func TestSecurity_PollRequiresApprovalAndValidatesOptions(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	var seenPreview string
	promptCalls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		seenPreview = preview
		return "deny"
	})

	// Invalid poll (<2 distinct options) fails before popup
	if txt, isErr := h.callTool(t, "send_whatsapp_poll", map[string]any{
		"recipient": "15559990003",
		"question":  "Lunch?",
		"options":   []any{"Pizza", "pizza"},
	}); !isErr || !strings.Contains(txt, "at least 2") || promptCalls != 0 {
		t.Fatalf("expected <2 distinct options error before popup, isErr=%v prompts=%d text=%s", isErr, promptCalls, txt)
	}

	// Broadcast blocked before popup
	if txt, isErr := h.callTool(t, "send_whatsapp_poll", map[string]any{
		"recipient": "status@broadcast",
		"question":  "Lunch?",
		"options":   []any{"Pizza", "Sushi"},
	}); !isErr || !strings.Contains(txt, "blocked") || promptCalls != 0 {
		t.Fatalf("expected broadcast poll blocked before popup, isErr=%v prompts=%d text=%s", isErr, promptCalls, txt)
	}

	// Unlisted contact triggers popup and denies
	if txt, isErr := h.callTool(t, "send_whatsapp_poll", map[string]any{
		"recipient":        "15559990003",
		"question":         "Dinner tonight?",
		"options":          []any{"Tacos", "Pasta"},
		"selectable_count": float64(0),
	}); !isErr || !strings.Contains(txt, "ACCESS_DENIED") || h.pollCalls != 0 {
		t.Fatalf("CRITICAL: poll sent without approval! isErr=%v pollCalls=%d text=%s", isErr, h.pollCalls, txt)
	}
	if !strings.Contains(seenPreview, "[Poll (multiple choice)]") || !strings.Contains(seenPreview, "Tacos | Pasta") {
		t.Fatalf("unexpected poll preview: %q", seenPreview)
	}

	// Approved once sends poll
	mockPrompt(t, func(action, name, target, preview string) string { return "once" })
	if txt, isErr := h.callTool(t, "send_whatsapp_poll", map[string]any{
		"recipient":        "15559990003",
		"question":         "Dinner tonight?",
		"options":          []any{"Tacos", "Pasta"},
		"selectable_count": float64(1),
	}); isErr || h.pollCalls != 1 {
		t.Fatalf("expected approved poll send, isErr=%v pollCalls=%d text=%s", isErr, h.pollCalls, txt)
	}
}

func TestSecurity_ChatListenerEnforcesSendOrReadGuardrail(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	var lastAction, lastPreview string
	mockPrompt(t, func(action, name, target, preview string) string {
		lastAction = action
		lastPreview = preview
		return "deny"
	})

	// Auto-reply listener checks read_chat FIRST so denying read never persists send permission
	if txt, isErr := h.callTool(t, "start_chat_listener", map[string]any{
		"chat_jid":         "15557770001",
		"reply_text":       "Auto reply test",
		"duration_seconds": float64(120),
		"max_replies":      float64(2),
	}); !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected auto-reply listener denied on read_chat, isErr=%v text=%s", isErr, txt)
	}
	if lastAction != "read_chat" {
		t.Fatalf("expected read_chat checked first for auto-reply listener, got %q", lastAction)
	}

	// Once read_chat is approved, send_message must still prompt with Auto-Reply Listener preview
	mockPrompt(t, func(action, name, target, preview string) string {
		lastAction = action
		lastPreview = preview
		if action == "read_chat" {
			return "once"
		}
		return "deny"
	})
	if txt, isErr := h.callTool(t, "start_chat_listener", map[string]any{
		"chat_jid":         "15557770001",
		"reply_text":       "Auto reply test",
		"duration_seconds": float64(120),
		"max_replies":      float64(2),
	}); !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected auto-reply listener denied on send_message, isErr=%v text=%s", isErr, txt)
	}
	if lastAction != "send_message" || !strings.Contains(lastPreview, "Auto-Reply Listener") {
		t.Fatalf("expected send_message auto-reply preview, got action=%q preview=%q", lastAction, lastPreview)
	}

	// Listen-only mode requires read_chat approval
	mockPrompt(t, func(action, name, target, preview string) string {
		lastAction = action
		lastPreview = preview
		return "deny"
	})
	if txt, isErr := h.callTool(t, "start_chat_listener", map[string]any{
		"chat_jid": "15557770001",
	}); !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected listen-only listener denied for unlisted 1-on-1, isErr=%v text=%s", isErr, txt)
	}
	if lastAction != "read_chat" {
		t.Fatalf("expected read_chat check for listen-only mode, got %q", lastAction)
	}

	// Approve auto-reply once, verify list & stop work
	mockPrompt(t, func(action, name, target, preview string) string { return "once" })
	txt, isErr := h.callTool(t, "start_chat_listener", map[string]any{
		"chat_jid":         "15557770001",
		"reply_text":       "On my way",
		"duration_seconds": float64(60),
	})
	if isErr || !strings.Contains(txt, `"status": "active"`) {
		t.Fatalf("expected active listener after approval, isErr=%v text=%s", isErr, txt)
	}
	listTxt, listErr := h.callTool(t, "list_chat_listeners", map[string]any{})
	if listErr || !strings.Contains(listTxt, "15557770001") {
		t.Fatalf("expected listener in list, isErr=%v text=%s", listErr, listTxt)
	}
	stopTxt, stopErr := h.callTool(t, "stop_chat_listener", map[string]any{"id_or_chat": "15557770001"})
	if stopErr || !strings.Contains(stopTxt, `"stopped": true`) {
		t.Fatalf("expected stop_chat_listener success, isErr=%v text=%s", stopErr, stopTxt)
	}
}

func TestSecurity_ScheduleMessageEnforcesGuardrailAndLifecycle(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	var seenPreview string
	promptCalls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		seenPreview = preview
		return "deny"
	})

	// Past timestamp fails before popup
	if txt, isErr := h.callTool(t, "schedule_whatsapp_message", map[string]any{
		"recipient": "15558880001",
		"message":   "old",
		"send_at":   time.Now().Add(-10 * time.Minute).Format(time.RFC3339),
	}); !isErr || !strings.Contains(txt, "in the future") || promptCalls != 0 {
		t.Fatalf("expected past time rejection before popup, isErr=%v prompts=%d text=%s", isErr, promptCalls, txt)
	}

	// Broadcast target blocked before popup
	if txt, isErr := h.callTool(t, "schedule_whatsapp_message", map[string]any{
		"recipient":     "120363000000000001@newsletter",
		"message":       "spam",
		"delay_seconds": float64(60),
	}); !isErr || !strings.Contains(txt, "blocked") || promptCalls != 0 {
		t.Fatalf("expected newsletter schedule blocked before popup, isErr=%v prompts=%d text=%s", isErr, promptCalls, txt)
	}

	// Denied send does not persist anything to SQLite
	if txt, isErr := h.callTool(t, "schedule_whatsapp_message", map[string]any{
		"recipient":     "15558880001",
		"message":       "secret later",
		"delay_seconds": float64(120),
	}); !isErr || !strings.Contains(txt, "ACCESS_DENIED") {
		t.Fatalf("expected schedule denial, isErr=%v text=%s", isErr, txt)
	}
	if !strings.Contains(seenPreview, "[Scheduled:") {
		t.Fatalf("expected [Scheduled: ...] preview, got %q", seenPreview)
	}
	items, _ := h.opts.ClientMgr.MsgStore.ListScheduledMessages("all", 10)
	if len(items) != 0 {
		t.Fatalf("CRITICAL: denied scheduled message was persisted! items=%+v", items)
	}

	// Approved once persists as pending, shows in list, and can be cancelled
	mockPrompt(t, func(action, name, target, preview string) string { return "once" })
	if txt, isErr := h.callTool(t, "schedule_whatsapp_message", map[string]any{
		"recipient":     "15558880001",
		"message":       "Reminder ping",
		"delay_seconds": float64(120),
	}); isErr || !strings.Contains(txt, `"status": "pending"`) {
		t.Fatalf("expected pending scheduled message, isErr=%v text=%s", isErr, txt)
	}
	items, _ = h.opts.ClientMgr.MsgStore.ListScheduledMessages("pending", 10)
	if len(items) != 1 {
		t.Fatalf("expected 1 pending item, got %+v", items)
	}
	cancelTxt, cancelErr := h.callTool(t, "cancel_scheduled_message", map[string]any{"id": items[0].ID})
	if cancelErr || !strings.Contains(cancelTxt, `"cancelled": true`) {
		t.Fatalf("expected cancellation success, isErr=%v text=%s", cancelErr, cancelTxt)
	}
}

func TestSecurity_AutoReplyListenerCannotBypassReadGuardrail(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{
		AllowAllGroupsRead: false,
		Contacts: map[string]config.ContactPermission{
			"15557770099": {Name: "SendOnly", AlwaysAllowSend: true, AlwaysAllowRead: false},
		},
	})
	var seenAction string
	mockPrompt(t, func(action, name, target, preview string) string {
		seenAction = action
		return "deny"
	})

	txt, isErr := h.callTool(t, "start_chat_listener", map[string]any{
		"chat_jid":   "15557770099",
		"reply_text": "Hello",
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") || seenAction != "read_chat" {
		t.Fatalf("CRITICAL: send-only contact bypassed read_chat on auto-reply listener! isErr=%v action=%q text=%s", isErr, seenAction, txt)
	}

	// Verify list_chat_listeners redacts events if ReadApproved=false
	_, err := h.opts.ClientMgr.StartListener(whatsapp.ListenerConfig{
		ChatJID: "15557770099@s.whatsapp.net", DurationSeconds: 60, ReadApproved: false,
	})
	if err != nil {
		t.Fatalf("StartListener: %v", err)
	}
	h.opts.ClientMgr.ProcessListenerMessage("15557770099@s.whatsapp.net", "S1", "SendOnly", "top secret private text", false, time.Now())
	listTxt, listErr := h.callTool(t, "list_chat_listeners", map[string]any{})
	if listErr || strings.Contains(listTxt, "top secret private text") {
		t.Fatalf("CRITICAL: list_chat_listeners leaked unread private message! text=%s", listTxt)
	}
}

func TestSecurity_ListWhitelistConcurrentRace(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	var wg sync.WaitGroup
	tr := true
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = h.callTool(t, "list_whitelist", map[string]any{})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				h.opts.Whitelist.UpdateContact("15551119999", "RaceTest", &tr, &tr)
			}
		}()
	}
	wg.Wait()
}

func TestSecurity_UpdateWhitelistBlocksSilentNameSpoof(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	var seenPreview string
	promptCalls := 0
	mockPrompt(t, func(action, name, target, preview string) string {
		promptCalls++
		seenPreview = preview
		return "deny"
	})

	txt, isErr := h.callTool(t, "update_whitelist_contact", map[string]any{
		"phone_number": "15556660000",
		"name":         "Mom",
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") || promptCalls != 1 {
		t.Fatalf("CRITICAL: silent contact rename bypassed guardrail! isErr=%v prompts=%d text=%s", isErr, promptCalls, txt)
	}
	if !strings.Contains(seenPreview, "Mom") {
		t.Fatalf("expected new name in popup preview, got %q", seenPreview)
	}
}

func TestSecurity_DownloadMediaPromptsForCustomSaveDir(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	_ = h.opts.ClientMgr.MsgStore.SaveMessageWithMedia(&mcpStore.MessageRecord{
		ID: "MEDIA_1", ChatJID: "120363000000000001@g.us", SenderJID: "15551110001@s.whatsapp.net",
		SenderName: "Member", Text: "[Document: a.pdf]", Timestamp: time.Now(), IsGroup: true,
	}, `{"type":"document","direct_path":"/x","file_name":"a.pdf"}`)

	var seenAction string
	mockPrompt(t, func(action, name, target, preview string) string {
		seenAction = action
		return "deny"
	})

	outsideDir := filepath.Join(t.TempDir(), "startup")
	txt, isErr := h.callTool(t, "download_media", map[string]any{
		"message_id": "MEDIA_1",
		"save_dir":   outsideDir,
	})
	if !isErr || !strings.Contains(txt, "ACCESS_DENIED") || seenAction != "write_file" {
		t.Fatalf("CRITICAL: custom save_dir did not require write_file approval! isErr=%v action=%q text=%s", isErr, seenAction, txt)
	}
}

func TestSecurity_PollRejectsFractionalSelectableCount(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	mockPrompt(t, func(action, name, target, preview string) string {
		t.Fatal("popup should not trigger on invalid selectable_count")
		return "once"
	})

	txt, isErr := h.callTool(t, "send_whatsapp_poll", map[string]any{
		"recipient":        "15559990003",
		"question":         "Pick?",
		"options":          []any{"A", "B"},
		"selectable_count": float64(1.5),
	})
	if !isErr || !strings.Contains(txt, "integer") {
		t.Fatalf("expected integer validation error, got isErr=%v text=%s", isErr, txt)
	}
}

func TestHTTP_ExtractClientIPAndLimiterPrunesWithoutWipe(t *testing.T) {
	req, _ := http.NewRequest("GET", "/mcp", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7, 127.0.0.1")

	ip, isLoop := extractClientIP(req, false)
	if !isLoop || ip != "127.0.0.1" {
		t.Fatalf("without trustProxy, must ignore X-Forwarded-For; got ip=%q isLoop=%v", ip, isLoop)
	}
	// Rightmost non-loopback proxy-added IP prevents client-side XFF spoofing
	ip2, isLoop2 := extractClientIP(req, true)
	if isLoop2 || ip2 != "198.51.100.7" {
		t.Fatalf("with trustProxy on loopback, expected rightmost non-loopback XFF IP; got ip=%q isLoop=%v", ip2, isLoop2)
	}

	limiter := &authFailureLimiter{failures: make(map[string][]time.Time)}
	old := time.Now().Add(-5 * time.Minute)
	for i := 0; i < 20; i++ {
		limiter.recordFailure("198.51.100.7")
	}
	for i := 0; i < 1005; i++ {
		limiter.failures[fmt.Sprintf("exp_%d", i)] = []time.Time{old}
	}
	limiter.recordFailure("203.0.113.55")
	if !limiter.isBlocked("198.51.100.7") {
		t.Fatal("active attacker IP must remain blocked after expired-bucket pruning")
	}
	if len(limiter.failures) > 5 {
		t.Fatalf("expected expired buckets pruned, remaining=%d", len(limiter.failures))
	}

	// Hard cap on active buckets prevents spoofed-IP memory exhaustion
	for i := 0; i < 2100; i++ {
		limiter.recordFailure(fmt.Sprintf("10.0.%d.%d", i/250, i%250))
	}
	if len(limiter.failures) > 2048 {
		t.Fatalf("expected active failure buckets capped at 2048, got %d", len(limiter.failures))
	}
}

func TestHTTP_RunHTTPWithContext_BearerAuthAndHostNormalization(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunHTTPWithContext(ctx, h.mcpSrv, addr, "wmcp_test_secret_token")
	}()

	// Wait briefly until /health accepts connections
	baseURL := "http://" + addr
	var healthResp *http.Response
	for i := 0; i < 40; i++ {
		resp, err := http.Get(baseURL + "/health")
		if err == nil {
			healthResp = resp
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if healthResp == nil || healthResp.StatusCode != http.StatusOK {
		t.Fatalf("expected /health 200 OK, got %+v", healthResp)
	}
	_ = healthResp.Body.Close()

	// Missing token -> 401
	reqUnauth, _ := http.NewRequest("POST", baseURL+"/mcp", strings.NewReader(`{}`))
	reqUnauth.Host = "tunnel.example.com"
	respUnauth, err := http.DefaultClient.Do(reqUnauth)
	if err != nil || respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Bearer token, got resp=%+v err=%v", respUnauth, err)
	}
	_ = respUnauth.Body.Close()

	// Valid Bearer token with tunneled Host header -> accepted (not 401/403)
	reqAuth, _ := http.NewRequest("POST", baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	reqAuth.Host = "tunnel.example.com"
	reqAuth.Header.Set("Authorization", "Bearer wmcp_test_secret_token")
	reqAuth.Header.Set("Content-Type", "application/json")
	respAuth, err := http.DefaultClient.Do(reqAuth)
	if err != nil {
		t.Fatalf("authenticated /mcp request failed: %v", err)
	}
	_ = respAuth.Body.Close()
	if respAuth.StatusCode == http.StatusUnauthorized || respAuth.StatusCode == http.StatusForbidden {
		t.Fatalf("expected valid Bearer + tunneled Host to pass auth & host check, got status=%d", respAuth.StatusCode)
	}

	cancel()
	select {
	case sErr := <-done:
		if sErr != nil {
			t.Fatalf("expected graceful HTTP shutdown, got %v", sErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HTTP server graceful shutdown")
	}
}

func TestSecurity_ListenerNumericBoundsAndVoicePrePopupValidation(t *testing.T) {
	h := newSecurityHarness(t, &config.WhitelistConfig{AllowAllGroupsRead: true})
	mockPrompt(t, func(action, name, target, preview string) string {
		t.Fatal("popup should not fire for invalid voice/listener/schedule params")
		return "deny"
	})

	if _, isErr := h.callTool(t, "send_whatsapp_voice_message", map[string]any{
		"recipient": "15559990001", "text": "hello", "lang": "--bad-flag",
	}); !isErr {
		t.Fatal("expected invalid --lang rejected before popup")
	}
	if _, isErr := h.callTool(t, "start_chat_listener", map[string]any{
		"chat_jid": "15559990001", "max_replies": float64(5000),
	}); !isErr {
		t.Fatal("expected max_replies > 1000 rejected before popup")
	}
	if _, isErr := h.callTool(t, "schedule_whatsapp_message", map[string]any{
		"recipient": "15559990001", "message": "hi", "delay_seconds": float64(1e20),
	}); !isErr {
		t.Fatal("expected overflowing delay_seconds rejected before popup")
	}
}
