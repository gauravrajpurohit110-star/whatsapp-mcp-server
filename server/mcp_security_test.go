package server

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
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
	mockPrompt(t, func(action, name, target, preview string) string {
		seenPreviews = append(seenPreviews, preview)
		return "deny"
	})

	if _, isErr := h.callTool(t, "send_whatsapp_document", map[string]any{
		"recipient": "15559990002",
		"file_path": "secret.pdf",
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
	if len(seenPreviews) != 2 || !strings.HasPrefix(seenPreviews[0], "[Document:") || !strings.HasPrefix(seenPreviews[1], "[Voice Message]") {
		t.Fatalf("unexpected previews: %+v", seenPreviews)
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
