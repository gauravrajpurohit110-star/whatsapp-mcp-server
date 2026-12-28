package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withMockPrompt(t *testing.T, decision string) {
	t.Helper()
	orig := PromptFunc
	PromptFunc = func(action, name, target, preview string) string {
		return decision
	}
	t.Cleanup(func() { PromptFunc = orig })
}

func TestGroupReadRespectsAllowAllGroupsRead(t *testing.T) {
	withMockPrompt(t, "deny")

	cfg := &WhitelistConfig{AllowAllGroupsRead: true, Contacts: map[string]ContactPermission{}}
	if ok, _ := cfg.CheckPermission("read_chat", "120363000000000001@g.us", "", ""); !ok {
		t.Fatalf("expected group read to be allowed when AllowAllGroupsRead=true")
	}

	cfg.AllowAllGroupsRead = false
	if ok, _ := cfg.CheckPermission("read_chat", "120363000000000001@g.us", "", ""); ok {
		t.Fatalf("expected group read to be denied when AllowAllGroupsRead=false and prompt denies")
	}
}

func TestContactNamedGroupIsNotTreatedAsGroup(t *testing.T) {
	withMockPrompt(t, "deny")

	cfg := &WhitelistConfig{
		AllowAllGroupsRead: true,
		Contacts: map[string]ContactPermission{
			"15551234567": {Name: "Study Group Friend", AlwaysAllowRead: false, AlwaysAllowSend: false},
		},
	}

	if cfg.IsReadAllowed("Study Group Friend") {
		t.Fatalf("contact whose name contains 'group' must not bypass private chat guardrail")
	}
	if ok, _ := cfg.CheckPermission("read_chat", "Study Group Friend", "", ""); ok {
		t.Fatalf("expected private contact named 'Study Group Friend' to require approval")
	}
}

func TestPreapprovedPermissionsBypassPrompt(t *testing.T) {
	called := false
	orig := PromptFunc
	PromptFunc = func(action, name, target, preview string) string {
		called = true
		return "deny"
	}
	defer func() { PromptFunc = orig }()

	cfg := &WhitelistConfig{
		AllowAllGroupsRead: false,
		Contacts: map[string]ContactPermission{
			"15551234567": {Name: "Alice", AlwaysAllowRead: true, AlwaysAllowSend: true},
		},
	}

	if ok, _ := cfg.CheckPermission("read_chat", "15551234567", "", ""); !ok {
		t.Fatalf("expected preapproved read to succeed")
	}
	if ok, _ := cfg.CheckPermission("send_message", "Alice", "hi", ""); !ok {
		t.Fatalf("expected preapproved send to succeed")
	}
	if called {
		t.Fatalf("prompt should not have been called for preapproved contact")
	}
}

func TestAllowOnceDoesNotPersist(t *testing.T) {
	withMockPrompt(t, "once")

	tmpDir := t.TempDir()
	wlPath := filepath.Join(tmpDir, "whitelist.json")
	cfg := &WhitelistConfig{Contacts: map[string]ContactPermission{}}

	ok, reason := cfg.CheckPermission("send_message", "15559998888", "hello", wlPath)
	if !ok {
		t.Fatalf("expected Allow Once to succeed, got false: %s", reason)
	}
	if _, err := os.Stat(wlPath); !os.IsNotExist(err) {
		t.Fatalf("Allow Once must not create/modify whitelist.json")
	}
	if cfg.Contacts["15559998888"].AlwaysAllowSend {
		t.Fatalf("Allow Once must not set AlwaysAllowSend in memory")
	}
}

func TestAlwaysAllowPersistsToDisk(t *testing.T) {
	withMockPrompt(t, "always")

	tmpDir := t.TempDir()
	wlPath := filepath.Join(tmpDir, "whitelist.json")
	cfg := &WhitelistConfig{AllowAllGroupsRead: true, Contacts: map[string]ContactPermission{}}

	ok, reason := cfg.CheckPermission("send_message", "15559998888", "hello", wlPath)
	if !ok {
		t.Fatalf("expected Always Allow to succeed, got false: %s", reason)
	}

	reloaded, err := LoadWhitelist(wlPath)
	if err != nil {
		t.Fatalf("failed reloading saved whitelist: %v", err)
	}
	entry, exists := reloaded.Contacts["15559998888"]
	if !exists || !entry.AlwaysAllowSend {
		t.Fatalf("expected saved whitelist to contain AlwaysAllowSend=true, got %+v (exists=%v)", entry, exists)
	}
	if entry.AlwaysAllowRead {
		t.Fatalf("granting send must not implicitly grant read")
	}
}

func TestAlwaysAllowFailsClosedWhenSaveFails(t *testing.T) {
	withMockPrompt(t, "always")

	// Passing an existing directory as the file path guarantees os.Rename fails
	badPath := t.TempDir()
	cfg := &WhitelistConfig{Contacts: map[string]ContactPermission{}}

	ok, reason := cfg.CheckPermission("send_message", "15557776666", "hello", badPath)
	if ok {
		t.Fatalf("expected Always Allow to return false when Save fails, got true: %s", reason)
	}
	if !strings.Contains(strings.ToLower(reason), "failed to save") {
		t.Fatalf("expected error reason to mention save failure, got: %s", reason)
	}
	if _, exists := cfg.Contacts["15557776666"]; exists {
		t.Fatalf("expected in-memory contact entry to be rolled back when Save fails")
	}
}

func TestUnsupportedOSMessage(t *testing.T) {
	withMockPrompt(t, "unsupported_os")

	cfg := &WhitelistConfig{Contacts: map[string]ContactPermission{}}
	ok, reason := cfg.CheckPermission("read_chat", "15551234567", "", "")
	if ok {
		t.Fatalf("expected unsupported_os to deny by default")
	}
	if !strings.Contains(strings.ToLower(reason), "whitelist.json") {
		t.Fatalf("expected reason to explain preconfiguring whitelist.json, got: %s", reason)
	}
}
