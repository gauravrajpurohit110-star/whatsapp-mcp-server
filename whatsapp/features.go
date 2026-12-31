package whatsapp

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"whatsapp-mcp/internal/util"
)

const (
	maxActiveListeners   = 20
	maxTotalListeners    = 30
	maxRecentEvents      = 25
	schedulerMaxAttempts = 3
	schedulerMaxLateness = 24 * time.Hour
)

// ValidatePollOptions trims, deduplicates case-insensitively, and enforces WhatsApp's 2–12 option limit.
func ValidatePollOptions(options []string) ([]string, error) {
	seen := make(map[string]bool, len(options))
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
	return cleanOpts, nil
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
	cleanOpts, err := ValidatePollOptions(options)
	if err != nil {
		return nil, err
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
	ReadApproved    bool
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
	ReadApproved    bool            `json:"read_approved"`
	Status          string          `json:"status"`
	StartedAt       time.Time       `json:"started_at"`
	ExpiresAt       time.Time       `json:"expires_at"`
	LastReplyAt     *time.Time      `json:"last_reply_at,omitempty"`
	RecentEvents    []CapturedEvent `json:"recent_events"`
}

type chatListener struct {
	snap           ChatListenerSnapshot
	aliases        map[string]bool
	sendFn         func(recipient, message string) (*SendResult, error)
	inFlightCount  int
	pendingReplies int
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

func aliasesIntersect(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

func (ls *listenerState) expireLocked(now time.Time) {
	for _, l := range ls.listeners {
		if l.snap.Status == "active" && now.After(l.snap.ExpiresAt) {
			l.snap.Status = "stopped_timeout"
		}
	}
	cutoff := now.Add(-5 * time.Minute)
	for id, ts := range ls.botSentIDs {
		if ts.Before(cutoff) {
			delete(ls.botSentIDs, id)
		}
	}
	if len(ls.listeners) > maxTotalListeners {
		var active, inactive []*chatListener
		for _, l := range ls.listeners {
			if l.snap.Status == "active" {
				active = append(active, l)
			} else {
				inactive = append(inactive, l)
			}
		}
		keepInactive := maxTotalListeners - len(active)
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
	chatJID := util.StripADDevice(cfg.ChatJID)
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
	replyText := strings.TrimSpace(cfg.ReplyText)
	if replyText != "" && cfg.MaxReplies == 0 && cfg.CooldownSeconds < 1 {
		cfg.CooldownSeconds = 1
	}

	displayName := strings.TrimSpace(cfg.DisplayName)
	aliasSet := map[string]bool{chatJID: true}
	if m.MsgStore != nil {
		for _, a := range m.MsgStore.ResolveJIDAliases(chatJID) {
			if s := util.StripADDevice(a); s != "" {
				aliasSet[s] = true
			}
		}
		if displayName == "" {
			displayName = m.MsgStore.LookupDisplayName(chatJID)
		}
	}

	now := time.Now()
	l := &chatListener{
		snap: ChatListenerSnapshot{
			ID:              util.NewShortID("lst"),
			ChatJID:         chatJID,
			DisplayName:     displayName,
			ReplyText:       replyText,
			TriggerContains: strings.TrimSpace(cfg.TriggerContains),
			MaxReplies:      cfg.MaxReplies,
			StopOnUserReply: cfg.StopOnUserReply,
			CooldownSeconds: cfg.CooldownSeconds,
			ReadApproved:    cfg.ReadApproved,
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

	activeCount := 0
	for _, existing := range ls.listeners {
		if existing.snap.Status != "active" {
			continue
		}
		if aliasesIntersect(existing.aliases, aliasSet) {
			existing.snap.Status = "stopped_replaced"
			continue
		}
		activeCount++
	}
	if activeCount >= maxActiveListeners {
		ls.mu.Unlock()
		return nil, fmt.Errorf("active listener limit reached (%d); stop an existing listener first", maxActiveListeners)
	}

	ls.listeners = append(ls.listeners, l)
	snap := cloneSnapshot(l.snap)
	ls.mu.Unlock()

	return &snap, nil
}

// StopListener manually stops an active listener by listener ID or chat JID/alias.
func (m *ClientManager) StopListener(idOrChat string) (bool, error) {
	target := util.StripADDevice(idOrChat)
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
	normChat := util.StripADDevice(chatJID)
	ls := m.ensureListenerState()
	now := time.Now()

	type replyTask struct {
		listener *chatListener
		msgID    string
		target   string
		reply    string
		sendFn   func(recipient, message string) (*SendResult, error)
	}
	var tasks []replyTask

	ls.mu.Lock()
	ls.expireLocked(now)

	if msgID != "" {
		if _, isBot := ls.botSentIDs[msgID]; isBot {
			ls.mu.Unlock()
			return
		}
	}

	for _, l := range ls.listeners {
		if l.snap.Status != "active" || !l.aliases[normChat] {
			continue
		}
		if isFromMe {
			if l.inFlightCount > 0 {
				continue
			}
			if l.snap.StopOnUserReply {
				l.snap.Status = "stopped_user_reply"
			}
			continue
		}

		shouldReply := false
		if l.snap.ReplyText != "" {
			triggerOK := l.snap.TriggerContains == "" ||
				strings.Contains(strings.ToLower(text), strings.ToLower(l.snap.TriggerContains))
			cooldownOK := l.snap.LastReplyAt == nil ||
				l.snap.CooldownSeconds == 0 ||
				now.Sub(*l.snap.LastReplyAt) >= time.Duration(l.snap.CooldownSeconds)*time.Second
			quotaOK := l.snap.MaxReplies == 0 || (l.snap.RepliesSent+l.pendingReplies) < l.snap.MaxReplies
			if triggerOK && cooldownOK && quotaOK {
				shouldReply = true
				l.pendingReplies++
				l.inFlightCount++
				tCopy := now
				l.snap.LastReplyAt = &tCopy
			}
		}

		evText := text
		if !l.snap.ReadApproved {
			evText = "[Message captured - read approval not granted]"
		}
		ev := CapturedEvent{
			ID:         msgID,
			SenderName: senderName,
			Text:       evText,
			Timestamp:  ts,
			AutoReply:  false,
		}
		l.snap.RecentEvents = append(l.snap.RecentEvents, ev)
		if len(l.snap.RecentEvents) > maxRecentEvents {
			l.snap.RecentEvents = l.snap.RecentEvents[len(l.snap.RecentEvents)-maxRecentEvents:]
		}

		if shouldReply {
			fn := l.sendFn
			if fn == nil {
				fn = m.SendMessage
			}
			tasks = append(tasks, replyTask{
				listener: l,
				msgID:    msgID,
				target:   l.snap.ChatJID,
				reply:    l.snap.ReplyText,
				sendFn:   fn,
			})
		}
	}
	ls.mu.Unlock()

	for _, task := range tasks {
		m.bgWG.Add(1)
		go func(t replyTask) {
			defer m.bgWG.Done()
			res, err := t.sendFn(t.target, t.reply)

			ls.mu.Lock()
			defer ls.mu.Unlock()
			t.listener.pendingReplies--
			if t.listener.pendingReplies < 0 {
				t.listener.pendingReplies = 0
			}
			if err != nil {
				t.listener.inFlightCount--
				if t.listener.inFlightCount < 0 {
					t.listener.inFlightCount = 0
				}
				fmt.Fprintf(os.Stderr, "[listener %s] auto-reply failed: %v\n", t.listener.snap.ID, err)
				return
			}
			// Record botSentID BEFORE clearing inFlightCount so any late echo is guaranteed ignored
			if res != nil && res.ID != "" {
				ls.botSentIDs[res.ID] = time.Now()
			}
			t.listener.inFlightCount--
			if t.listener.inFlightCount < 0 {
				t.listener.inFlightCount = 0
			}
			t.listener.snap.RepliesSent++
			if t.msgID != "" {
				for i := len(t.listener.snap.RecentEvents) - 1; i >= 0; i-- {
					if t.listener.snap.RecentEvents[i].ID == t.msgID {
						t.listener.snap.RecentEvents[i].AutoReply = true
						break
					}
				}
			}
			if t.listener.snap.MaxReplies > 0 && t.listener.snap.RepliesSent >= t.listener.snap.MaxReplies && t.listener.snap.Status == "active" {
				t.listener.snap.Status = "stopped_max_replies"
			}
		}(task)
	}
}

func schedulerBackoffSeconds(attempt int) int64 {
	switch attempt {
	case 1:
		return 15
	case 2:
		return 60
	default:
		return 300
	}
}

// RunSchedulerTick atomically claims and processes due scheduled messages once.
// Exported for deterministic unit testing without wall-clock sleeps.
func (m *ClientManager) RunSchedulerTick(ctx context.Context, now time.Time) {
	if m.MsgStore == nil {
		return
	}
	due, err := m.MsgStore.ClaimDueScheduledMessages(now.Unix(), int64(schedulerMaxLateness.Seconds()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[scheduler ERROR] failed claiming due messages: %v\n", err)
		return
	}
	if len(due) == 0 {
		return
	}

	sendFn := m.SchedulerSendFn
	if sendFn == nil {
		sendFn = m.SendMessageContext
	}

	for _, item := range due {
		if ctx.Err() != nil {
			if _, rErr := m.MsgStore.RescheduleOrFailScheduledMessage(item.ID, item.Attempts, schedulerMaxAttempts, 5, now.Unix(), "interrupted by shutdown"); rErr != nil {
				fmt.Fprintf(os.Stderr, "[scheduler ERROR] failed rescheduling %s: %v\n", item.ID, rErr)
			}
			continue
		}
		if _, err := sendFn(ctx, item.RecipientJID, item.Message); err != nil {
			backoff := schedulerBackoffSeconds(item.Attempts)
			retrying, rErr := m.MsgStore.RescheduleOrFailScheduledMessage(item.ID, item.Attempts, schedulerMaxAttempts, backoff, now.Unix(), err.Error())
			if rErr != nil {
				fmt.Fprintf(os.Stderr, "[scheduler ERROR] failed updating %s after send error: %v\n", item.ID, rErr)
			}
			if retrying {
				fmt.Fprintf(os.Stderr, "[scheduler %s] send failed (attempt %d/%d), retrying in %ds: %v\n", item.ID, item.Attempts, schedulerMaxAttempts, backoff, err)
			} else {
				fmt.Fprintf(os.Stderr, "[scheduler %s] permanently failed sending to %s: %v\n", item.ID, item.RecipientJID, err)
			}
			continue
		}
		if err := m.MsgStore.MarkScheduledMessageSent(item.ID); err != nil {
			fmt.Fprintf(os.Stderr, "[scheduler ERROR] sent %s but failed updating status: %v\n", item.ID, err)
		}
	}
}

// StartScheduler recovers interrupted rows and polls SQLite every second for due scheduled messages.
func (m *ClientManager) StartScheduler(ctx context.Context) {
	if m.MsgStore != nil {
		if n, err := m.MsgStore.RecoverInterruptedScheduledMessages(); err != nil {
			fmt.Fprintf(os.Stderr, "[scheduler ERROR] failed recovering interrupted rows: %v\n", err)
		} else if n > 0 {
			fmt.Fprintf(os.Stderr, "[scheduler] marked %d interrupted scheduled message(s) as failed\n", n)
		}
	}

	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				m.RunSchedulerTick(ctx, now)
			}
		}
	}()
}
