package whatsapp

import (
	"database/sql"
	"fmt"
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
		SendFn: func(recipient, message string) (*SendResult, error) {
			n := sent.Add(1)
			sentCh <- fmt.Sprintf("%s|%s", recipient, message)
			return &SendResult{ID: fmt.Sprintf("BOT_%d", n), Recipient: recipient, Timestamp: time.Now(), Status: "delivered"}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartListener: %v", err)
	}
	if snap.Status != "active" {
		t.Fatalf("expected active status, got %s", snap.Status)
	}

	// Non-matching message should be captured without replying
	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M1", "Alice", "casual hello", false, time.Now())
	// Matching message #1 should reply
	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M2", "Alice", "This is URGENT!", false, time.Now())
	select {
	case got := <-sentCh:
		if got != "15551234567@s.whatsapp.net|I am in a meeting, will reply soon." {
			t.Fatalf("unexpected auto-reply payload: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto-reply #1")
	}

	// Matching message #2 inside cooldown window should NOT trigger a reply
	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M3", "Alice", "still urgent", false, time.Now())
	time.Sleep(50 * time.Millisecond)
	if sent.Load() != 1 {
		t.Fatalf("expected cooldown to block reply #2, sent=%d", sent.Load())
	}

	// Simulate cooldown elapsed and verify max_replies=2 stops listener after reply #2
	m.ls.mu.Lock()
	past := time.Now().Add(-65 * time.Second)
	m.ls.listeners[0].snap.LastReplyAt = &past
	m.ls.listeners[0].inFlightAt = past
	m.ls.mu.Unlock()

	m.ProcessListenerMessage("15551234567@s.whatsapp.net", "M4", "Alice", "urgent follow-up", false, time.Now())
	select {
	case <-sentCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto-reply #2")
	}

	list := m.ListListeners()
	if len(list) != 1 || list[0].Status != "stopped_max_replies" || list[0].RepliesSent != 2 {
		t.Fatalf("expected stopped_max_replies with 2 replies, got %+v", list)
	}
	if len(list[0].RecentEvents) != 4 {
		t.Fatalf("expected 4 captured events, got %d", len(list[0].RecentEvents))
	}
}

func TestListener_StopOnUserReplyAndBotEchoGuard(t *testing.T) {
	m := newTestClientManager(t)
	sentCh := make(chan string, 5)

	_, err := m.StartListener(ListenerConfig{
		ChatJID:         "15559876543@s.whatsapp.net",
		ReplyText:       "BRB",
		DurationSeconds: 300,
		StopOnUserReply: true,
		CooldownSeconds: 5,
		SendFn: func(recipient, message string) (*SendResult, error) {
			sentCh <- "ok"
			return &SendResult{ID: "BOT_ECHO_1", Recipient: recipient, Timestamp: time.Now(), Status: "delivered"}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartListener: %v", err)
	}

	// Trigger auto-reply
	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "IN_1", "Bob", "hey", false, time.Now())
	select {
	case <-sentCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto-reply")
	}

	// Fast echo within inFlightAt window must NOT stop listener
	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "UNKNOWN_FAST_ECHO", "Self", "BRB", true, time.Now())
	if st := m.ListListeners()[0].Status; st != "active" {
		t.Fatalf("fast self-echo should not stop listener, got %s", st)
	}

	// Advance inFlightAt past 4s, then send recorded botSentID -> still must NOT stop listener
	m.ls.mu.Lock()
	m.ls.listeners[0].inFlightAt = time.Now().Add(-10 * time.Second)
	m.ls.mu.Unlock()
	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "BOT_ECHO_1", "Self", "BRB", true, time.Now())
	if st := m.ListListeners()[0].Status; st != "active" {
		t.Fatalf("recorded bot echo should not stop listener, got %s", st)
	}

	// Genuine human reply (different ID, after inFlightAt) MUST stop listener
	m.ProcessListenerMessage("15559876543@s.whatsapp.net", "HUMAN_REPLY_1", "Self", "I am back!", true, time.Now())
	if st := m.ListListeners()[0].Status; st != "stopped_user_reply" {
		t.Fatalf("expected stopped_user_reply after manual reply, got %s", st)
	}
}

func TestListener_TimeoutReplaceAndManualStop(t *testing.T) {
	m := newTestClientManager(t)
	first, err := m.StartListener(ListenerConfig{
		ChatJID:         "15550001111@s.whatsapp.net",
		DurationSeconds: 60,
	})
	if err != nil {
		t.Fatalf("StartListener #1: %v", err)
	}
	second, err := m.StartListener(ListenerConfig{
		ChatJID:         "15550001111@s.whatsapp.net",
		DurationSeconds: 60,
	})
	if err != nil {
		t.Fatalf("StartListener #2: %v", err)
	}

	// First should be marked stopped_replaced, second active
	items := m.ListListeners()
	if len(items) != 2 {
		t.Fatalf("expected 2 listeners, got %d", len(items))
	}
	if items[0].ID != second.ID || items[0].Status != "active" {
		t.Fatalf("expected second listener active, got %+v", items[0])
	}
	if items[1].ID != first.ID || items[1].Status != "stopped_replaced" {
		t.Fatalf("expected first listener stopped_replaced, got %+v", items[1])
	}

	// Manual stop by ID
	stopped, err := m.StopListener(second.ID)
	if err != nil || !stopped {
		t.Fatalf("expected StopListener(%s) to succeed, stopped=%v err=%v", second.ID, stopped, err)
	}
	if st := m.ListListeners()[0].Status; st != "stopped_manual" {
		t.Fatalf("expected stopped_manual, got %s", st)
	}

	// Timeout expiration
	third, err := m.StartListener(ListenerConfig{
		ChatJID:         "15550002222@s.whatsapp.net",
		DurationSeconds: 10,
	})
	if err != nil {
		t.Fatalf("StartListener #3: %v", err)
	}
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

func TestScheduledMessages_StoreCRUD(t *testing.T) {
	m := newTestClientManager(t)
	now := time.Now()

	err := m.MsgStore.AddScheduledMessage(&mcpStore.ScheduledMessage{
		ID:           "sch_due1",
		RecipientJID: "15551110001@s.whatsapp.net",
		DisplayName:  "Alice",
		Message:      "Happy birthday!",
		SendAt:       now.Add(-5 * time.Second),
		Status:       "pending",
		CreatedAt:    now.Add(-60 * time.Second),
	})
	if err != nil {
		t.Fatalf("AddScheduledMessage #1: %v", err)
	}
	err = m.MsgStore.AddScheduledMessage(&mcpStore.ScheduledMessage{
		ID:           "sch_future1",
		RecipientJID: "15551110002@s.whatsapp.net",
		Message:      "Later reminder",
		SendAt:       now.Add(1 * time.Hour),
		Status:       "pending",
		CreatedAt:    now,
	})
	if err != nil {
		t.Fatalf("AddScheduledMessage #2: %v", err)
	}

	due, err := m.MsgStore.GetDueScheduledMessages(now.Unix())
	if err != nil || len(due) != 1 || due[0].ID != "sch_due1" {
		t.Fatalf("expected only sch_due1 due, got %+v err=%v", due, err)
	}

	if err := m.MsgStore.UpdateScheduledMessageStatus("sch_due1", "sent", ""); err != nil {
		t.Fatalf("UpdateScheduledMessageStatus: %v", err)
	}
	cancelled, err := m.MsgStore.CancelScheduledMessage("sch_future1")
	if err != nil || !cancelled {
		t.Fatalf("expected cancel to succeed, cancelled=%v err=%v", cancelled, err)
	}
	cancelledAgain, err := m.MsgStore.CancelScheduledMessage("sch_future1")
	if err != nil || cancelledAgain {
		t.Fatalf("expected second cancel to return false, cancelled=%v err=%v", cancelledAgain, err)
	}

	pending, err := m.MsgStore.ListScheduledMessages("pending", 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending messages, got %+v err=%v", pending, err)
	}
	all, err := m.MsgStore.ListScheduledMessages("all", 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("expected 2 total scheduled messages, got %+v err=%v", all, err)
	}
}
