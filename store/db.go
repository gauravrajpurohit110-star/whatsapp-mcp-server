package store

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type MessageRecord struct {
	ID         string    `json:"id"`
	ChatJID    string    `json:"chat_jid"`
	SenderJID  string    `json:"sender_jid"`
	SenderName string    `json:"sender_name"`
	Text       string    `json:"text"`
	Timestamp  time.Time `json:"timestamp"`
	IsFromMe   bool      `json:"is_from_me"`
	IsGroup    bool      `json:"is_group"`
	IsRead     bool      `json:"is_read"`
	HasMedia   bool      `json:"has_media"`
}

type MediaRecord struct {
	ID        string
	ChatJID   string
	MediaJSON string
}

type RecentChat struct {
	ChatJID       string    `json:"chat_jid"`
	ChatName      string    `json:"chat_name,omitempty"`
	LastSender    string    `json:"last_sender"`
	LastMessage   string    `json:"last_message"`
	LastTimestamp time.Time `json:"last_timestamp"`
	MessageCount  int       `json:"message_count"`
	UnreadCount   int       `json:"unread_count"`
	IsGroup       bool      `json:"is_group"`
}

type MessageStore struct {
	db *sql.DB
}

var storeNonDigits = regexp.MustCompile(`\D`)

func NewMessageStore(db *sql.DB) (*MessageStore, error) {
	s := &MessageStore{db: db}
	if err := s.initTables(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *MessageStore) initTables() error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS mcp_messages (
			id TEXT PRIMARY KEY,
			chat_jid TEXT NOT NULL,
			sender_jid TEXT NOT NULL,
			sender_name TEXT,
			text TEXT,
			timestamp INTEGER NOT NULL,
			is_from_me BOOLEAN NOT NULL,
			is_group BOOLEAN NOT NULL,
			is_read BOOLEAN NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE IF NOT EXISTS mcp_chat_meta (
			chat_jid TEXT PRIMARY KEY,
			chat_name TEXT,
			unread_count INTEGER NOT NULL DEFAULT 0,
			last_read_ts INTEGER NOT NULL DEFAULT 0,
			is_group BOOLEAN NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_chat_ts ON mcp_messages (chat_jid, timestamp DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_ts ON mcp_messages (timestamp DESC);`,
	}

	for _, q := range queries {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("failed executing init query: %w", err)
		}
	}

	// Safe migration for existing databases created before is_read / media_info were added
	_, err := s.db.Exec(`ALTER TABLE mcp_messages ADD COLUMN is_read BOOLEAN NOT NULL DEFAULT 0;`)
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return fmt.Errorf("failed migrating mcp_messages.is_read: %w", err)
	}
	_, err2 := s.db.Exec(`ALTER TABLE mcp_messages ADD COLUMN media_info TEXT NOT NULL DEFAULT '';`)
	if err2 != nil && !strings.Contains(strings.ToLower(err2.Error()), "duplicate column") {
		return fmt.Errorf("failed migrating mcp_messages.media_info: %w", err2)
	}

	_, _ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_mcp_chat_unread ON mcp_messages (chat_jid, is_read, timestamp DESC);`)
	return nil
}

func (s *MessageStore) SaveMessage(msg *MessageRecord) error {
	return s.SaveMessageWithMedia(msg, "")
}

func (s *MessageStore) SaveMessageWithMedia(msg *MessageRecord, mediaJSON string) error {
	query := `INSERT INTO mcp_messages (
		id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read, media_info
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		text = CASE WHEN excluded.text != '' THEN excluded.text ELSE mcp_messages.text END,
		sender_name = CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE mcp_messages.sender_name END,
		media_info = CASE WHEN excluded.media_info != '' THEN excluded.media_info ELSE mcp_messages.media_info END;`

	isRead := msg.IsRead || msg.IsFromMe
	_, err := s.db.Exec(query,
		msg.ID,
		msg.ChatJID,
		msg.SenderJID,
		msg.SenderName,
		msg.Text,
		msg.Timestamp.Unix(),
		msg.IsFromMe,
		msg.IsGroup,
		isRead,
		mediaJSON,
	)
	return err
}

func (s *MessageStore) GetOldestMessageForChat(aliases []string) (*MessageRecord, error) {
	if len(aliases) == 0 {
		return nil, sql.ErrNoRows
	}
	placeholders := strings.Repeat("?,", len(aliases))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]interface{}, 0, len(aliases))
	for _, a := range aliases {
		args = append(args, a)
	}
	query := fmt.Sprintf(`SELECT id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read, (media_info != '') as has_media
		FROM mcp_messages WHERE chat_jid IN (%s) ORDER BY timestamp ASC LIMIT 1;`, placeholders)
	var r MessageRecord
	var ts int64
	if err := s.db.QueryRow(query, args...).Scan(&r.ID, &r.ChatJID, &r.SenderJID, &r.SenderName, &r.Text, &ts, &r.IsFromMe, &r.IsGroup, &r.IsRead, &r.HasMedia); err != nil {
		return nil, err
	}
	r.Timestamp = time.Unix(ts, 0)
	return &r, nil
}

func (s *MessageStore) GetMediaInfo(msgID string) (*MediaRecord, error) {
	var rec MediaRecord
	err := s.db.QueryRow(`SELECT id, chat_jid, media_info FROM mcp_messages WHERE id = ?`, msgID).Scan(&rec.ID, &rec.ChatJID, &rec.MediaJSON)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *MessageStore) UpsertChatMeta(chatJID, chatName string, unreadCount int, isGroup bool) error {
	query := `INSERT INTO mcp_chat_meta (chat_jid, chat_name, unread_count, is_group)
	VALUES (?, ?, ?, ?)
	ON CONFLICT(chat_jid) DO UPDATE SET
		chat_name = CASE WHEN excluded.chat_name != '' THEN excluded.chat_name ELSE mcp_chat_meta.chat_name END,
		unread_count = excluded.unread_count,
		is_group = excluded.is_group;`
	_, err := s.db.Exec(query, chatJID, chatName, unreadCount, isGroup)
	return err
}

func (s *MessageStore) MarkChatAsRead(chatJIDs []string, upToTS int64) error {
	if len(chatJIDs) == 0 {
		return nil
	}
	placeholders := strings.Repeat("?,", len(chatJIDs))
	placeholders = placeholders[:len(placeholders)-1]

	args := make([]interface{}, 0, len(chatJIDs)+1)
	for _, j := range chatJIDs {
		args = append(args, j)
	}

	query := fmt.Sprintf(`UPDATE mcp_messages SET is_read = 1 WHERE chat_jid IN (%s) AND is_read = 0`, placeholders)
	if upToTS > 0 {
		query += " AND timestamp <= ?"
		args = append(args, upToTS)
	}
	if _, err := s.db.Exec(query, args...); err != nil {
		return err
	}

	metaArgs := make([]interface{}, 0, len(chatJIDs))
	for _, j := range chatJIDs {
		metaArgs = append(metaArgs, j)
	}
	metaQuery := fmt.Sprintf(`UPDATE mcp_chat_meta SET unread_count = 0 WHERE chat_jid IN (%s)`, placeholders)
	_, _ = s.db.Exec(metaQuery, metaArgs...)
	return nil
}

func (s *MessageStore) MarkMessageRead(msgID string) error {
	if msgID == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE mcp_messages SET is_read = 1 WHERE id = ?`, msgID)
	return err
}

// ResolveJIDAliases resolves a phone number, JID, @lid, or contact/group name to all known JID aliases.
func (s *MessageStore) ResolveJIDAliases(target string) []string {
	clean := strings.TrimSpace(target)
	if clean == "" {
		return nil
	}

	seen := make(map[string]bool)
	var aliases []string
	addAlias := func(j string) {
		j = strings.TrimSpace(j)
		if j != "" && !seen[j] {
			seen[j] = true
			aliases = append(aliases, j)
		}
	}

	addAlias(clean)

	// Normalize 10-digit phone number
	digits := storeNonDigits.ReplaceAllString(clean, "")
	if len(digits) == 10 {
		digits = "91" + digits
	}
	if len(digits) >= 10 && !strings.Contains(clean, "@g.us") {
		addAlias(digits + "@s.whatsapp.net")
	}

	// Resolve via whatsmeow_lid_map (lid <-> pn)
	userPart := strings.Split(clean, "@")[0]
	if digits != "" || userPart != "" {
		rows, err := s.db.Query(
			`SELECT lid, pn FROM whatsmeow_lid_map WHERE lid = ? OR pn = ? OR pn = ? OR lid = ?`,
			userPart, userPart, digits, digits,
		)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var lid, pn sql.NullString
				if err := rows.Scan(&lid, &pn); err == nil {
					if lid.Valid && lid.String != "" {
						addAlias(lid.String + "@lid")
					}
					if pn.Valid && pn.String != "" {
						addAlias(pn.String + "@s.whatsapp.net")
					}
				}
			}
		}
	}

	// If target looks like a contact or group name (not a JID), resolve from contacts and chat_meta
	if !strings.Contains(clean, "@") {
		pattern := "%" + clean + "%"
		cRows, err := s.db.Query(
			`SELECT their_jid FROM whatsmeow_contacts WHERE LOWER(full_name) LIKE LOWER(?) OR LOWER(push_name) LIKE LOWER(?) LIMIT 10`,
			pattern, pattern,
		)
		if err == nil {
			defer cRows.Close()
			for cRows.Next() {
				var jid string
				if err := cRows.Scan(&jid); err == nil && jid != "" {
					addAlias(jid)
					// Also resolve lid <-> pn for matched contact
					u := strings.Split(jid, "@")[0]
					var mapped string
					if err := s.db.QueryRow(`SELECT lid FROM whatsmeow_lid_map WHERE pn = ?`, u).Scan(&mapped); err == nil && mapped != "" {
						addAlias(mapped + "@lid")
					}
					if err := s.db.QueryRow(`SELECT pn FROM whatsmeow_lid_map WHERE lid = ?`, u).Scan(&mapped); err == nil && mapped != "" {
						addAlias(mapped + "@s.whatsapp.net")
					}
				}
			}
		}

		mRows, err := s.db.Query(
			`SELECT chat_jid FROM mcp_chat_meta WHERE LOWER(chat_name) LIKE LOWER(?) LIMIT 10`,
			pattern,
		)
		if err == nil {
			defer mRows.Close()
			for mRows.Next() {
				var jid string
				if err := mRows.Scan(&jid); err == nil {
					addAlias(jid)
				}
			}
		}
	}

	return aliases
}

func (s *MessageStore) GetChatMessages(target string, limit int, unreadOnly bool) ([]MessageRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}

	aliases := s.ResolveJIDAliases(target)
	if len(aliases) == 0 {
		return nil, nil
	}

	placeholders := strings.Repeat("?,", len(aliases))
	placeholders = placeholders[:len(placeholders)-1]

	args := make([]interface{}, 0, len(aliases)*2+2)
	for _, a := range aliases {
		args = append(args, a)
	}
	for _, a := range aliases {
		args = append(args, a)
	}

	unreadFilter := ""
	if unreadOnly {
		unreadFilter = " AND is_read = 0 AND is_from_me = 0"
	}

	query := fmt.Sprintf(`SELECT id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read, (media_info != '') as has_media
		FROM mcp_messages
		WHERE (chat_jid IN (%s) OR sender_jid IN (%s))%s
		ORDER BY timestamp DESC LIMIT ?;`, placeholders, placeholders, unreadFilter)
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []MessageRecord
	for rows.Next() {
		var r MessageRecord
		var ts int64
		if err := rows.Scan(&r.ID, &r.ChatJID, &r.SenderJID, &r.SenderName, &r.Text, &ts, &r.IsFromMe, &r.IsGroup, &r.IsRead, &r.HasMedia); err != nil {
			return nil, err
		}
		r.Timestamp = time.Unix(ts, 0)
		records = append(records, r)
	}
	return records, nil
}

func (s *MessageStore) GetUnreadMessages(limit int) ([]MessageRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	query := `SELECT id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read
		FROM mcp_messages
		WHERE is_read = 0 AND is_from_me = 0
		ORDER BY timestamp DESC LIMIT ?;`

	rows, err := s.db.Query(query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []MessageRecord
	for rows.Next() {
		var r MessageRecord
		var ts int64
		if err := rows.Scan(&r.ID, &r.ChatJID, &r.SenderJID, &r.SenderName, &r.Text, &ts, &r.IsFromMe, &r.IsGroup, &r.IsRead); err != nil {
			return nil, err
		}
		r.Timestamp = time.Unix(ts, 0)
		records = append(records, r)
	}
	return records, nil
}

func (s *MessageStore) SearchMessages(term string, limit int) ([]MessageRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	query := `SELECT id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read
		FROM mcp_messages 
		WHERE text LIKE ?
		ORDER BY timestamp DESC LIMIT ?;`

	rows, err := s.db.Query(query, "%"+term+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []MessageRecord
	for rows.Next() {
		var r MessageRecord
		var ts int64
		if err := rows.Scan(&r.ID, &r.ChatJID, &r.SenderJID, &r.SenderName, &r.Text, &ts, &r.IsFromMe, &r.IsGroup, &r.IsRead); err != nil {
			return nil, err
		}
		r.Timestamp = time.Unix(ts, 0)
		records = append(records, r)
	}
	return records, nil
}

func (s *MessageStore) GetRecentChats(limit int, unreadOnly bool) ([]RecentChat, error) {
	if limit <= 0 || limit > 50 {
		limit = 15
	}

	unreadWhere := ""
	if unreadOnly {
		unreadWhere = " AND (a.unread_cnt > 0 OR COALESCE(m.unread_count, 0) > 0)"
	}

	query := fmt.Sprintf(`WITH ranked AS (
			SELECT chat_jid, sender_name, text, timestamp, is_group,
				ROW_NUMBER() OVER (PARTITION BY chat_jid ORDER BY timestamp DESC) as rn
			FROM mcp_messages
		),
		agg AS (
			SELECT chat_jid,
				COUNT(*) as cnt,
				SUM(CASE WHEN is_read = 0 AND is_from_me = 0 THEN 1 ELSE 0 END) as unread_cnt
			FROM mcp_messages
			GROUP BY chat_jid
		)
		SELECT r.chat_jid,
			COALESCE(m.chat_name, '') as chat_name,
			r.sender_name,
			r.text,
			r.timestamp,
			a.cnt,
			CASE WHEN a.unread_cnt > COALESCE(m.unread_count, 0) THEN a.unread_cnt ELSE COALESCE(m.unread_count, 0) END as unread_count,
			r.is_group
		FROM ranked r
		JOIN agg a ON r.chat_jid = a.chat_jid
		LEFT JOIN mcp_chat_meta m ON r.chat_jid = m.chat_jid
		WHERE r.rn = 1%s
		ORDER BY r.timestamp DESC LIMIT ?;`, unreadWhere)

	rows, err := s.db.Query(query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []RecentChat
	for rows.Next() {
		var c RecentChat
		var ts int64
		if err := rows.Scan(&c.ChatJID, &c.ChatName, &c.LastSender, &c.LastMessage, &ts, &c.MessageCount, &c.UnreadCount, &c.IsGroup); err != nil {
			return nil, err
		}
		c.LastTimestamp = time.Unix(ts, 0)
		chats = append(chats, c)
	}
	return chats, nil
}

func (s *MessageStore) GetTotalMessagesCount() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mcp_messages;`).Scan(&count)
	return count, err
}

func (s *MessageStore) GetTotalUnreadCount() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mcp_messages WHERE is_read = 0 AND is_from_me = 0;`).Scan(&count)
	return count, err
}
