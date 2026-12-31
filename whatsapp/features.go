package whatsapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

func newShortID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b))
}

// SendPoll creates and sends a native WhatsApp poll message.
// selectableCount: 1 for single-choice, 0 for unlimited multi-choice, or N for up to N choices.
func (m *ClientManager) SendPoll(recipient string, question string, options []string, selectableCount int) (*SendResult, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	targetJID, err := m.ParseJID(recipient)
	if err != nil {
		return nil, err
	}

	q := strings.TrimSpace(question)
	if q == "" {
		return nil, fmt.Errorf("poll question cannot be empty")
	}

	seen := make(map[string]bool)
	cleanOpts := make([]string, 0, len(options))
	for _, o := range options {
		opt := strings.TrimSpace(o)
		if opt == "" {
			continue
		}
		key := strings.ToLower(opt)
		if seen[key] {
			continue
		}
		seen[key] = true
		cleanOpts = append(cleanOpts, opt)
	}
	if len(cleanOpts) < 2 {
		return nil, fmt.Errorf("poll requires at least 2 distinct non-empty options")
	}
	if len(cleanOpts) > 12 {
		return nil, fmt.Errorf("whatsapp polls support at most 12 options (got %d)", len(cleanOpts))
	}
	if selectableCount < 0 || selectableCount > len(cleanOpts) {
		return nil, fmt.Errorf("selectable_count must be between 0 (multiple) and %d", len(cleanOpts))
	}

	pollMsg := m.WAClient.BuildPollCreation(q, cleanOpts, selectableCount)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := m.WAClient.SendMessage(ctx, targetJID, pollMsg)
	if err != nil {
		return nil, fmt.Errorf("failed sending poll: %w", err)
	}

	summary := fmt.Sprintf("[Poll: %s | %s]", q, strings.Join(cleanOpts, " / "))
	return m.recordAndBuildResult(targetJID, resp, summary), nil
}

// CapturedEvent stores a message observed by an active chat listener.
type CapturedEvent struct {
	ID         string    `json:"id"`
	SenderName string    `json:"sender_name"`
	Text       string    `json:"text"`
	Timestamp  time.Time `json:"timestamp"`
	AutoReply  bool      `json:"auto_replied"`
}

// ListenerConfig configures an active chat listener and optional auto-reply.
type ListenerConfig struct {
	ChatJID         string
	DisplayName     string
	ReplyText       string
	TriggerContains string
	DurationSeconds int
	MaxReplies      int
	StopOnUserReply bool
	CooldownSeconds int
	// Optional send hook for deterministic unit tests (defaults to m.SendMessage).
	SendFn func(recipient, message string) (*SendResult, error)
}

// ChatListenerSnapshot is a JSON-safe read-only view of a listener.
type ChatListenerSnapshot struct {
	ID              string          `json:"id"`
	ChatJID         string          `json:"chat_jid"`
	DisplayName     string          `json:"display_name,omitempty"`
	ReplyText       string          `json:"reply_text,omitempty"`
	TriggerContains string          `json:"trigger_contains,omitempty"`
	MaxReplies      int             `json:"max_replies"`
	RepliesSent     int             `json:"replies_sent"`
	StopOnUserReply bool            `json:"stop_on_user_reply"`
	CooldownSeconds int             `json:"cooldown_seconds"`
	Status          string          `json:"status"`
	StartedAt       time.Time       `json:"started_at"`
	ExpiresAt       time.Time       `json:"expires_at"`
	LastReplyAt     *time.Time      `json:"last_reply_at,omitempty"`
	RecentEvents    []CapturedEvent `json:"recent_events"`
}

type chatListener struct {
	snap       ChatListenerSnapshot
	aliases    map[string]bool
	sendFn     func(recipient, message string) (*SendResult, error)
	inFlightAt time.Time
}

type listenerState struct {
	mu         sync.Mutex
	listeners  []*chatListener
	botSentIDs map[string]time.Time
}

func (m *ClientManager) ensureListenerState() *listenerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ls == nil {
		m.ls = &listenerState{
			botSentIDs: make(map[string]time.Time),
		}
	}
	return m.ls
}

func (ls *listenerState) expireLocked(now time.Time) {
	for _, l := range ls.listeners {
		if l.snap.Status == "active" && now.After(l.snap.ExpiresAt) {
			l.snap.Status = "stopped_timeout"
		}
	}
	// Prune old bot-sent message IDs (> 5 min)
	cutoff := now.Add(-5 * time.Minute)
	for id, ts := range ls.botSentIDs {
		if ts.Before(cutoff) {
			delete(ls.botSentIDs, id)
		}
	}
	// Keep at most 30 total listeners (drop oldest inactive first)
	if len(ls.listeners) > 30 {
		var active, inactive []*chatListener
		for _, l := range ls.listeners {
			if l.snap.Status == "active" {
				active = append(active, l)
			} else {
				inactive = append(inactive, l)
			}
		}
		keepInactive := 30 - len(active)
		if keepInactive < 0 {
			keepInactive = 0
		}
		if len(inactive) > keepInactive {
			inactive = inactive[len(inactive)-keepInactive:]
		}
		ls.listeners = append(inactive, active...)
	}
}

func cloneSnapshot(s ChatListenerSnapshot) ChatListenerSnapshot {
	out := s
	if s.LastReplyAt != nil {
		t := *s.LastReplyAt
		out.LastReplyAt = &t
	}
	if len(s.RecentEvents) > 0 {
		out.RecentEvents = make([]CapturedEvent, len(s.RecentEvents))
		copy(out.RecentEvents, s.RecentEvents)
	} else {
		out.RecentEvents = []CapturedEvent{}
	}
	return out
}

// StartListener activates a time-bounded listener (and optional auto-reply) on a single chat.
func (m *ClientManager) StartListener(cfg ListenerConfig) (*ChatListenerSnapshot, error) {
	chatJID := strings.TrimSpace(cfg.ChatJID)
	if chatJID == "" {
		return nil, fmt.Errorf("chat_jid is required")
	}
	if cfg.DurationSeconds <= 0 {
		cfg.DurationSeconds = 300
	}
	if cfg.DurationSeconds > 86400 {
		return nil, fmt.Errorf("duration_seconds must be <= 86400 (24 hours)")
	}
	if cfg.CooldownSeconds < 0 {
		cfg.CooldownSeconds = 0
	}
	if cfg.MaxReplies < 0 {
		cfg.MaxReplies = 0
	}

	displayName := strings.TrimSpace(cfg.DisplayName)
	aliasSet := map[string]bool{chatJID: true}
	if m.MsgStore != nil {
		for _, a := range m.MsgStore.ResolveJIDAliases(chatJID) {
			aliasSet[a] = true
		}
		if displayName == "" {
			displayName = m.MsgStore.LookupDisplayName(chatJID)
		}
	}

	now := time.Now()
	l := &chatListener{
		snap: ChatListenerSnapshot{
			ID:              newShortID("lst"),
			ChatJID:         chatJID,
			DisplayName:     displayName,
			ReplyText:       strings.TrimSpace(cfg.ReplyText),
			TriggerContains: strings.TrimSpace(cfg.TriggerContains),
			MaxReplies:      cfg.MaxReplies,
			StopOnUserReply: cfg.StopOnUserReply,
			CooldownSeconds: cfg.CooldownSeconds,
			Status:          "active",
			StartedAt:       now,
			ExpiresAt:       now.Add(time.Duration(cfg.DurationSeconds) * time.Second),
			RecentEvents:    []CapturedEvent{},
		},
		aliases: aliasSet,
		sendFn:  cfg.SendFn,
	}

	ls := m.ensureListenerState()
	ls.mu.Lock()
	ls.expireLocked(now)
	// Replace any existing active listener on the same chat to avoid duplicate auto-replies
	for _, existing := range ls.listeners {
		if existing.snap.Status == "active" && existing.aliases[chatJID] {
			existing.snap.Status = "stopped_replaced"
		}
	}
	ls.listeners = append(ls.listeners, l)
	snap := cloneSnapshot(l.snap)
	ls.mu.Unlock()

	return &snap, nil
}

// StopListener manually stops an active listener by listener ID or chat JID/alias.
func (m *ClientManager) StopListener(idOrChat string) (bool, error) {
	target := strings.TrimSpace(idOrChat)
	if target == "" {
		return false, fmt.Errorf("id_or_chat is required")
	}

	ls := m.ensureListenerState()
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.expireLocked(time.Now())

	stopped := false
	for _, l := range ls.listeners {
		if l.snap.Status != "active" {
			continue
		}
		if l.snap.ID == target || strings.EqualFold(l.snap.ChatJID, target) || l.aliases[target] ||
			(l.snap.DisplayName != "" && strings.EqualFold(l.snap.DisplayName, target)) {
			l.snap.Status = "stopped_manual"
			stopped = true
		}
	}
	return stopped, nil
}

// ListListeners returns snapshots of all active and recent listeners.
func (m *ClientManager) ListListeners() []ChatListenerSnapshot {
	ls := m.ensureListenerState()
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.expireLocked(time.Now())

	out := make([]ChatListenerSnapshot, 0, len(ls.listeners))
	for i := len(ls.listeners) - 1; i >= 0; i-- {
		out = append(out, cloneSnapshot(ls.listeners[i].snap))
	}
	return out
}

// ProcessListenerMessage evaluates an incoming or outgoing message against active listeners.
func (m *ClientManager) ProcessListenerMessage(chatJID, msgID, senderName, text string, isFromMe bool, ts time.Time) {
	ls := m.ensureListenerState()
	now := time.Now()

	type replyTask struct {
		listener *chatListener
		target   string
		reply    string
		sendFn   func(recipient, message string) (*SendResult, error)
	}
	var tasks []replyTask

	ls.mu.Lock()
	ls.expireLocked(now)

	// Never treat the bot's own auto-reply echo as a human reply or new trigger
	if msgID != "" {
		if _, isBot := ls.botSentIDs[msgID]; isBot {
			ls.mu.Unlock()
			return
		}
	}

	for _, l := range ls.listeners {
		if l.snap.Status != "active" || !l.aliases[chatJID] {
			continue
		}
		if isFromMe {
			// Guard against fast self-echo before SendMessage returned msgID
			if !l.inFlightAt.IsZero() && now.Sub(l.inFlightAt) < 4*time.Second {
				continue
			}
			if l.snap.StopOnUserReply {
				l.snap.Status = "stopped_user_reply"
			}
			continue
		}

		autoReplied := false
		shouldReply := false
		if l.snap.ReplyText != "" {
			triggerOK := l.snap.TriggerContains == "" ||
				strings.Contains(strings.ToLower(text), strings.ToLower(l.snap.TriggerContains))
			cooldownOK := l.snap.LastReplyAt == nil ||
				l.snap.CooldownSeconds == 0 ||
				now.Sub(*l.snap.LastReplyAt) >= time.Duration(l.snap.CooldownSeconds)*time.Second
			quotaOK := l.snap.MaxReplies == 0 || l.snap.RepliesSent < l.snap.MaxReplies
			if triggerOK && cooldownOK && quotaOK {
				shouldReply = true
				autoReplied = true
				l.inFlightAt = now
				tCopy := now
				l.snap.LastReplyAt = &tCopy
				l.snap.RepliesSent++
				if l.snap.MaxReplies > 0 && l.snap.RepliesSent >= l.snap.MaxReplies {
					l.snap.Status = "stopped_max_replies"
				}
			}
		}

		ev := CapturedEvent{
			ID:         msgID,
			SenderName: senderName,
			Text:       text,
			Timestamp:  ts,
			AutoReply:  autoReplied,
		}
		l.snap.RecentEvents = append(l.snap.RecentEvents, ev)
		if len(l.snap.RecentEvents) > 25 {
			l.snap.RecentEvents = l.snap.RecentEvents[len(l.snap.RecentEvents)-25:]
		}

		if shouldReply {
			fn := l.sendFn
			if fn == nil {
				fn = m.SendMessage
			}
			tasks = append(tasks, replyTask{
				listener: l,
				target:   l.snap.ChatJID,
				reply:    l.snap.ReplyText,
				sendFn:   fn,
			})
		}
	}
	ls.mu.Unlock()

	// Dispatch auto-replies outside the lock so whatsmeow's event loop never blocks
	for _, task := range tasks {
		go func(t replyTask) {
			res, err := t.sendFn(t.target, t.reply)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[listener %s] auto-reply failed: %v\n", t.listener.snap.ID, err)
				return
			}
			if res != nil && res.ID != "" {
				ls.mu.Lock()
				ls.botSentIDs[res.ID] = time.Now()
				ls.mu.Unlock()
			}
		}(task)
	}
}

// StartScheduler polls SQLite every second for due scheduled messages and dispatches them.
func (m *ClientManager) StartScheduler(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if m.MsgStore == nil {
					continue
				}
				due, err := m.MsgStore.GetDueScheduledMessages(now.Unix())
				if err != nil || len(due) == 0 {
					continue
				}
				for _, item := range due {
					if _, err := m.SendMessage(item.RecipientJID, item.Message); err != nil {
						_ = m.MsgStore.UpdateScheduledMessageStatus(item.ID, "failed", err.Error())
						fmt.Fprintf(os.Stderr, "[scheduler %s] failed sending to %s: %v\n", item.ID, item.RecipientJID, err)
					} else {
						_ = m.MsgStore.UpdateScheduledMessageStatus(item.ID, "sent", "")
					}
				}
			}
		}
	}()
}
