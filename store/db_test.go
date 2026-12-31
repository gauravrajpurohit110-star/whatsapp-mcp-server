package store

import (
	"database/sql"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func newTestStore(t *testing.T) *MessageStore {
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

	ms, err := NewMessageStore(db)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	return ms
}

func TestResolveJIDAliases_StripsADDeviceDigit(t *testing.T) {
	ms := newTestStore(t)
	aliases := ms.ResolveJIDAliases("919876543210:1@s.whatsapp.net")
	for _, a := range aliases {
		if a == "9198765432101@s.whatsapp.net" {
			t.Fatalf("CRITICAL: AD device suffix corrupted into wrong phone number! aliases=%v", aliases)
		}
	}
	found := false
	for _, a := range aliases {
		if a == "919876543210@s.whatsapp.net" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected 919876543210@s.whatsapp.net in aliases, got %v", aliases)
	}
}

func TestGetChatMessages_ExcludesBroadcastAndNewsletterAndClampsLimit(t *testing.T) {
	ms := newTestStore(t)
	now := time.Now()
	_ = ms.SaveMessage(&MessageRecord{ID: "M1", ChatJID: "15551112222@s.whatsapp.net", SenderJID: "15551112222@s.whatsapp.net", SenderName: "A", Text: "real", Timestamp: now, IsGroup: false})
	_ = ms.SaveMessage(&MessageRecord{ID: "M2", ChatJID: "status@broadcast", SenderJID: "15551112222@s.whatsapp.net", SenderName: "A", Text: "status", Timestamp: now.Add(time.Second), IsGroup: false})
	_ = ms.SaveMessage(&MessageRecord{ID: "M3", ChatJID: "120363000000000001@newsletter", SenderJID: "15551112222@s.whatsapp.net", SenderName: "A", Text: "news", Timestamp: now.Add(2 * time.Second), IsGroup: false})

	msgs, err := ms.GetChatMessages("15551112222", 500, false)
	if err != nil {
		t.Fatalf("GetChatMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != "M1" {
		t.Fatalf("expected only M1 (broadcast/newsletter excluded), got %+v", msgs)
	}
}

func TestScheduledMessages_ClaimExpireRecoverAndRetry(t *testing.T) {
	ms := newTestStore(t)
	now := time.Now()

	_ = ms.AddScheduledMessage(&ScheduledMessage{
		ID: "sch_stale", RecipientJID: "15551110001@s.whatsapp.net", Message: "too late",
		SendAt: now.Add(-48 * time.Hour), Status: "pending", CreatedAt: now.Add(-49 * time.Hour),
	})
	_ = ms.AddScheduledMessage(&ScheduledMessage{
		ID: "sch_due", RecipientJID: "15551110002@s.whatsapp.net", Message: "on time",
		SendAt: now.Add(-5 * time.Second), Status: "pending", CreatedAt: now.Add(-1 * time.Minute),
	})
	_ = ms.AddScheduledMessage(&ScheduledMessage{
		ID: "sch_stuck", RecipientJID: "15551110003@s.whatsapp.net", Message: "was sending",
		SendAt: now.Add(-10 * time.Second), Status: "sending", CreatedAt: now.Add(-1 * time.Minute),
	})

	// Startup recovery marks interrupted 'sending' rows failed
	n, err := ms.RecoverInterruptedScheduledMessages()
	if err != nil || n != 1 {
		t.Fatalf("expected 1 recovered interrupted row, got n=%d err=%v", n, err)
	}

	// Claim atomically expires >24h stale row and claims only sch_due
	claimed, err := ms.ClaimDueScheduledMessages(now.Unix(), int64((24 * time.Hour).Seconds()))
	if err != nil || len(claimed) != 1 || claimed[0].ID != "sch_due" || claimed[0].Attempts != 1 {
		t.Fatalf("unexpected claimed rows: %+v err=%v", claimed, err)
	}
	// Second concurrent claim must NOT return sch_due again
	claimed2, err := ms.ClaimDueScheduledMessages(now.Unix(), int64((24 * time.Hour).Seconds()))
	if err != nil || len(claimed2) != 0 {
		t.Fatalf("expected 0 rows on duplicate claim, got %+v err=%v", claimed2, err)
	}

	// Retry backoff keeps status pending until maxAttempts reached
	retrying, err := ms.RescheduleOrFailScheduledMessage("sch_due", 1, 3, 15, now.Unix(), "temp offline")
	if err != nil || !retrying {
		t.Fatalf("expected retry=true, got %v err=%v", retrying, err)
	}
	tooEarly, _ := ms.ClaimDueScheduledMessages(now.Add(5*time.Second).Unix(), int64((24 * time.Hour).Seconds()))
	if len(tooEarly) != 0 {
		t.Fatalf("expected backoff to defer retry, got %+v", tooEarly)
	}
	readyAgain, _ := ms.ClaimDueScheduledMessages(now.Add(20*time.Second).Unix(), int64((24 * time.Hour).Seconds()))
	if len(readyAgain) != 1 || readyAgain[0].Attempts != 2 {
		t.Fatalf("expected retry claim with attempts=2, got %+v", readyAgain)
	}

	// Exhaust maxAttempts -> failed
	retrying2, err := ms.RescheduleOrFailScheduledMessage("sch_due", 3, 3, 60, now.Unix(), "perm err")
	if err != nil || retrying2 {
		t.Fatalf("expected retry=false when exhausted, got %v err=%v", retrying2, err)
	}

	expired, _ := ms.ListScheduledMessages("expired", 10)
	if len(expired) != 1 || expired[0].ID != "sch_stale" {
		t.Fatalf("expected sch_stale expired, got %+v", expired)
	}
	failed, _ := ms.ListScheduledMessages("failed", 10)
	if len(failed) != 2 {
		t.Fatalf("expected 2 failed rows (sch_stuck + sch_due), got %+v", failed)
	}
}
