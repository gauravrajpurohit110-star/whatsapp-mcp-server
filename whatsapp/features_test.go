package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	mcpStore "whatsapp-mcp/store"
)

func newTestClientManager(t *testing.T) *ClientManager {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	for _, q := range []string{
		`CREATE TABLE whatsmeow_contacts (our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT, redacted_phone TEXT);`,
		`CREATE TABLE whatsmeow_lid_map (lid TEXT, pn TEXT);`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("init schema: %v", err)
		}
	}

	ms, err := mcpStore.NewMessageStore(db)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	return &ClientManager{
		DB:       db,
		MsgStore: ms,
		DBPath:   filepath.Join(t.TempDir(), "test.sqlite3"),
	}
}

func TestListener_AutoReplyTriggerCooldownAndMaxReplies(t *testing.T) {
	m := newTestClientManager(t)
	var sent atomic.Int32
	sentCh := make(chan string, 10)

	snap, err := m.StartListener(ListenerConfig{
		ChatJID:         "15551234567@s.whatsapp.net",
		DisplayName:     "Alice",
		ReplyText:       "I am in a meeting, will reply soon.",
		TriggerContains: "urgent",
		DurationSeconds: 300,
		MaxReplies:      2,
		StopOnUserReply: true,
		CooldownSeconds: 60,
		ReadApproved:    true,
		SendFn: func(recipient, message string) (*SendResult, error) {
			n := sent.Add(1)
			sentCh <- fmt.Sprintf("%s|%s", recipient, message)
			return &SendResult{ID: fmt.Sprintf("BOT_%d", n), Recipient: recipient, Timestamp: time.Now(), Status: "sent"}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartListener: %v", err)
	}
	if snap.Status != "active" {
		t.Fatalf("expected active status, got %s", snap.Status)
	}

	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M1", "Alice", "casual hello", false, time.Now())
	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M2", "Alice", "This is URGENT!", false, time.Now())
	select {
	case got := <-sentCh:
		if got != "15551234567@s.whatsapp.net|I am in a meeting, will reply soon." {
			t.Fatalf("unexpected auto-reply payload: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto-reply #1")
	}
	m.bgWG.Wait()

	// Matching message #2 inside cooldown window must NOT dispatch
	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M3", "Alice", "still urgent", false, time.Now())
	m.bgWG.Wait()
	if sent.Load() != 1 {
		t.Fatalf("expected cooldown to block reply #2, sent=%d", sent.Load())
	}

	// Simulate cooldown elapsed and verify max_replies=2 stops listener after reply #2
	m.ls.mu.Lock()
	past := time.Now().Add(-65 * time.Second)
	m.ls.listeners[0].snap.LastReplyAt = &past
	m.ls.mu.Unlock()

	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M4", "Alice", "urgent follow-up", false, time.Now())
	select {
	case <-sentCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto-reply #2")
	}
	m.bgWG.Wait()

	list := m.ListListeners()
	if len(list) != 1 || list[0].Status != "stopped_max_replies" || list[0].RepliesSent != 2 {
		t.Fatalf("expected stopped_max_replies with 2 replies, got %+v", list)
	}
	if len(list[0].RecentEvents) != 4 || !list[0].RecentEvents[1].AutoReply || !list[0].RecentEvents[3].AutoReply {
		t.Fatalf("unexpected captured events: %+v", list[0].RecentEvents)
	}
}

func TestListener_DeterministicInFlightAndBotEchoGuard(t *testing.T) {
	m := newTestClientManager(t)
	startedCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{})

	_, err := m.StartListener(ListenerConfig{
		ChatJID:         "15559876543@s.whatsapp.net",
		ReplyText:       "BRB",
		DurationSeconds: 300,
		StopOnUserReply: true,
		CooldownSeconds: 5,
		ReadApproved:    true,
		SendFn: func(recipient, message string) (*SendResult, error) {
			startedCh <- struct{}{}
			<-releaseCh
			return &SendResult{ID: "BOT_ECHO_1", Recipient: recipient, Timestamp: time.Now(), Status: "sent"}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartListener: %v", err)
	}

	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "IN_1", "Bob", "hey", false, time.Now())
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto-reply goroutine start")
	}

	// Self-echo arriving while SendFn is still in flight must NOT stop listener
	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "UNKNOWN_FAST_ECHO", "Self", "BRB", true, time.Now())
	if st := m.ListListeners()[0].Status; st != "active" {
		close(releaseCh)
		t.Fatalf("in-flight self-echo should not stop listener, got %s", st)
	}

	close(releaseCh)
	m.bgWG.Wait()

	// Recorded botSentID arriving after send finishes must NOT stop listener
	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "BOT_ECHO_1", "Self", "BRB", true, time.Now())
	if st := m.ListListeners()[0].Status; st != "active" {
		t.Fatalf("recorded bot echo should not stop listener, got %s", st)
	}

	// Genuine human reply MUST stop listener
	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "HUMAN_REPLY_1", "Self", "I am back!", true, time.Now())
	if st := m.ListListeners()[0].Status; st != "stopped_user_reply" {
		t.Fatalf("expected stopped_user_reply after manual reply, got %s", st)
	}
}

func TestListener_SendFailureReleasesQuotaAndAliasReplacementAndCap(t *testing.T) {
	m := newTestClientManager(t)
	_, _ = m.DB.Exec(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('777001', '15550009999')`)

	var calls atomic.Int32
	_, err := m.StartListener(ListenerConfig{
		ChatJID:         "15550009999@s.whatsapp.net",
		ReplyText:       "Busy",
		MaxReplies:      1,
		CooldownSeconds: 0,
		ReadApproved:    true,
		SendFn: func(recipient, message string) (*SendResult, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("temporary send error")
			}
			return &SendResult{ID: "OK_1", Recipient: recipient, Timestamp: time.Now(), Status: "sent"}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartListener: %v", err)
	}

	// First send fails -> quota released, still active, AutoReply=false
	m.ProcessListenerMessage("777001@lid", "M1", "Friend", "hi", false, time.Now())
	m.bgWG.Wait()
	st := m.ListListeners()[0]
	if st.Status != "active" || st.RepliesSent != 0 || st.RecentEvents[0].AutoReply {
		t.Fatalf("failed send should release quota and keep AutoReply=false, got %+v", st)
	}

	// Second send succeeds -> consumes quota and stops
	m.ProcessListenerMessage("777001@lid", "M2", "Friend", "hi again", false, time.Now())
	m.bgWG.Wait()
	st2 := m.ListListeners()[0]
	if st2.Status != "stopped_max_replies" || st2.RepliesSent != 1 || !st2.RecentEvents[1].AutoReply {
		t.Fatalf("expected second send to succeed and stop listener, got %+v", st2)
	}

	// Alias replacement across @s.whatsapp.net and @lid
	first, _ := m.StartListener(ListenerConfig{ChatJID: "15550009999@s.whatsapp.net", DurationSeconds: 60})
	second, _ := m.StartListener(ListenerConfig{ChatJID: "777001@lid", DurationSeconds: 60})
	for _, item := range m.ListListeners() {
		if item.ID == first.ID && item.Status != "stopped_replaced" {
			t.Fatalf("expected first listener replaced via @lid alias, got %s", item.Status)
		}
		if item.ID == second.ID && item.Status != "active" {
			t.Fatalf("expected second listener active, got %s", item.Status)
		}
	}

	// Active listener cap (20)
	for i := 0; i < maxActiveListeners-1; i++ {
		if _, err := m.StartListener(ListenerConfig{ChatJID: fmt.Sprintf("1555001%04d@s.whatsapp.net", i), DurationSeconds: 60}); err != nil {
			t.Fatalf("unexpected cap error at %d: %v", i, err)
		}
	}
	if _, err := m.StartListener(ListenerConfig{ChatJID: "15559998888@s.whatsapp.net", DurationSeconds: 60}); err == nil {
		t.Fatal("expected active listener limit error above 20")
	}
}

func TestListener_TimeoutReplaceAndManualStop(t *testing.T) {
	m := newTestClientManager(t)
	first, err := m.StartListener(ListenerConfig{ChatJID: "15550001111@s.whatsapp.net", DurationSeconds: 60})
	if err != nil {
		t.Fatalf("StartListener #1: %v", err)
	}
	second, err := m.StartListener(ListenerConfig{ChatJID: "15550001111@s.whatsapp.net", DurationSeconds: 60})
	if err != nil {
		t.Fatalf("StartListener #2: %v", err)
	}
	items := m.ListListeners()
	if items[0].ID != second.ID || items[1].ID != first.ID || items[1].Status != "stopped_replaced" {
		t.Fatalf("unexpected replacement state: %+v", items)
	}
	stopped, err := m.StopListener(second.ID)
	if err != nil || !stopped || m.ListListeners()[0].Status != "stopped_manual" {
		t.Fatalf("manual stop failed: stopped=%v err=%v", stopped, err)
	}

	third, _ := m.StartListener(ListenerConfig{ChatJID: "15550002222@s.whatsapp.net", DurationSeconds: 10})
	m.ls.mu.Lock()
	for _, l := range m.ls.listeners {
		if l.snap.ID == third.ID {
			l.snap.ExpiresAt = time.Now().Add(-1 * time.Second)
		}
	}
	m.ls.mu.Unlock()
	for _, snap := range m.ListListeners() {
		if snap.ID == third.ID && snap.Status != "stopped_timeout" {
			t.Fatalf("expected stopped_timeout, got %s", snap.Status)
		}
	}
}

func TestSchedulerTick_SentRetryAndExpire(t *testing.T) {
	m := newTestClientManager(t)
	now := time.Now()
	_ = m.MsgStore.AddScheduledMessage(&mcpStore.ScheduledMessage{
		ID: "sch_ok", RecipientJID: "15551110001@s.whatsapp.net", Message: "ok",
		SendAt: now.Add(-2 * time.Second), Status: "pending", CreatedAt: now.Add(-1 * time.Minute),
	})
	_ = m.MsgStore.AddScheduledMessage(&mcpStore.ScheduledMessage{
		ID: "sch_retry", RecipientJID: "15551110002@s.whatsapp.net", Message: "retry me",
		SendAt: now.Add(-2 * time.Second), Status: "pending", CreatedAt: now.Add(-1 * time.Minute),
	})
	_ = m.MsgStore.AddScheduledMessage(&mcpStore.ScheduledMessage{
		ID: "sch_old", RecipientJID: "15551110003@s.whatsapp.net", Message: "stale",
		SendAt: now.Add(-48 * time.Hour), Status: "pending", CreatedAt: now.Add(-49 * time.Hour),
	})

	var retryCalls int
	m.SchedulerSendFn = func(ctx context.Context, recipient, message string) (*SendResult, error) {
		if message == "retry me" {
			retryCalls++
			if retryCalls == 1 {
				return nil, errors.New("temporary offline")
			}
		}
		return &SendResult{ID: "S1", Recipient: recipient, Timestamp: now, Status: "sent"}, nil
	}

	m.RunSchedulerTick(context.Background(), now)

	// sch_old expired, sch_ok sent, sch_retry backed off
	expired, _ := m.MsgStore.ListScheduledMessages("expired", 10)
	if len(expired) != 1 || expired[0].ID != "sch_old" {
		t.Fatalf("expected sch_old expired, got %+v", expired)
	}
	sent, _ := m.MsgStore.ListScheduledMessages("sent", 10)
	if len(sent) != 1 || sent[0].ID != "sch_ok" {
		t.Fatalf("expected sch_ok sent, got %+v", sent)
	}
	pending, _ := m.MsgStore.ListScheduledMessages("pending", 10)
	if len(pending) != 1 || pending[0].ID != "sch_retry" || pending[0].Attempts != 1 {
		t.Fatalf("expected sch_retry pending with attempts=1, got %+v", pending)
	}

	// After 20s backoff, retry succeeds
	m.RunSchedulerTick(context.Background(), now.Add(20*time.Second))
	sent2, _ := m.MsgStore.ListScheduledMessages("sent", 10)
	if len(sent2) != 2 {
		t.Fatalf("expected both messages sent after retry, got %+v", sent2)
	}
}

func TestCanonicalizeDocumentPath_BlocksSensitiveAndSymlinks(t *testing.T) {
	m := newTestClientManager(t)
	dir := t.TempDir()
	customDB := filepath.Join(dir, "my_secret_store.dat")
	safeDoc := filepath.Join(dir, "report.pdf")
	_ = os.WriteFile(customDB, []byte("secret"), 0600)
	_ = os.WriteFile(safeDoc, []byte("pdf"), 0600)
	m.SetSensitivePaths(customDB)

	if _, err := m.CanonicalizeDocumentPath(safeDoc); err != nil {
		t.Fatalf("expected safe document allowed, got %v", err)
	}
	if _, err := m.CanonicalizeDocumentPath(customDB); err == nil {
		t.Fatal("expected active custom sensitive path blocked")
	}
	if _, err := m.CanonicalizeDocumentPath(dir); err == nil {
		t.Fatal("expected directory blocked")
	}

	// Symlink bypass test (always runs on Linux CI; may skip on unprivileged Windows)
	linkPath := filepath.Join(dir, "innocent.pdf")
	if err := os.Symlink(customDB, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable without elevation: %v", err)
		}
		t.Fatalf("os.Symlink: %v", err)
	}
	if _, err := m.CanonicalizeDocumentPath(linkPath); err == nil || !strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("CRITICAL: symlink to sensitive file bypassed CanonicalizeDocumentPath! err=%v", err)
	}
}

func TestValidateDownloadDir_DetectsEscapeAndSymlink(t *testing.T) {
	m := newTestClientManager(t)
	defDir, isCustom, err := m.ValidateDownloadDir("", false)
	if err != nil || isCustom || !strings.HasSuffix(defDir, "downloads") {
		t.Fatalf("unexpected default download dir: dir=%q custom=%v err=%v", defDir, isCustom, err)
	}
	sub := filepath.Join(defDir, "sub")
	if _, isCustom, err := m.ValidateDownloadDir(sub, false); err != nil || isCustom {
		t.Fatalf("expected subdirectory inside downloads allowed, custom=%v err=%v", isCustom, err)
	}
	outside := filepath.Join(filepath.Dir(defDir), "evil")
	if _, isCustom, err := m.ValidateDownloadDir(outside, false); err == nil || !isCustom {
		t.Fatalf("expected outside dir flagged and denied when !allowCustom, custom=%v err=%v", isCustom, err)
	}
	if _, _, err := m.ValidateDownloadDir(`\\attacker\share\dir`, true); err == nil || !strings.Contains(err.Error(), "UNC") {
		t.Fatalf("expected UNC save_dir blocked before EvalSymlinks, got %v", err)
	}
	if _, _, err := m.ValidateDownloadDir(`C:\tmp\foo:stream`, true); err == nil || !strings.Contains(err.Error(), "alternate data stream") {
		t.Fatalf("expected ADS save_dir blocked, got %v", err)
	}

	// Real symlink escape test (runs strictly on Linux CI; may skip on unprivileged Windows)
	if err := os.MkdirAll(defDir, 0700); err != nil {
		t.Fatalf("mkdir defDir: %v", err)
	}
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	escapeLink := filepath.Join(defDir, "escape_link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable without elevation: %v", err)
		}
		t.Fatalf("os.Symlink: %v", err)
	}
	if _, isCustom, err := m.ValidateDownloadDir(filepath.Join(escapeLink, "leaf"), false); err == nil || !isCustom {
		t.Fatalf("CRITICAL: symlink escape inside downloads bypassed ValidateDownloadDir! custom=%v err=%v", isCustom, err)
	}
}

func TestValidateVoiceArgs_BlocksFlagsAndBadNumbers(t *testing.T) {
	if _, _, err := ValidateVoiceArgs("--output=/etc/passwd", "hello", 0); err == nil {
		t.Fatal("expected leading '-' voice rejected")
	}
	if _, _, err := ValidateVoiceArgs("Zoey", "hello", math.NaN()); err == nil {
		t.Fatal("expected NaN duration_delta rejected")
	}
	if _, _, err := ValidateVoiceArgs("Zoey", "hello", 9.9); err == nil {
		t.Fatal("expected out-of-range duration_delta rejected")
	}
	_, safeText, err := ValidateVoiceArgs("Zoey", "--output foo", 0)
	if err != nil || strings.HasPrefix(safeText, "-") {
		t.Fatalf("expected leading '-' text neutralized, safeText=%q err=%v", safeText, err)
	}
	if _, err := ValidateVoiceLang("--config=/etc/passwd"); err == nil {
		t.Fatal("expected invalid lang flag rejected")
	}
	if got, err := ValidateVoiceLang("en-US"); err != nil || got != "en-us" {
		t.Fatalf("expected en-US normalized to en-us, got %q err=%v", got, err)
	}
	if got := sanitizeFileName("evil\u202Efdp.exe\x00.txt"); strings.Contains(got, "\u202E") || strings.Contains(got, "\x00") {
		t.Fatalf("expected bidi/control stripped from filename, got %q", got)
	}
}

func TestScheduledMessages_StoreCRUD(t *testing.T) {
	m := newTestClientManager(t)
	now := time.Now()

	_ = m.MsgStore.AddScheduledMessage(&mcpStore.ScheduledMessage{
		ID: "sch_due1", RecipientJID: "15551110001@s.whatsapp.net", DisplayName: "Alice",
		Message: "Happy birthday!", SendAt: now.Add(-5 * time.Second), Status: "pending", CreatedAt: now.Add(-60 * time.Second),
	})
	_ = m.MsgStore.AddScheduledMessage(&mcpStore.ScheduledMessage{
		ID: "sch_future1", RecipientJID: "15551110002@s.whatsapp.net",
		Message: "Later reminder", SendAt: now.Add(1 * time.Hour), Status: "pending", CreatedAt: now,
	})

	due, err := m.MsgStore.GetDueScheduledMessages(now.Unix())
	if err != nil || len(due) != 1 || due[0].ID != "sch_due1" {
		t.Fatalf("expected only sch_due1 due, got %+v err=%v", due, err)
	}
	_ = m.MsgStore.MarkScheduledMessageSent("sch_due1")
	cancelled, err := m.MsgStore.CancelScheduledMessage("sch_future1")
	if err != nil || !cancelled {
		t.Fatalf("expected cancel success, cancelled=%v err=%v", cancelled, err)
	}
	cancelledAgain, err := m.MsgStore.CancelScheduledMessage("sch_future1")
	if err != nil || cancelledAgain {
		t.Fatalf("expected second cancel false, cancelled=%v err=%v", cancelledAgain, err)
	}
}
