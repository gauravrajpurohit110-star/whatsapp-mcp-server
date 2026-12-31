package whatsapp

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mdp/qrterminal/v3"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	_ "github.com/mattn/go-sqlite3"
	"whatsapp-mcp/config"
	"whatsapp-mcp/internal/util"
	mcpStore "whatsapp-mcp/store"
)

type ClientManager struct {
	WAClient        *whatsmeow.Client
	Container       *sqlstore.Container
	DB              *sql.DB
	MsgStore        *mcpStore.MessageStore
	Connected       bool
	DBPath          string
	mu              sync.RWMutex
	terminalState   string
	sensitivePaths  []string
	historyMu       sync.Mutex
	historyWaiters  map[string][]chan struct{}
	ls              *listenerState
	bgWG            sync.WaitGroup
	SchedulerSendFn func(ctx context.Context, recipient, message string) (*SendResult, error)
}

type SendResult struct {
	ID        string    `json:"id"`
	Recipient string    `json:"recipient"`
	Timestamp time.Time `json:"timestamp"`
	Status    string    `json:"status"`
}

type StatusInfo struct {
	Connected      bool    `json:"connected"`
	LoggedIn       bool    `json:"logged_in"`
	UserJID        string  `json:"user_jid,omitempty"`
	Phone          string  `json:"phone,omitempty"`
	DatabasePath   string  `json:"database_path"`
	DatabaseSizeMB float64 `json:"database_size_mb"`
	StoredMessages int     `json:"stored_messages"`
	UnreadMessages int     `json:"unread_messages"`
	ContactsCount  int     `json:"contacts_count"`
	Engine         string  `json:"engine"`
}

var dsnPathEscaper = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// SetSensitivePaths registers additional active runtime file paths (such as --db, --whitelist, .mcp_token)
// so send_whatsapp_document cannot exfiltrate them even if renamed or symlinked.
func (m *ClientManager) SetSensitivePaths(paths ...string) {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		norm := filepath.Clean(p)
		if runtime.GOOS == "windows" {
			norm = strings.ToLower(norm)
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			rn := filepath.Clean(resolved)
			if runtime.GOOS == "windows" {
				rn = strings.ToLower(rn)
			}
			if !seen[rn] {
				seen[rn] = true
				out = append(out, rn)
			}
		}
	}
	for _, p := range paths {
		add(p)
		add(p + "-wal")
		add(p + "-shm")
		add(p + "-journal")
	}
	m.mu.Lock()
	m.sensitivePaths = out
	m.mu.Unlock()
}

func shouldIgnoreChat(chatJID string) bool {
	lower := strings.ToLower(strings.TrimSpace(chatJID))
	if lower == "status@broadcast" || strings.HasSuffix(lower, "@broadcast") {
		return true
	}
	if strings.HasSuffix(lower, "@newsletter") {
		v := strings.ToLower(strings.TrimSpace(os.Getenv("WHATSAPP_INCLUDE_NEWSLETTERS")))
		return v != "1" && v != "true" && v != "yes"
	}
	return false
}

type stderrLogger struct{ mod string }

func (l stderrLogger) Errorf(msg string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "[%s ERROR] "+msg+"\n", append([]interface{}{l.mod}, args...)...)
}
func (l stderrLogger) Warnf(msg string, args ...interface{})  {}
func (l stderrLogger) Infof(msg string, args ...interface{})  {}
func (l stderrLogger) Debugf(msg string, args ...interface{}) {}
func (l stderrLogger) Sub(mod string) waLog.Logger            { return stderrLogger{mod: mod} }

func NewClientManager(dbPath string, enableQR bool) (*ClientManager, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		absPath = dbPath
	}
	qrPath := filepath.Join(filepath.Dir(absPath), "whatsapp_qr.png")

	dsnPath := dsnPathEscaper.Replace(filepath.ToSlash(absPath))
	dsn := fmt.Sprintf("file:%s?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL", dsnPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed opening sqlite database: %w", err)
	}
	db.SetMaxOpenConns(1)

	msgStore, err := mcpStore.NewMessageStore(db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed initializing message store: %w", err)
	}

	ctx := context.Background()
	logger := stderrLogger{mod: "WhatsApp"}
	// Share the single WAL + busy_timeout DB pool between MsgStore and whatsmeow sqlstore
	container := sqlstore.NewWithDB(db, "sqlite3", logger)
	if err := container.Upgrade(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed upgrading sqlstore: %w", err)
	}

	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed getting device store: %w", err)
	}

	// Emulate Desktop Chrome Client; use on-demand per-chat history sync instead of full sync
	store.DeviceProps.Os = proto.String("Windows")
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()
	store.DeviceProps.RequireFullSync = proto.Bool(false)

	client := whatsmeow.NewClient(deviceStore, logger)

	mgr := &ClientManager{
		WAClient:       client,
		Container:      container,
		DB:             db,
		MsgStore:       msgStore,
		DBPath:         absPath,
		historyWaiters: make(map[string][]chan struct{}),
	}
	mgr.SetSensitivePaths(absPath)

	client.AddEventHandler(mgr.handleEvent)

	// If device not paired yet
	if client.Store.ID == nil {
		if enableQR {
			qrChan, qrErr := client.GetQRChannel(context.Background())
			if qrErr != nil {
				_ = db.Close()
				return nil, fmt.Errorf("failed initializing QR channel: %w", qrErr)
			}
			err = client.Connect()
			if err != nil {
				_ = db.Close()
				return nil, fmt.Errorf("failed connecting for QR: %w", err)
			}
			go func() {
				for evt := range qrChan {
					if evt.Event == "code" {
						fmt.Fprintln(os.Stderr, "\nScan this QR code in WhatsApp to link your account:")
						qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stderr)
						if pngBytes, encErr := qrcode.Encode(evt.Code, qrcode.Medium, 256); encErr == nil {
							if wErr := os.WriteFile(qrPath, pngBytes, 0600); wErr == nil {
								fmt.Fprintf(os.Stderr, "QR code also saved to %s\n", qrPath)
							}
						}
					} else {
						fmt.Fprintf(os.Stderr, "QR Event: %s\n", evt.Event)
						if evt.Event == "success" {
							_ = os.Remove(qrPath)
						}
					}
				}
			}()
		} else {
			_ = db.Close()
			return nil, fmt.Errorf("whatsapp device is not paired. Run with --pair-qr flag first")
		}
	} else {
		if err := client.Connect(); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			fmt.Fprintf(os.Stderr, "Warning: initial WhatsApp connection failed (will retry on demand): %v\n", err)
		}
	}

	return mgr, nil
}

func (m *ClientManager) handleEvent(rawEvt interface{}) {
	switch evt := rawEvt.(type) {
	case *events.Connected:
		m.mu.Lock()
		m.Connected = true
		m.terminalState = ""
		m.mu.Unlock()
		fmt.Fprintln(os.Stderr, "WhatsApp connected successfully!")

	case *events.Disconnected:
		m.mu.Lock()
		m.Connected = false
		m.mu.Unlock()
		fmt.Fprintln(os.Stderr, "WhatsApp disconnected. Auto-reconnecting...")

	case *events.LoggedOut:
		m.mu.Lock()
		m.Connected = false
		m.terminalState = fmt.Sprintf("logged out (reason: %v); re-pair using --pair-qr", evt.Reason)
		m.mu.Unlock()
		fmt.Fprintf(os.Stderr, "WhatsApp session logged out (reason: %v). Re-pair using --pair-qr.\n", evt.Reason)

	case *events.StreamReplaced:
		m.mu.Lock()
		m.Connected = false
		m.terminalState = "stream replaced by another instance; stop duplicate processes"
		m.mu.Unlock()
		fmt.Fprintln(os.Stderr, "WhatsApp stream replaced by another connection (stop duplicate instances).")

	case *events.TemporaryBan:
		m.mu.Lock()
		m.Connected = false
		m.terminalState = fmt.Sprintf("temporary ban active (code: %v, expire: %v)", evt.Code, evt.Expire)
		m.mu.Unlock()
		fmt.Fprintf(os.Stderr, "WhatsApp temporary ban event (code: %v, expire: %v).\n", evt.Code, evt.Expire)

	case *events.Message:
		chatJID := evt.Info.Chat.ToNonAD().String()
		if shouldIgnoreChat(chatJID) {
			return
		}
		text := extractMessageText(evt.Message)
		if text == "" {
			return
		}

		senderJID := evt.Info.Sender.ToNonAD().String()
		senderName := evt.Info.PushName
		if senderName == "" {
			senderName = senderJID
		}

		record := &mcpStore.MessageRecord{
			ID:         evt.Info.ID,
			ChatJID:    chatJID,
			SenderJID:  senderJID,
			SenderName: senderName,
			Text:       text,
			Timestamp:  evt.Info.Timestamp,
			IsFromMe:   evt.Info.IsFromMe,
			IsGroup:    evt.Info.IsGroup,
			IsRead:     evt.Info.IsFromMe,
		}

		if err := m.MsgStore.SaveMessageWithMedia(record, extractMediaInfoJSON(evt.Message)); err != nil {
			fmt.Fprintf(os.Stderr, "[store ERROR] failed saving message %s: %v\n", evt.Info.ID, err)
		}
		m.ProcessListenerMessage(chatJID, evt.Info.ID, senderName, text, evt.Info.IsFromMe, evt.Info.Timestamp)

	case *events.HistorySync:
		m.handleHistorySync(evt)

	case *events.MarkChatAsRead:
		if evt.Action != nil && evt.Action.GetRead() {
			aliases := m.MsgStore.ResolveJIDAliases(evt.JID.ToNonAD().String())
			if err := m.MsgStore.MarkChatAsRead(aliases, evt.Timestamp.Unix()); err != nil {
				fmt.Fprintf(os.Stderr, "[store ERROR] failed marking chat read: %v\n", err)
			}
		}

	case *events.Receipt:
		if evt.Type == types.ReceiptTypeRead || evt.Type == types.ReceiptTypeReadSelf {
			for _, id := range evt.MessageIDs {
				if err := m.MsgStore.MarkMessageRead(string(id)); err != nil {
					fmt.Fprintf(os.Stderr, "[store ERROR] failed marking receipt read for %s: %v\n", id, err)
				}
			}
		}
	}
}

func (m *ClientManager) handleHistorySync(evt *events.HistorySync) {
	if evt == nil || evt.Data == nil {
		return
	}

	for _, conv := range evt.Data.GetConversations() {
		rawChatID := conv.GetID()
		if rawChatID == "" {
			continue
		}
		chatJIDStr := rawChatID
		if parsed, err := types.ParseJID(rawChatID); err == nil {
			chatJIDStr = parsed.ToNonAD().String()
		}
		if shouldIgnoreChat(chatJIDStr) {
			continue
		}

		isGroup := strings.HasSuffix(chatJIDStr, "@g.us")
		chatName := conv.GetName()
		if chatName == "" {
			chatName = conv.GetDisplayName()
		}
		unreadCount := int(conv.GetUnreadCount())
		if err := m.MsgStore.UpsertChatMeta(chatJIDStr, chatName, unreadCount, isGroup); err != nil {
			fmt.Fprintf(os.Stderr, "[store ERROR] failed upserting chat meta %s: %v\n", chatJIDStr, err)
		}

		myJID := ""
		if m.WAClient != nil && m.WAClient.Store != nil && m.WAClient.Store.ID != nil {
			myJID = m.WAClient.Store.ID.ToNonAD().String()
		}

		var records []mcpStore.BatchMessage
		for _, histMsg := range conv.GetMessages() {
			webMsg := histMsg.GetMessage()
			if webMsg == nil || webMsg.GetKey() == nil {
				continue
			}
			text := extractMessageText(webMsg.GetMessage())
			if text == "" {
				continue
			}

			key := webMsg.GetKey()
			msgID := key.GetID()
			if msgID == "" {
				continue
			}
			fromMe := key.GetFromMe()
			senderJID := chatJIDStr
			if p := key.GetParticipant(); p != "" {
				if parsed, err := types.ParseJID(p); err == nil {
					senderJID = parsed.ToNonAD().String()
				} else {
					senderJID = p
				}
			} else if fromMe && myJID != "" {
				senderJID = myJID
			}

			senderName := webMsg.GetPushName()
			if senderName == "" {
				if fromMe {
					senderName = "Self"
				} else {
					senderName = senderJID
				}
			}

			ts := time.Unix(int64(webMsg.GetMessageTimestamp()), 0)
			records = append(records, mcpStore.BatchMessage{
				Record: &mcpStore.MessageRecord{
					ID:         msgID,
					ChatJID:    chatJIDStr,
					SenderJID:  senderJID,
					SenderName: senderName,
					Text:       text,
					Timestamp:  ts,
					IsFromMe:   fromMe,
					IsGroup:    isGroup,
					IsRead:     true,
				},
				MediaJSON: extractMediaInfoJSON(webMsg.GetMessage()),
			})
		}

		// Sort newest first so we can mark the latest `unreadCount` incoming messages as unread
		sort.Slice(records, func(i, j int) bool {
			return records[i].Record.Timestamp.After(records[j].Record.Timestamp)
		})

		remainingUnread := unreadCount
		for i := range records {
			if remainingUnread > 0 && !records[i].Record.IsFromMe {
				records[i].Record.IsRead = false
				remainingUnread--
			}
		}
		if err := m.MsgStore.SaveMessagesBatch(records); err != nil {
			fmt.Fprintf(os.Stderr, "[store ERROR] failed saving history batch for %s: %v\n", chatJIDStr, err)
		}

		m.notifyHistoryWaiters(chatJIDStr)
	}
}

func unwrapMessage(msg *waE2E.Message) (*waE2E.Message, bool) {
	isViewOnce := false
	cur := msg
	for i := 0; i < 5 && cur != nil; i++ {
		switch {
		case cur.EphemeralMessage != nil && cur.EphemeralMessage.Message != nil:
			cur = cur.EphemeralMessage.Message
		case cur.ViewOnceMessage != nil && cur.ViewOnceMessage.Message != nil:
			isViewOnce = true
			cur = cur.ViewOnceMessage.Message
		case cur.ViewOnceMessageV2 != nil && cur.ViewOnceMessageV2.Message != nil:
			isViewOnce = true
			cur = cur.ViewOnceMessageV2.Message
		case cur.ViewOnceMessageV2Extension != nil && cur.ViewOnceMessageV2Extension.Message != nil:
			isViewOnce = true
			cur = cur.ViewOnceMessageV2Extension.Message
		case cur.DocumentWithCaptionMessage != nil && cur.DocumentWithCaptionMessage.Message != nil:
			cur = cur.DocumentWithCaptionMessage.Message
		case cur.EditedMessage != nil && cur.EditedMessage.Message != nil:
			cur = cur.EditedMessage.Message
		default:
			return cur, isViewOnce
		}
	}
	return cur, isViewOnce
}

func extractMessageText(raw *waE2E.Message) string {
	msg, isViewOnce := unwrapMessage(raw)
	if msg == nil {
		return ""
	}
	voPrefix := ""
	if isViewOnce {
		voPrefix = "[ViewOnce] "
	}
	if msg.Conversation != nil && *msg.Conversation != "" {
		return voPrefix + *msg.Conversation
	}
	if msg.ExtendedTextMessage != nil && msg.ExtendedTextMessage.Text != nil && *msg.ExtendedTextMessage.Text != "" {
		return voPrefix + *msg.ExtendedTextMessage.Text
	}
	if msg.ImageMessage != nil {
		if msg.ImageMessage.Caption != nil && *msg.ImageMessage.Caption != "" {
			return voPrefix + "[Image] " + *msg.ImageMessage.Caption
		}
		return voPrefix + "[Image]"
	}
	if msg.VideoMessage != nil {
		if msg.VideoMessage.Caption != nil && *msg.VideoMessage.Caption != "" {
			return voPrefix + "[Video] " + *msg.VideoMessage.Caption
		}
		return voPrefix + "[Video]"
	}
	if msg.DocumentMessage != nil {
		name := msg.DocumentMessage.GetFileName()
		prefix := "[Document]"
		if name != "" {
			prefix = fmt.Sprintf("[Document: %s]", name)
		}
		if msg.DocumentMessage.Caption != nil && *msg.DocumentMessage.Caption != "" {
			return voPrefix + prefix + " " + *msg.DocumentMessage.Caption
		}
		return voPrefix + prefix
	}
	if msg.AudioMessage != nil {
		return voPrefix + "[Audio]"
	}
	if msg.StickerMessage != nil {
		return voPrefix + "[Sticker]"
	}
	if msg.ContactMessage != nil {
		return voPrefix + "[Contact: " + msg.ContactMessage.GetDisplayName() + "]"
	}
	if msg.LocationMessage != nil {
		return voPrefix + "[Location]"
	}
	if msg.PollCreationMessage != nil && msg.PollCreationMessage.GetName() != "" {
		return voPrefix + "[Poll: " + msg.PollCreationMessage.GetName() + "]"
	}
	if msg.PollCreationMessageV2 != nil && msg.PollCreationMessageV2.GetName() != "" {
		return voPrefix + "[Poll: " + msg.PollCreationMessageV2.GetName() + "]"
	}
	if msg.PollCreationMessageV3 != nil && msg.PollCreationMessageV3.GetName() != "" {
		return voPrefix + "[Poll: " + msg.PollCreationMessageV3.GetName() + "]"
	}
	if msg.ButtonsMessage != nil && msg.ButtonsMessage.GetContentText() != "" {
		return msg.ButtonsMessage.GetContentText()
	}
	if msg.ListMessage != nil && msg.ListMessage.GetDescription() != "" {
		return msg.ListMessage.GetDescription()
	}
	return ""
}

func (m *ClientManager) ParseJID(target string) (types.JID, error) {
	clean := util.StripADDevice(target)
	lower := strings.ToLower(clean)
	if strings.HasSuffix(lower, "@g.us") || strings.HasSuffix(lower, "@s.whatsapp.net") || strings.HasSuffix(lower, "@lid") {
		return types.ParseJID(clean)
	}

	digits := config.NormalizePhone(clean)
	if util.IsPhoneLike(clean) && len(digits) >= 7 {
		return types.NewJID(digits, types.DefaultUserServer), nil
	}

	// Fallback: resolve by contact full_name or push_name from whatsmeow_contacts
	var jidStr string
	err := m.DB.QueryRow(
		`SELECT their_jid FROM whatsmeow_contacts
		 WHERE LOWER(full_name) = LOWER(?) OR LOWER(push_name) = LOWER(?)
		 ORDER BY CASE WHEN their_jid LIKE '%@s.whatsapp.net' THEN 0 ELSE 1 END
		 LIMIT 1`,
		clean, clean,
	).Scan(&jidStr)
	if err == sql.ErrNoRows {
		pattern := "%" + util.EscapeLike(clean) + "%"
		err = m.DB.QueryRow(
			`SELECT their_jid FROM whatsmeow_contacts
			 WHERE LOWER(full_name) LIKE LOWER(?) ESCAPE '\' OR LOWER(push_name) LIKE LOWER(?) ESCAPE '\'
			 ORDER BY CASE WHEN their_jid LIKE '%@s.whatsapp.net' THEN 0 ELSE 1 END
			 LIMIT 1`,
			pattern, pattern,
		).Scan(&jidStr)
	}
	if err != nil {
		return types.EmptyJID, fmt.Errorf("invalid phone number or unknown contact: %s", target)
	}
	return types.ParseJID(jidStr)
}

func (m *ClientManager) recordAndBuildResult(targetJID types.JID, resp whatsmeow.SendResponse, summaryText string) *SendResult {
	myJID := ""
	if m.WAClient.Store.ID != nil {
		myJID = m.WAClient.Store.ID.ToNonAD().String()
	}

	rec := &mcpStore.MessageRecord{
		ID:         resp.ID,
		ChatJID:    targetJID.ToNonAD().String(),
		SenderJID:  myJID,
		SenderName: "Self",
		Text:       summaryText,
		Timestamp:  resp.Timestamp,
		IsFromMe:   true,
		IsGroup:    targetJID.Server == types.GroupServer,
	}
	if err := m.MsgStore.SaveMessage(rec); err != nil {
		fmt.Fprintf(os.Stderr, "[store ERROR] failed saving sent message %s: %v\n", resp.ID, err)
	}

	return &SendResult{
		ID:        resp.ID,
		Recipient: targetJID.String(),
		Timestamp: resp.Timestamp,
		Status:    "sent",
	}
}

func (m *ClientManager) ensureConnected() error {
	if m.WAClient == nil {
		return fmt.Errorf("whatsapp client not initialized")
	}
	m.mu.RLock()
	term := m.terminalState
	m.mu.RUnlock()
	if term != "" {
		return fmt.Errorf("whatsapp connection unavailable: %s", term)
	}
	if m.WAClient.IsConnected() {
		return nil
	}
	if err := m.WAClient.Connect(); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		return fmt.Errorf("whatsapp disconnected and reconnect failed: %w", err)
	}
	return nil
}

func (m *ClientManager) SendMessage(recipient string, text string) (*SendResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return m.SendMessageContext(ctx, recipient, text)
}

func (m *ClientManager) SendMessageContext(ctx context.Context, recipient string, text string) (*SendResult, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	targetJID, err := m.ParseJID(recipient)
	if err != nil {
		return nil, err
	}

	msg := &waE2E.Message{
		Conversation: proto.String(text),
	}

	sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := m.WAClient.SendMessage(sendCtx, targetJID, msg)
	if err != nil {
		return nil, fmt.Errorf("failed sending message: %w", err)
	}

	return m.recordAndBuildResult(targetJID, resp, text), nil
}

const maxMediaBytes int64 = 100 * 1024 * 1024 // 100 MB

func normalizeFSPath(p string) string {
	cleaned := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

func (m *ClientManager) isSensitiveFilePath(realPath string) bool {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("WHATSAPP_ALLOW_SENSITIVE_SEND"))); v == "1" || v == "true" {
		return false
	}

	norm := normalizeFSPath(realPath)
	m.mu.RLock()
	extra := m.sensitivePaths
	m.mu.RUnlock()
	for _, sp := range extra {
		if norm == sp {
			return true
		}
	}

	slash := filepath.ToSlash(strings.ToLower(realPath))
	for _, dirToken := range []string{"/.ssh/", "/.gnupg/", "/.aws/", "/.kube/", "/.config/gcloud/"} {
		if strings.Contains(slash, dirToken) {
			return true
		}
	}

	base := strings.ToLower(filepath.Base(realPath))
	switch base {
	case ".mcp_token", "whitelist.json", "neonize_session.sqlite3", "neonize_session.sqlite3-wal", "neonize_session.sqlite3-shm",
		"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", "credentials.json", "credentials",
		".git-credentials", ".npmrc", ".pypirc", ".netrc", "cookies.json", "cookies.sqlite":
		return true
	}
	if strings.HasPrefix(base, ".env") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".pfx") ||
		strings.HasSuffix(base, ".p12") ||
		strings.HasSuffix(base, ".jks") ||
		strings.HasSuffix(base, ".keystore") ||
		strings.Contains(base, ".sqlite") ||
		strings.HasSuffix(base, ".db") ||
		strings.HasSuffix(base, ".db-wal") ||
		strings.HasSuffix(base, ".db-shm") ||
		strings.HasSuffix(base, ".db-journal") {
		return true
	}
	return false
}

func isUNCPath(p string) bool {
	return strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")
}

func hasWindowsADS(p string) bool {
	// Skip drive prefix like "C:\"
	rest := p
	if len(rest) >= 2 && ((rest[0] >= 'A' && rest[0] <= 'Z') || (rest[0] >= 'a' && rest[0] <= 'z')) && rest[1] == ':' {
		rest = rest[2:]
	}
	return strings.Contains(rest, ":")
}

// CanonicalizeDocumentPath resolves symlinks and validates that filePath is a regular,
// non-sensitive file within WhatsApp's 100 MB limit.
func (m *ClientManager) CanonicalizeDocumentPath(filePath string) (string, error) {
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return "", fmt.Errorf("file_path cannot be empty")
	}
	if isUNCPath(trimmed) {
		return "", fmt.Errorf("UNC network paths are blocked for security")
	}
	if hasWindowsADS(trimmed) {
		return "", fmt.Errorf("alternate data stream paths are blocked for security")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid file path %s: %w", filePath, err)
	}
	if isUNCPath(abs) {
		return "", fmt.Errorf("UNC network paths are blocked for security")
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("failed resolving file %s: %w", filePath, err)
	}
	if m.isSensitiveFilePath(resolved) {
		return "", fmt.Errorf("blocked sending sensitive credential/session file: %s", filepath.Base(resolved))
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("failed accessing file %s: %w", filePath, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("path %s is not a regular file", filePath)
	}
	if fi.Size() > maxMediaBytes {
		return "", fmt.Errorf("file exceeds 100 MB WhatsApp limit (%d bytes)", fi.Size())
	}
	return resolved, nil
}

// SendDocument uploads a local file and sends it as a WhatsApp document message.
func (m *ClientManager) SendDocument(recipient string, filePath string, caption string) (*SendResult, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	realPath, err := m.CanonicalizeDocumentPath(filePath)
	if err != nil {
		return nil, err
	}

	targetJID, err := m.ParseJID(recipient)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(realPath)
	if err != nil {
		return nil, fmt.Errorf("failed opening file %s: %w", realPath, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed stating file %s: %w", realPath, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("path %s is not a regular file", realPath)
	}
	if fi.Size() > maxMediaBytes {
		return nil, fmt.Errorf("file exceeds 100 MB WhatsApp limit (%d bytes)", fi.Size())
	}

	data, err := io.ReadAll(io.LimitReader(f, maxMediaBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed reading file %s: %w", realPath, err)
	}
	if int64(len(data)) > maxMediaBytes {
		return nil, fmt.Errorf("file exceeds 100 MB WhatsApp limit")
	}

	mimeType := mime.TypeByExtension(filepath.Ext(filePath))
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	if idx := strings.Index(mimeType, ";"); idx != -1 {
		mimeType = strings.TrimSpace(mimeType[:idx])
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	uploaded, err := m.WAClient.Upload(ctx, data, whatsmeow.MediaDocument)
	if err != nil {
		return nil, fmt.Errorf("failed uploading document: %w", err)
	}

	fileName := filepath.Base(filePath)
	docMsg := &waE2E.DocumentMessage{
		URL:           proto.String(uploaded.URL),
		DirectPath:    proto.String(uploaded.DirectPath),
		MediaKey:      uploaded.MediaKey,
		Mimetype:      proto.String(mimeType),
		FileEncSHA256: uploaded.FileEncSHA256,
		FileSHA256:    uploaded.FileSHA256,
		FileLength:    proto.Uint64(uint64(len(data))),
		FileName:      proto.String(fileName),
		Title:         proto.String(fileName),
	}
	if caption != "" {
		docMsg.Caption = proto.String(caption)
	}

	msg := &waE2E.Message{
		DocumentMessage: docMsg,
	}

	resp, err := m.WAClient.SendMessage(ctx, targetJID, msg)
	if err != nil {
		return nil, fmt.Errorf("failed sending document: %w", err)
	}

	summary := fmt.Sprintf("[Document: %s]", fileName)
	if caption != "" {
		summary = summary + " " + caption
	}
	return m.recordAndBuildResult(targetJID, resp, summary), nil
}

func resolveToolExe(envKey string, candidates []string, fallbackName string) string {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		if _, err := os.Stat(v); err == nil {
			return v
		}
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	if p, err := exec.LookPath(fallbackName); err == nil {
		return p
	}
	return ""
}

func parseWavDurationAndWaveform(wavBytes []byte) (uint32, []byte) {
	if len(wavBytes) < 44 || string(wavBytes[:4]) != "RIFF" {
		return 3, make([]byte, 64)
	}
	sampleRate := binary.LittleEndian.Uint32(wavBytes[24:28])
	channels := binary.LittleEndian.Uint16(wavBytes[22:24])
	bitsPerSample := binary.LittleEndian.Uint16(wavBytes[34:36])
	if sampleRate == 0 {
		sampleRate = 24000
	}
	if channels == 0 {
		channels = 1
	}
	if bitsPerSample == 0 {
		bitsPerSample = 16
	}

	// Find 'data' chunk safely using int64 arithmetic to prevent overflow on malformed WAV headers
	offset := int64(12)
	wavLen := int64(len(wavBytes))
	var pcm []byte
	for offset+8 <= wavLen {
		chunkID := string(wavBytes[offset : offset+4])
		chunkSize := int64(binary.LittleEndian.Uint32(wavBytes[offset+4 : offset+8]))
		if chunkID == "data" {
			end := offset + 8 + chunkSize
			if end > wavLen || end < offset+8 {
				end = wavLen
			}
			pcm = wavBytes[offset+8 : end]
			break
		}
		if chunkSize <= 0 || offset+8+chunkSize > wavLen {
			break
		}
		offset += 8 + chunkSize
		if chunkSize%2 == 1 {
			offset++
		}
	}
	if len(pcm) == 0 && len(wavBytes) > 44 {
		pcm = wavBytes[44:]
	}

	bytesPerSec := int(sampleRate) * int(channels) * int(bitsPerSample/8)
	dur := uint32(1)
	if bytesPerSec > 0 && len(pcm) > 0 {
		d := math.Round(float64(len(pcm)) / float64(bytesPerSec))
		if d < 1 {
			d = 1
		}
		dur = uint32(d)
	}

	// Compute 64-bar WhatsApp PTT waveform (0..100)
	waveform := make([]byte, 64)
	totalSamples := len(pcm) / 2
	if totalSamples >= 64 {
		step := totalSamples / 64
		for i := 0; i < 64; i++ {
			var maxAmp float64
			start := i * step
			end := start + step
			if end > totalSamples {
				end = totalSamples
			}
			for s := start; s < end; s += 8 {
				val := int16(binary.LittleEndian.Uint16(pcm[s*2 : s*2+2]))
				amp := math.Abs(float64(val)) / 32768.0
				if amp > maxAmp {
					maxAmp = amp
				}
			}
			bar := int(math.Min(100, math.Round(maxAmp*140)))
			waveform[i] = byte(bar)
		}
	}
	return dur, waveform
}

// ValidateVoiceLang validates BCP-47-like short language codes to prevent CLI flag injection.
func ValidateVoiceLang(lang string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(lang))
	if clean == "" {
		return "en", nil
	}
	parts := strings.Split(clean, "-")
	if len(parts) > 2 {
		return "", fmt.Errorf("invalid lang code %q", lang)
	}
	p0 := parts[0]
	if len(p0) < 2 || len(p0) > 8 {
		return "", fmt.Errorf("invalid lang code %q", lang)
	}
	for i := 0; i < len(p0); i++ {
		if p0[i] < 'a' || p0[i] > 'z' {
			return "", fmt.Errorf("invalid lang code %q", lang)
		}
	}
	if len(parts) == 2 {
		p1 := parts[1]
		if len(p1) < 2 || len(p1) > 8 {
			return "", fmt.Errorf("invalid lang code %q", lang)
		}
		for i := 0; i < len(p1); i++ {
			c := p1[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
				return "", fmt.Errorf("invalid lang code %q", lang)
			}
		}
	}
	return clean, nil
}

// ValidateVoiceArgs prevents CLI flag injection and invalid numeric inputs for ptts.
func ValidateVoiceArgs(voice, text string, durationDelta float64) (string, string, error) {
	if math.IsNaN(durationDelta) || math.IsInf(durationDelta, 0) || durationDelta < -5.0 || durationDelta > 5.0 {
		return "", "", fmt.Errorf("duration_delta must be a finite number between -5.0 and 5.0")
	}

	cleanVoice := strings.TrimSpace(voice)
	if strings.HasPrefix(cleanVoice, "-") {
		return "", "", fmt.Errorf("invalid voice name/path: cannot start with '-'")
	}
	if cleanVoice != "" && (strings.ContainsAny(cleanVoice, `/\`) || strings.HasSuffix(strings.ToLower(cleanVoice), ".safetensors")) {
		abs, err := filepath.Abs(cleanVoice)
		if err != nil {
			return "", "", fmt.Errorf("invalid voice path: %w", err)
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", "", fmt.Errorf("failed resolving voice path: %w", err)
		}
		if !strings.HasSuffix(strings.ToLower(resolved), ".safetensors") {
			return "", "", fmt.Errorf("voice file must have .safetensors extension")
		}
		fi, err := os.Stat(resolved)
		if err != nil || !fi.Mode().IsRegular() {
			return "", "", fmt.Errorf("voice path must be an existing regular file")
		}
		cleanVoice = resolved
	}

	cleanText := strings.TrimSpace(text)
	if cleanText == "" {
		return "", "", fmt.Errorf("voice text cannot be empty")
	}
	if strings.HasPrefix(cleanText, "-") {
		// Prevent leading '-' text from being parsed as a CLI option by any TTS binary parser
		cleanText = " " + cleanText
	}
	return cleanVoice, cleanText, nil
}

// SendVoiceMessage synthesizes expressive speech using Gradium Phonon (ptts) with a custom voice
// and sends it as a native WhatsApp PTT voice message (.ogg Opus).
func (m *ClientManager) SendVoiceMessage(recipient string, text string, voice string, temperature float64, durationDelta float64, lang string) (*SendResult, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	targetJID, err := m.ParseJID(recipient)
	if err != nil {
		return nil, err
	}

	pttsName := "ptts"
	ffmpegName := "ffmpeg"
	if runtime.GOOS == "windows" {
		pttsName = "ptts.exe"
		ffmpegName = "ffmpeg.exe"
	}
	pttsExe := resolveToolExe("PHONON_EXE", nil, pttsName)
	if pttsExe == "" {
		return nil, fmt.Errorf("%s not found (set PHONON_EXE env var or add %s to PATH)", pttsName, pttsName)
	}

	ffmpegExe := resolveToolExe("FFMPEG_EXE", nil, ffmpegName)
	if ffmpegExe == "" {
		return nil, fmt.Errorf("%s not found (set FFMPEG_EXE env var or add %s to PATH)", ffmpegName, ffmpegName)
	}

	if strings.TrimSpace(voice) == "" {
		customVoice := strings.TrimSpace(os.Getenv("PHONON_VOICE_PATH"))
		if customVoice != "" {
			if _, err := os.Stat(customVoice); err == nil {
				voice = customVoice
			} else {
				voice = "Zoey"
			}
		} else {
			voice = "Zoey"
		}
	}

	if math.IsNaN(temperature) || math.IsInf(temperature, 0) || temperature <= 0 {
		temperature = 0.55
	}
	if temperature > 1.0 {
		temperature = 1.0
	}

	cleanText := strings.TrimSpace(text)
	cleanText = strings.ReplaceAll(cleanText, "\u2011", "-")
	cleanText = strings.ReplaceAll(cleanText, "\u2013", ", ")
	cleanText = strings.ReplaceAll(cleanText, "\u2014", ", ")
	cleanText = strings.ReplaceAll(cleanText, "\u2192", " to ")
	cleanText = strings.ReplaceAll(cleanText, "->", " to ")

	safeVoice, safeText, err := ValidateVoiceArgs(voice, cleanText, durationDelta)
	if err != nil {
		return nil, err
	}
	voice = safeVoice
	cleanText = safeText

	cleanLang, err := ValidateVoiceLang(lang)
	if err != nil {
		return nil, err
	}
	modelID := "hf://gradium/phonon-31m-en"
	if cleanLang == "hi" {
		modelID = "hf://gradium/phonon-40m-hi"
	} else if cleanLang != "en" {
		modelID = "hf://gradium/phonon-40m-multilingual"
	}

	tmpDir, err := os.MkdirTemp("", "wa_phonon_*")
	if err != nil {
		return nil, fmt.Errorf("failed creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	wavPath := filepath.Join(tmpDir, "voice.wav")
	oggPath := filepath.Join(tmpDir, "voice.ogg")

	args := []string{
		"--model", modelID,
		"--voice", voice,
		"--weights", "model.safetensors",
		"--device", "cpu",
		"--threads", "2",
		"--temperature", fmt.Sprintf("%.2f", temperature),
		"--rewrites", "all",
		"--lang", cleanLang,
		"--output", wavPath,
	}
	if durationDelta != 0 {
		args = append(args, "--condition", fmt.Sprintf("duration_delta=%.2f", durationDelta))
	}
	args = append(args, cleanText)

	ctxTTS, cancelTTS := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancelTTS()
	cmdTTS := exec.CommandContext(ctxTTS, pttsExe, args...)
	cmdTTS.Dir = filepath.Dir(pttsExe)
	if out, err := cmdTTS.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("phonon synthesis failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		return nil, fmt.Errorf("failed reading synthesized WAV: %w", err)
	}
	durationSec, waveform := parseWavDurationAndWaveform(wavBytes)

	ctxFF, cancelFF := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelFF()
	cmdFF := exec.CommandContext(ctxFF, ffmpegExe,
		"-y", "-i", wavPath,
		"-c:a", "libopus", "-b:a", "32k", "-ar", "16000", "-ac", "1", "-application", "voip",
		oggPath,
	)
	if out, err := cmdFF.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg opus encode failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	oggBytes, err := os.ReadFile(oggPath)
	if err != nil {
		return nil, fmt.Errorf("failed reading encoded OGG: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	uploaded, err := m.WAClient.Upload(ctx, oggBytes, whatsmeow.MediaAudio)
	if err != nil {
		return nil, fmt.Errorf("failed uploading voice note: %w", err)
	}

	audioMsg := &waE2E.AudioMessage{
		URL:           proto.String(uploaded.URL),
		DirectPath:    proto.String(uploaded.DirectPath),
		MediaKey:      uploaded.MediaKey,
		Mimetype:      proto.String("audio/ogg; codecs=opus"),
		FileEncSHA256: uploaded.FileEncSHA256,
		FileSHA256:    uploaded.FileSHA256,
		FileLength:    proto.Uint64(uint64(len(oggBytes))),
		Seconds:       proto.Uint32(durationSec),
		PTT:           proto.Bool(true),
		Waveform:      waveform,
	}

	resp, err := m.WAClient.SendMessage(ctx, targetJID, &waE2E.Message{
		AudioMessage: audioMsg,
	})
	if err != nil {
		return nil, fmt.Errorf("failed sending voice message: %w", err)
	}

	summary := fmt.Sprintf("[Voice Message %ds] %s", durationSec, cleanText)
	return m.recordAndBuildResult(targetJID, resp, summary), nil
}

func (m *ClientManager) GetStatus() StatusInfo {
	m.mu.RLock()
	connected := m.Connected
	m.mu.RUnlock()

	liveConnected := connected && m.WAClient != nil && m.WAClient.IsConnected()
	loggedIn := m.WAClient != nil && m.WAClient.IsLoggedIn()

	userJID := ""
	phone := ""
	if m.WAClient != nil && m.WAClient.Store != nil && m.WAClient.Store.ID != nil {
		userJID = m.WAClient.Store.ID.ToNonAD().String()
		phone = m.WAClient.Store.ID.User
	}

	var totalBytes int64
	if fi, err := os.Stat(m.DBPath); err == nil {
		totalBytes += fi.Size()
	}
	if fi, err := os.Stat(m.DBPath + "-wal"); err == nil {
		totalBytes += fi.Size()
	}
	dbSizeMB := float64(totalBytes) / (1024 * 1024)

	contactsCount := 0
	_ = m.DB.QueryRow(`SELECT COUNT(*) FROM whatsmeow_contacts;`).Scan(&contactsCount)

	storedMsgs, _ := m.MsgStore.GetTotalMessagesCount()
	unreadMsgs, _ := m.MsgStore.GetTotalUnreadCount()

	return StatusInfo{
		Connected:      liveConnected,
		LoggedIn:       loggedIn,
		UserJID:        userJID,
		Phone:          phone,
		DatabasePath:   m.DBPath,
		DatabaseSizeMB: dbSizeMB,
		StoredMessages: storedMsgs,
		UnreadMessages: unreadMsgs,
		ContactsCount:  contactsCount,
		Engine:         "Whatsmeow (Native Go, Chrome Desktop)",
	}
}

func (m *ClientManager) Close() {
	if m.WAClient != nil {
		m.WAClient.Disconnect()
	}
	m.bgWG.Wait()
	if m.DB != nil {
		_ = m.DB.Close()
	}
}

type GroupSummary struct {
	JID              string `json:"jid"`
	Name             string `json:"name"`
	Topic            string `json:"topic,omitempty"`
	ParticipantCount int    `json:"participant_count,omitempty"`
}

type ParticipantInfo struct {
	PhoneNumber string `json:"phone_number"`
	JID         string `json:"jid"`
	PushName    string `json:"push_name"`
	FullName    string `json:"full_name"`
	IsAdmin     bool   `json:"is_admin"`
}

type GroupDetail struct {
	JID          string            `json:"jid"`
	Name         string            `json:"name"`
	Topic        string            `json:"topic"`
	Participants []ParticipantInfo `json:"participants"`
	TotalCount   int               `json:"total_count"`
}

func (m *ClientManager) ListGroups(ctx context.Context) ([]GroupSummary, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	groups, err := m.WAClient.GetJoinedGroups(ctx)
	if err != nil {
		return nil, err
	}
	res := make([]GroupSummary, 0, len(groups))
	for _, g := range groups {
		res = append(res, GroupSummary{
			JID:              g.JID.String(),
			Name:             g.GroupName.Name,
			Topic:            g.GroupTopic.Topic,
			ParticipantCount: len(g.Participants),
		})
	}
	return res, nil
}

func (m *ClientManager) GetGroupParticipants(ctx context.Context, target string) (*GroupDetail, error) {
	return m.GetGroupParticipantsChecked(ctx, target, nil)
}

// GetGroupParticipantsChecked resolves the real @g.us JID unambiguously and invokes allowFn(realJID)
// (when non-nil) before fetching participant phone numbers and saved contact names.
func (m *ClientManager) GetGroupParticipantsChecked(ctx context.Context, target string, allowFn func(groupJID string) (bool, string)) (*GroupDetail, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	var targetJID types.JID
	if strings.Contains(target, "@g.us") {
		var err error
		targetJID, err = types.ParseJID(target)
		if err != nil {
			return nil, err
		}
	} else {
		groups, err := m.WAClient.GetJoinedGroups(ctx)
		if err != nil {
			return nil, err
		}
		var exactMatches, partialMatches []types.JID
		lowerTarget := strings.ToLower(strings.TrimSpace(target))
		for _, g := range groups {
			if strings.EqualFold(g.GroupName.Name, target) {
				exactMatches = append(exactMatches, g.JID)
			} else if strings.Contains(strings.ToLower(g.GroupName.Name), lowerTarget) {
				partialMatches = append(partialMatches, g.JID)
			}
		}
		matches := exactMatches
		if len(matches) == 0 {
			matches = partialMatches
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("no joined group found matching '%s'", target)
		}
		if len(matches) > 1 {
			ids := make([]string, 0, len(matches))
			for _, j := range matches {
				ids = append(ids, j.String())
			}
			return nil, fmt.Errorf("ambiguous group name %q matches multiple groups (%s); pass an explicit group JID", target, strings.Join(ids, ", "))
		}
		targetJID = matches[0]
	}

	if allowFn != nil {
		if ok, reason := allowFn(targetJID.ToNonAD().String()); !ok {
			return nil, fmt.Errorf("ACCESS_DENIED: %s", reason)
		}
	}

	info, err := m.WAClient.GetGroupInfo(ctx, targetJID)
	if err != nil {
		return nil, fmt.Errorf("failed fetching group info: %w", err)
	}

	// Preload contacts and LID map in 2 queries instead of N+1 LIKE table scans
	type contactNames struct{ push, full string }
	contactByUser := make(map[string]contactNames)
	if cRows, cErr := m.DB.QueryContext(ctx, `SELECT their_jid, push_name, full_name FROM whatsmeow_contacts`); cErr == nil {
		for cRows.Next() {
			var jid string
			var push, full sql.NullString
			if scanErr := cRows.Scan(&jid, &push, &full); scanErr == nil {
				u := strings.Split(jid, "@")[0]
				contactByUser[u] = contactNames{push: push.String, full: full.String}
			}
		}
		_ = cRows.Close()
	}

	lidToPN := make(map[string]string)
	if lRows, lErr := m.DB.QueryContext(ctx, `SELECT lid, pn FROM whatsmeow_lid_map`); lErr == nil {
		for lRows.Next() {
			var lid, pn sql.NullString
			if scanErr := lRows.Scan(&lid, &pn); scanErr == nil && lid.String != "" && pn.String != "" {
				lidToPN[lid.String] = pn.String
			}
		}
		_ = lRows.Close()
	}

	detail := &GroupDetail{
		JID:          info.JID.String(),
		Name:         info.GroupName.Name,
		Topic:        info.GroupTopic.Topic,
		Participants: make([]ParticipantInfo, 0, len(info.Participants)),
		TotalCount:   len(info.Participants),
	}

	for _, p := range info.Participants {
		user := p.JID.User
		phone := user
		if mappedPN, ok := lidToPN[user]; ok && mappedPN != "" {
			phone = mappedPN
		}
		pushName := p.DisplayName
		fullName := ""

		if c, ok := contactByUser[phone]; ok {
			if pushName == "" {
				pushName = c.push
			}
			fullName = c.full
		} else if c, ok := contactByUser[user]; ok {
			if pushName == "" {
				pushName = c.push
			}
			fullName = c.full
		}

		detail.Participants = append(detail.Participants, ParticipantInfo{
			PhoneNumber: phone,
			JID:         p.JID.String(),
			PushName:    pushName,
			FullName:    fullName,
			IsAdmin:     p.IsAdmin || p.IsSuperAdmin,
		})
	}
	return detail, nil
}

type StoredMediaInfo struct {
	Type          string `json:"type"`
	URL           string `json:"url,omitempty"`
	DirectPath    string `json:"direct_path,omitempty"`
	MediaKey      []byte `json:"media_key,omitempty"`
	FileEncSHA256 []byte `json:"file_enc_sha256,omitempty"`
	FileSHA256    []byte `json:"file_sha256,omitempty"`
	FileLength    uint64 `json:"file_length,omitempty"`
	Mimetype      string `json:"mimetype,omitempty"`
	FileName      string `json:"file_name,omitempty"`
}

func extractMediaInfoJSON(raw *waE2E.Message) string {
	msg, _ := unwrapMessage(raw)
	if msg == nil {
		return ""
	}
	var info *StoredMediaInfo
	switch {
	case msg.ImageMessage != nil:
		m := msg.ImageMessage
		info = &StoredMediaInfo{
			Type: "image", URL: m.GetURL(), DirectPath: m.GetDirectPath(),
			MediaKey: m.GetMediaKey(), FileEncSHA256: m.GetFileEncSHA256(),
			FileSHA256: m.GetFileSHA256(), FileLength: m.GetFileLength(),
			Mimetype: m.GetMimetype(),
		}
	case msg.VideoMessage != nil:
		m := msg.VideoMessage
		info = &StoredMediaInfo{
			Type: "video", URL: m.GetURL(), DirectPath: m.GetDirectPath(),
			MediaKey: m.GetMediaKey(), FileEncSHA256: m.GetFileEncSHA256(),
			FileSHA256: m.GetFileSHA256(), FileLength: m.GetFileLength(),
			Mimetype: m.GetMimetype(),
		}
	case msg.DocumentMessage != nil:
		m := msg.DocumentMessage
		info = &StoredMediaInfo{
			Type: "document", URL: m.GetURL(), DirectPath: m.GetDirectPath(),
			MediaKey: m.GetMediaKey(), FileEncSHA256: m.GetFileEncSHA256(),
			FileSHA256: m.GetFileSHA256(), FileLength: m.GetFileLength(),
			Mimetype: m.GetMimetype(), FileName: m.GetFileName(),
		}
	case msg.AudioMessage != nil:
		m := msg.AudioMessage
		info = &StoredMediaInfo{
			Type: "audio", URL: m.GetURL(), DirectPath: m.GetDirectPath(),
			MediaKey: m.GetMediaKey(), FileEncSHA256: m.GetFileEncSHA256(),
			FileSHA256: m.GetFileSHA256(), FileLength: m.GetFileLength(),
			Mimetype: m.GetMimetype(),
		}
	case msg.StickerMessage != nil:
		m := msg.StickerMessage
		info = &StoredMediaInfo{
			Type: "sticker", URL: m.GetURL(), DirectPath: m.GetDirectPath(),
			MediaKey: m.GetMediaKey(), FileEncSHA256: m.GetFileEncSHA256(),
			FileSHA256: m.GetFileSHA256(), FileLength: m.GetFileLength(),
			Mimetype: m.GetMimetype(),
		}
	}
	if info == nil || (info.DirectPath == "" && info.URL == "") {
		return ""
	}
	b, err := json.Marshal(info)
	if err != nil {
		return ""
	}
	return string(b)
}

func (m *ClientManager) registerHistoryWaiter(aliases []string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.historyMu.Lock()
	if m.historyWaiters == nil {
		m.historyWaiters = make(map[string][]chan struct{})
	}
	for _, a := range aliases {
		key := util.StripADDevice(a)
		if key != "" {
			m.historyWaiters[key] = append(m.historyWaiters[key], ch)
		}
	}
	m.historyMu.Unlock()

	cleanup := func() {
		m.historyMu.Lock()
		for _, a := range aliases {
			key := util.StripADDevice(a)
			waiters := m.historyWaiters[key]
			kept := waiters[:0]
			for _, w := range waiters {
				if w != ch {
					kept = append(kept, w)
				}
			}
			if len(kept) == 0 {
				delete(m.historyWaiters, key)
			} else {
				m.historyWaiters[key] = kept
			}
		}
		m.historyMu.Unlock()
	}
	return ch, cleanup
}

func (m *ClientManager) notifyHistoryWaiters(chatJID string) {
	key := util.StripADDevice(chatJID)
	m.historyMu.Lock()
	waiters := append([]chan struct{}(nil), m.historyWaiters[key]...)
	m.historyMu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// RequestChatHistory triggers an on-demand history sync for a single chat using its oldest stored message as anchor.
func (m *ClientManager) RequestChatHistory(ctx context.Context, target string, count int) (map[string]interface{}, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	count = util.ClampLimit(count, 50, 500)
	aliases := m.MsgStore.ResolveJIDAliases(target)
	oldest, err := m.MsgStore.GetOldestMessageForChat(aliases)
	if err != nil {
		return nil, fmt.Errorf("no anchor message found in local DB for '%s' (on-demand history sync requires at least 1 message in the chat first): %w", target, err)
	}

	chatJID, err := types.ParseJID(oldest.ChatJID)
	if err != nil {
		return nil, fmt.Errorf("invalid chat JID '%s': %w", oldest.ChatJID, err)
	}

	msgInfo := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chatJID,
			IsFromMe: oldest.IsFromMe,
		},
		ID:        oldest.ID,
		Timestamp: oldest.Timestamp,
	}

	waitKeys := append([]string{chatJID.ToNonAD().String()}, aliases...)
	waitCh, cleanup := m.registerHistoryWaiter(waitKeys)
	defer cleanup()

	reqMsg := m.WAClient.BuildHistorySyncRequest(msgInfo, count)
	if _, err := m.WAClient.SendPeerMessage(ctx, reqMsg); err != nil {
		return nil, fmt.Errorf("failed sending on-demand history sync request: %w", err)
	}

	synced := false
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-waitCh:
		synced = true
	case <-timer.C:
	case <-ctx.Done():
	}

	updated, _ := m.MsgStore.GetChatMessages(target, count, false)

	return map[string]interface{}{
		"success":        true,
		"synced_event":   synced,
		"chat_jid":       chatJID.String(),
		"anchor_msg_id":  oldest.ID,
		"anchor_time":    oldest.Timestamp,
		"requested":      count,
		"stored_preview": len(updated),
	}, nil
}

var invalidWinFileChars = strings.NewReplacer(
	"<", "_", ">", "_", ":", "_", `"`, "_",
	"/", "_", `\`, "_", "|", "_", "?", "_", "*", "_",
)

func sanitizeFileName(name string) string {
	base := util.SanitizeDisplayText(filepath.Base(strings.TrimSpace(name)))
	base = invalidWinFileChars.Replace(base)
	base = strings.TrimRight(base, ". ")
	base = strings.ReplaceAll(base, "\n", "_")
	base = strings.ReplaceAll(base, "\t", "_")
	if base == "" || base == "." || base == ".." {
		return "file.bin"
	}
	// Prefix Windows reserved device names (CON, PRN, AUX, NUL, COM1-9, LPT1-9)
	stem := strings.ToUpper(strings.TrimSuffix(base, filepath.Ext(base)))
	switch stem {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		base = "_" + base
	}
	return base
}

func resolveThroughExistingParent(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur := abs
	var tail []string
	for {
		resolved, rErr := filepath.EvalSymlinks(cur)
		if rErr == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(rErr) {
			return "", rErr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isWithinDir(target, baseDir string) bool {
	nt := normalizeFSPath(target)
	nb := normalizeFSPath(baseDir)
	rel, err := filepath.Rel(nb, nt)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ValidateDownloadDir resolves symlinks (including on non-existent target leaf dirs)
// and reports whether the target lies outside the default downloads directory.
func (m *ClientManager) ValidateDownloadDir(saveDir string, allowCustom bool) (string, bool, error) {
	defaultDir := filepath.Join(filepath.Dir(m.DBPath), "downloads")
	resolvedDefault, err := resolveThroughExistingParent(defaultDir)
	if err != nil {
		return "", false, fmt.Errorf("failed resolving default download dir: %w", err)
	}
	trimmed := strings.TrimSpace(saveDir)
	if trimmed == "" {
		return resolvedDefault, false, nil
	}
	if isUNCPath(trimmed) {
		return "", true, fmt.Errorf("UNC network paths are blocked for save_dir")
	}
	if hasWindowsADS(trimmed) {
		return "", true, fmt.Errorf("alternate data stream paths are blocked for save_dir")
	}
	resolvedTarget, err := resolveThroughExistingParent(trimmed)
	if err != nil {
		return "", false, fmt.Errorf("invalid save_dir %q: %w", saveDir, err)
	}
	isCustom := !isWithinDir(resolvedTarget, resolvedDefault)
	if isCustom && !allowCustom {
		return resolvedTarget, true, fmt.Errorf("custom save_dir %q outside default downloads directory requires explicit approval", resolvedTarget)
	}
	return resolvedTarget, isCustom, nil
}

// DownloadMedia decrypts and saves an attached file inside the default downloads directory.
func (m *ClientManager) DownloadMedia(ctx context.Context, msgID string, saveDir string) (map[string]interface{}, error) {
	return m.DownloadMediaWithOptions(ctx, msgID, saveDir, false)
}

// DownloadMediaWithOptions decrypts and saves an attached file.
// Custom save_dir outside the default downloads directory is rejected unless allowCustom is true.
func (m *ClientManager) DownloadMediaWithOptions(ctx context.Context, msgID string, saveDir string, allowCustom bool) (map[string]interface{}, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	targetDir, _, err := m.ValidateDownloadDir(saveDir, allowCustom)
	if err != nil {
		return nil, err
	}

	rec, err := m.MsgStore.GetMediaInfo(msgID)
	if err != nil {
		return nil, fmt.Errorf("message '%s' not found: %w", msgID, err)
	}
	if rec.MediaJSON == "" {
		return nil, fmt.Errorf("message '%s' has no downloadable media metadata", msgID)
	}

	var info StoredMediaInfo
	if err := json.Unmarshal([]byte(rec.MediaJSON), &info); err != nil {
		return nil, fmt.Errorf("corrupt media metadata: %w", err)
	}
	if info.FileLength > uint64(maxMediaBytes) {
		return nil, fmt.Errorf("media exceeds 100 MB download safety cap (%d bytes)", info.FileLength)
	}

	var downloadable whatsmeow.DownloadableMessage
	switch info.Type {
	case "image":
		downloadable = &waE2E.ImageMessage{
			URL: proto.String(info.URL), DirectPath: proto.String(info.DirectPath),
			MediaKey: info.MediaKey, FileEncSHA256: info.FileEncSHA256,
			FileSHA256: info.FileSHA256, FileLength: proto.Uint64(info.FileLength),
			Mimetype: proto.String(info.Mimetype),
		}
	case "video":
		downloadable = &waE2E.VideoMessage{
			URL: proto.String(info.URL), DirectPath: proto.String(info.DirectPath),
			MediaKey: info.MediaKey, FileEncSHA256: info.FileEncSHA256,
			FileSHA256: info.FileSHA256, FileLength: proto.Uint64(info.FileLength),
			Mimetype: proto.String(info.Mimetype),
		}
	case "document":
		downloadable = &waE2E.DocumentMessage{
			URL: proto.String(info.URL), DirectPath: proto.String(info.DirectPath),
			MediaKey: info.MediaKey, FileEncSHA256: info.FileEncSHA256,
			FileSHA256: info.FileSHA256, FileLength: proto.Uint64(info.FileLength),
			Mimetype: proto.String(info.Mimetype), FileName: proto.String(info.FileName),
		}
	case "audio":
		downloadable = &waE2E.AudioMessage{
			URL: proto.String(info.URL), DirectPath: proto.String(info.DirectPath),
			MediaKey: info.MediaKey, FileEncSHA256: info.FileEncSHA256,
			FileSHA256: info.FileSHA256, FileLength: proto.Uint64(info.FileLength),
			Mimetype: proto.String(info.Mimetype),
		}
	case "sticker":
		downloadable = &waE2E.StickerMessage{
			URL: proto.String(info.URL), DirectPath: proto.String(info.DirectPath),
			MediaKey: info.MediaKey, FileEncSHA256: info.FileEncSHA256,
			FileSHA256: info.FileSHA256, FileLength: proto.Uint64(info.FileLength),
			Mimetype: proto.String(info.Mimetype),
		}
	default:
		return nil, fmt.Errorf("unsupported media type: %s", info.Type)
	}

	data, err := m.WAClient.Download(ctx, downloadable)
	if err != nil {
		return nil, fmt.Errorf("failed downloading media (may have expired on WhatsApp CDN): %w", err)
	}
	if int64(len(data)) > maxMediaBytes {
		return nil, fmt.Errorf("downloaded media exceeds 100 MB safety cap (%d bytes)", len(data))
	}

	if err := os.MkdirAll(targetDir, 0700); err != nil {
		return nil, fmt.Errorf("failed creating download directory: %w", err)
	}

	fileName := info.FileName
	if fileName == "" {
		ext := ".bin"
		if exts, _ := mime.ExtensionsByType(info.Mimetype); len(exts) > 0 {
			ext = exts[0]
		}
		fileName = sanitizeFileName(fmt.Sprintf("%s_%s%s", info.Type, msgID, ext))
	} else {
		fileName = sanitizeFileName(fmt.Sprintf("%s_%s", msgID, filepath.Base(fileName)))
	}

	outPath := filepath.Join(targetDir, fileName)
	if err := os.WriteFile(outPath, data, 0600); err != nil {
		return nil, fmt.Errorf("failed writing file: %w", err)
	}
	absOut, _ := filepath.Abs(outPath)

	return map[string]interface{}{
		"success":    true,
		"message_id": msgID,
		"type":       info.Type,
		"mimetype":   info.Mimetype,
		"size_bytes": len(data),
		"file_path":  absOut,
	}, nil
}

