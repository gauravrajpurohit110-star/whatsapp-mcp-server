package whatsapp

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	mcpStore "whatsapp-mcp/store"
)

type ClientManager struct {
	WAClient     *whatsmeow.Client
	Container    *sqlstore.Container
	DB           *sql.DB
	MsgStore     *mcpStore.MessageStore
	Connected    bool
	DBPath       string
	mu           sync.RWMutex
}

type SendResult struct {
	ID        string    `json:"id"`
	Recipient string    `json:"recipient"`
	Timestamp time.Time `json:"timestamp"`
	Status    string    `json:"status"`
}

type StatusInfo struct {
	Connected      bool    `json:"connected"`
	UserJID        string  `json:"user_jid,omitempty"`
	Phone          string  `json:"phone,omitempty"`
	DatabasePath   string  `json:"database_path"`
	DatabaseSizeMB float64 `json:"database_size_mb"`
	StoredMessages int     `json:"stored_messages"`
	UnreadMessages int     `json:"unread_messages"`
	ContactsCount  int     `json:"contacts_count"`
	Engine         string  `json:"engine"`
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
	if err == nil {
		_ = os.Chdir(filepath.Dir(absPath))
		dbPath = filepath.Base(absPath)
	}

	dsn := fmt.Sprintf("file:%s?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed opening sqlite database: %w", err)
	}
	db.SetMaxOpenConns(1)

	msgStore, err := mcpStore.NewMessageStore(db)
	if err != nil {
		return nil, fmt.Errorf("failed initializing message store: %w", err)
	}

	ctx := context.Background()
	logger := stderrLogger{mod: "WhatsApp"}
	container, err := sqlstore.New(ctx, "sqlite3", dsn, logger)
	if err != nil {
		return nil, fmt.Errorf("failed creating sqlstore: %w", err)
	}
	if err := container.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("failed upgrading sqlstore: %w", err)
	}

	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed getting device store: %w", err)
	}

	// Emulate Desktop Chrome Client; use on-demand per-chat history sync instead of full sync
	store.DeviceProps.Os = proto.String("Windows")
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()
	store.DeviceProps.RequireFullSync = proto.Bool(false)

	client := whatsmeow.NewClient(deviceStore, logger)

	mgr := &ClientManager{
		WAClient:  client,
		Container: container,
		DB:        db,
		MsgStore:  msgStore,
		DBPath:    dbPath,
	}

	client.AddEventHandler(mgr.handleEvent)

	// If device not paired yet
	if client.Store.ID == nil {
		if enableQR {
			qrChan, _ := client.GetQRChannel(context.Background())
			err = client.Connect()
			if err != nil {
				return nil, fmt.Errorf("failed connecting for QR: %w", err)
			}
			go func() {
				for evt := range qrChan {
					if evt.Event == "code" {
						fmt.Fprintln(os.Stderr, "\nScan this QR code in WhatsApp to link your account:")
						qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stderr)
						_ = qrcode.WriteFile(evt.Code, qrcode.Medium, 256, "whatsapp_qr.png")
						fmt.Fprintln(os.Stderr, "QR code also saved to whatsapp_qr.png")
					} else {
						fmt.Fprintf(os.Stderr, "QR Event: %s\n", evt.Event)
					}
				}
			}()
		} else {
			return nil, fmt.Errorf("whatsapp device is not paired. Run with --pair-qr flag first")
		}
	} else {
		if err := client.Connect(); err != nil {
			return nil, fmt.Errorf("failed connecting to whatsapp: %w", err)
		}
	}

	return mgr, nil
}

func (m *ClientManager) handleEvent(rawEvt interface{}) {
	switch evt := rawEvt.(type) {
	case *events.Connected:
		m.mu.Lock()
		m.Connected = true
		m.mu.Unlock()
		fmt.Fprintln(os.Stderr, "? WhatsApp connected successfully!")

	case *events.Disconnected:
		m.mu.Lock()
		m.Connected = false
		m.mu.Unlock()
		fmt.Fprintln(os.Stderr, "?? WhatsApp disconnected. Auto-reconnecting...")

	case *events.Message:
		text := extractMessageText(evt.Message)
		if text == "" {
			return
		}

		senderJID := evt.Info.Sender.ToNonAD().String()
		chatJID := evt.Info.Chat.ToNonAD().String()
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

		_ = m.MsgStore.SaveMessageWithMedia(record, extractMediaInfoJSON(evt.Message))

	case *events.HistorySync:
		m.handleHistorySync(evt)

	case *events.MarkChatAsRead:
		if evt.Action != nil && evt.Action.GetRead() {
			aliases := m.MsgStore.ResolveJIDAliases(evt.JID.ToNonAD().String())
			_ = m.MsgStore.MarkChatAsRead(aliases, evt.Timestamp.Unix())
		}

	case *events.Receipt:
		if evt.Type == types.ReceiptTypeRead || evt.Type == types.ReceiptTypeReadSelf {
			for _, id := range evt.MessageIDs {
				_ = m.MsgStore.MarkMessageRead(string(id))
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

		isGroup := strings.HasSuffix(chatJIDStr, "@g.us")
		chatName := conv.GetName()
		if chatName == "" {
			chatName = conv.GetDisplayName()
		}
		unreadCount := int(conv.GetUnreadCount())
		_ = m.MsgStore.UpsertChatMeta(chatJIDStr, chatName, unreadCount, isGroup)

		type histItem struct {
			rec   *mcpStore.MessageRecord
			media string
		}
		var records []histItem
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
			records = append(records, histItem{
				rec: &mcpStore.MessageRecord{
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
				media: extractMediaInfoJSON(webMsg.GetMessage()),
			})
		}

		// Sort newest first so we can mark the latest `unreadCount` incoming messages as unread
		sort.Slice(records, func(i, j int) bool {
			return records[i].rec.Timestamp.After(records[j].rec.Timestamp)
		})

		remainingUnread := unreadCount
		for _, item := range records {
			if remainingUnread > 0 && !item.rec.IsFromMe {
				item.rec.IsRead = false
				remainingUnread--
			}
			_ = m.MsgStore.SaveMessageWithMedia(item.rec, item.media)
		}
	}
}

func extractMessageText(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	if msg.Conversation != nil && *msg.Conversation != "" {
		return *msg.Conversation
	}
	if msg.ExtendedTextMessage != nil && msg.ExtendedTextMessage.Text != nil {
		return *msg.ExtendedTextMessage.Text
	}
	if msg.ImageMessage != nil {
		if msg.ImageMessage.Caption != nil && *msg.ImageMessage.Caption != "" {
			return "[Image] " + *msg.ImageMessage.Caption
		}
		return "[Image]"
	}
	if msg.VideoMessage != nil {
		if msg.VideoMessage.Caption != nil && *msg.VideoMessage.Caption != "" {
			return "[Video] " + *msg.VideoMessage.Caption
		}
		return "[Video]"
	}
	if msg.DocumentMessage != nil {
		name := msg.DocumentMessage.GetFileName()
		prefix := "[Document]"
		if name != "" {
			prefix = fmt.Sprintf("[Document: %s]", name)
		}
		if msg.DocumentMessage.Caption != nil && *msg.DocumentMessage.Caption != "" {
			return prefix + " " + *msg.DocumentMessage.Caption
		}
		return prefix
	}
	if msg.AudioMessage != nil {
		return "[Audio]"
	}
	if msg.StickerMessage != nil {
		return "[Sticker]"
	}
	if msg.ContactMessage != nil {
		return "[Contact: " + msg.ContactMessage.GetDisplayName() + "]"
	}
	if msg.LocationMessage != nil {
		return "[Location]"
	}
	return ""
}

func (m *ClientManager) ParseJID(target string) (types.JID, error) {
	clean := strings.TrimSpace(target)
	if strings.Contains(clean, "@g.us") || strings.Contains(clean, "@s.whatsapp.net") || strings.Contains(clean, "@lid") {
		return types.ParseJID(clean)
	}

	digits := config.NormalizePhone(clean)
	if len(digits) >= 10 {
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
		pattern := "%" + clean + "%"
		err = m.DB.QueryRow(
			`SELECT their_jid FROM whatsmeow_contacts
			 WHERE LOWER(full_name) LIKE LOWER(?) OR LOWER(push_name) LIKE LOWER(?)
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
	_ = m.MsgStore.SaveMessage(rec)

	return &SendResult{
		ID:        resp.ID,
		Recipient: targetJID.String(),
		Timestamp: resp.Timestamp,
		Status:    "delivered",
	}
}

func (m *ClientManager) ensureConnected() error {
	if m.WAClient == nil {
		return fmt.Errorf("whatsapp client not initialized")
	}
	if m.WAClient.IsConnected() {
		return nil
	}
	if err := m.WAClient.Connect(); err != nil {
		return fmt.Errorf("whatsapp disconnected and reconnect failed: %w", err)
	}
	return nil
}

func (m *ClientManager) SendMessage(recipient string, text string) (*SendResult, error) {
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := m.WAClient.SendMessage(ctx, targetJID, msg)
	if err != nil {
		return nil, fmt.Errorf("failed sending message: %w", err)
	}

	return m.recordAndBuildResult(targetJID, resp, text), nil
}

// SendDocument uploads a local file and sends it as a WhatsApp document message.
func (m *ClientManager) SendDocument(recipient string, filePath string, caption string) (*SendResult, error) {
	if err := m.ensureConnected(); err != nil {
		return nil, err
	}
	targetJID, err := m.ParseJID(recipient)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed reading file %s: %w", filePath, err)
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

	// Find 'data' chunk
	offset := 12
	var pcm []byte
	for offset+8 <= len(wavBytes) {
		chunkID := string(wavBytes[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(wavBytes[offset+4 : offset+8]))
		if chunkID == "data" {
			end := offset + 8 + chunkSize
			if end > len(wavBytes) {
				end = len(wavBytes)
			}
			pcm = wavBytes[offset+8 : end]
			break
		}
		if chunkSize <= 0 {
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

// SendVoiceMessage synthesizes expressive speech using Gradium Phonon (ptts.exe) with a custom voice
// and sends it as a native WhatsApp PTT voice message (.ogg Opus).
func (m *ClientManager) SendVoiceMessage(recipient string, text string, voice string, temperature float64, durationDelta float64, lang string) (*SendResult, error) {
	targetJID, err := m.ParseJID(recipient)
	if err != nil {
		return nil, err
	}

	pttsExe := resolveToolExe("PHONON_EXE", nil, "ptts.exe")
	if pttsExe == "" {
		return nil, fmt.Errorf("ptts.exe not found (set PHONON_EXE env var or add ptts.exe to PATH)")
	}

	ffmpegExe := resolveToolExe("FFMPEG_EXE", nil, "ffmpeg.exe")
	if ffmpegExe == "" {
		return nil, fmt.Errorf("ffmpeg.exe not found (set FFMPEG_EXE env var or add ffmpeg.exe to PATH)")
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

	if temperature <= 0 {
		temperature = 0.55
	}
	if temperature > 1.0 {
		temperature = 1.0
	}

	cleanLang := strings.ToLower(strings.TrimSpace(lang))
	if cleanLang == "" {
		cleanLang = "en"
	}
	modelID := "hf://gradium/phonon-31m-en"
	if cleanLang == "hi" {
		modelID = "hf://gradium/phonon-40m-hi"
	} else if cleanLang != "en" {
		modelID = "hf://gradium/phonon-40m-multilingual"
	}

	cleanText := strings.TrimSpace(text)
	cleanText = strings.ReplaceAll(cleanText, "\u2011", "-")
	cleanText = strings.ReplaceAll(cleanText, "\u2013", ", ")
	cleanText = strings.ReplaceAll(cleanText, "\u2014", ", ")
	cleanText = strings.ReplaceAll(cleanText, "\u2192", " to ")
	cleanText = strings.ReplaceAll(cleanText, "->", " to ")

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

	userJID := ""
	phone := ""
	if m.WAClient.Store.ID != nil {
		userJID = m.WAClient.Store.ID.ToNonAD().String()
		phone = m.WAClient.Store.ID.User
	}

	var dbSizeMB float64 = 0
	if fi, err := os.Stat(m.DBPath); err == nil {
		dbSizeMB = float64(fi.Size()) / (1024 * 1024)
	}

	contactsCount := 0
	_ = m.DB.QueryRow(`SELECT COUNT(*) FROM whatsmeow_contacts;`).Scan(&contactsCount)

	storedMsgs, _ := m.MsgStore.GetTotalMessagesCount()
	unreadMsgs, _ := m.MsgStore.GetTotalUnreadCount()

	return StatusInfo{
		Connected:      connected,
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
	if m.DB != nil {
		m.DB.Close()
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
	groups, err := m.WAClient.GetJoinedGroups(ctx)
	if err != nil {
		return nil, err
	}
	var res []GroupSummary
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
		found := false
		lowerTarget := strings.ToLower(strings.TrimSpace(target))
		for _, g := range groups {
			if strings.Contains(strings.ToLower(g.GroupName.Name), lowerTarget) || strings.EqualFold(g.GroupName.Name, target) {
				targetJID = g.JID
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("no joined group found matching '%s'", target)
		}
	}

	info, err := m.WAClient.GetGroupInfo(ctx, targetJID)
	if err != nil {
		return nil, fmt.Errorf("failed fetching group info: %w", err)
	}

	detail := &GroupDetail{
		JID:        info.JID.String(),
		Name:       info.GroupName.Name,
		Topic:      info.GroupTopic.Topic,
		TotalCount: len(info.Participants),
	}

	for _, p := range info.Participants {
		phone := p.JID.User
		pushName := p.DisplayName
		fullName := ""

		var dbPush, dbFull sql.NullString
		err := m.DB.QueryRowContext(ctx, "SELECT push_name, full_name FROM whatsmeow_contacts WHERE their_jid LIKE ?", "%"+phone+"%").Scan(&dbPush, &dbFull)
		if err == nil {
			if pushName == "" && dbPush.Valid {
				pushName = dbPush.String
			}
			if dbFull.Valid {
				fullName = dbFull.String
			}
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

func extractMediaInfoJSON(msg *waE2E.Message) string {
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

// RequestChatHistory triggers an on-demand history sync for a single chat using its oldest stored message as anchor.
func (m *ClientManager) RequestChatHistory(ctx context.Context, target string, count int) (map[string]interface{}, error) {
	if count <= 0 || count > 500 {
		count = 50
	}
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

	reqMsg := m.WAClient.BuildHistorySyncRequest(msgInfo, count)
	if _, err := m.WAClient.SendPeerMessage(ctx, reqMsg); err != nil {
		return nil, fmt.Errorf("failed sending on-demand history sync request: %w", err)
	}

	// Wait briefly for the phone to push the on-demand HistorySync batch
	time.Sleep(4 * time.Second)
	updated, _ := m.MsgStore.GetChatMessages(target, count, false)

	return map[string]interface{}{
		"success":        true,
		"chat_jid":       chatJID.String(),
		"anchor_msg_id":  oldest.ID,
		"anchor_time":    oldest.Timestamp,
		"requested":      count,
		"stored_preview": len(updated),
	}, nil
}

// DownloadMedia decrypts and saves an attached file/image/video/audio from a stored message.
func (m *ClientManager) DownloadMedia(ctx context.Context, msgID string, saveDir string) (map[string]interface{}, error) {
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

	if strings.TrimSpace(saveDir) == "" {
		saveDir = filepath.Join(filepath.Dir(m.DBPath), "downloads")
	}
	if err := os.MkdirAll(saveDir, 0755); err != nil {
		return nil, fmt.Errorf("failed creating download directory: %w", err)
	}

	fileName := info.FileName
	if fileName == "" {
		ext := ".bin"
		if exts, _ := mime.ExtensionsByType(info.Mimetype); len(exts) > 0 {
			ext = exts[0]
		}
		fileName = fmt.Sprintf("%s_%s%s", info.Type, msgID, ext)
	} else {
		fileName = fmt.Sprintf("%s_%s", msgID, filepath.Base(fileName))
	}

	outPath := filepath.Join(saveDir, fileName)
	if err := os.WriteFile(outPath, data, 0644); err != nil {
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

