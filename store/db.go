package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"whatsapp-mcp/internal/util"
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

type BatchMessage struct {
	Record    *MessageRecord
	MediaJSON string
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

func escapeLike(s string) string {
	return util.EscapeLike(s)
}

func normalizeStorePhone(clean string) string {
	return util.NormalizePhone(clean)
}

func isStorePhoneLike(clean string) bool {
	return util.IsPhoneLike(clean)
}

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
			is_read BOOLEAN NOT NULL DEFAULT 0,
			media_info TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS mcp_chat_meta (
			chat_jid TEXT PRIMARY KEY,
			chat_name TEXT,
			unread_count INTEGER NOT NULL DEFAULT 0,
			last_read_ts INTEGER NOT NULL DEFAULT 0,
			is_group BOOLEAN NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE IF NOT EXISTS mcp_scheduled_messages (
			id TEXT PRIMARY KEY,
			recipient_jid TEXT NOT NULL,
			display_name TEXT NOT NULL DEFAULT '',
			message TEXT NOT NULL,
			send_at INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			error TEXT NOT NULL DEFAULT '',
			attempts INTEGER NOT NULL DEFAULT 0,
			next_attempt_at INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_sched_due ON mcp_scheduled_messages (status, send_at ASC);`,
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

	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_mcp_chat_unread ON mcp_messages (chat_jid, is_read, timestamp DESC);`); err != nil {
		return fmt.Errorf("failed creating idx_mcp_chat_unread: %w", err)
	}
	if _, err := s.db.Exec(`ALTER TABLE mcp_scheduled_messages ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return fmt.Errorf("failed migrating mcp_scheduled_messages.attempts: %w", err)
	}
	if _, err := s.db.Exec(`ALTER TABLE mcp_scheduled_messages ADD COLUMN next_attempt_at INTEGER NOT NULL DEFAULT 0;`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return fmt.Errorf("failed migrating mcp_scheduled_messages.next_attempt_at: %w", err)
	}
	return nil
}

const upsertMessageSQL = `INSERT INTO mcp_messages (
	id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read, media_info
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	text = CASE WHEN excluded.text != '' THEN excluded.text ELSE mcp_messages.text END,
	sender_name = CASE WHEN excluded.sender_name != '' THEN excluded.sender_name ELSE mcp_messages.sender_name END,
	media_info = CASE WHEN excluded.media_info != '' THEN excluded.media_info ELSE mcp_messages.media_info END;`

func (s *MessageStore) SaveMessage(msg *MessageRecord) error {
	return s.SaveMessageWithMedia(msg, "")
}

func (s *MessageStore) SaveMessageWithMedia(msg *MessageRecord, mediaJSON string) error {
	isRead := msg.IsRead || msg.IsFromMe
	_, err := s.db.Exec(upsertMessageSQL,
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

func (s *MessageStore) SaveMessagesBatch(items []BatchMessage) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(upsertMessageSQL)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()

	for _, item := range items {
		msg := item.Record
		if msg == nil {
			continue
		}
		isRead := msg.IsRead || msg.IsFromMe
		if _, err := stmt.Exec(
			msg.ID,
			msg.ChatJID,
			msg.SenderJID,
			msg.SenderName,
			msg.Text,
			msg.Timestamp.Unix(),
			msg.IsFromMe,
			msg.IsGroup,
			isRead,
			item.MediaJSON,
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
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

func (s *MessageStore) lookupLIDMappings(identifiers ...string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, raw := range identifiers {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if idx := strings.Index(id, "@"); idx != -1 {
			id = id[:idx]
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		rows, err := s.db.Query(
			`SELECT lid, pn FROM whatsmeow_lid_map WHERE lid = ? OR pn = ?`,
			id, id,
		)
		if err != nil {
			continue
		}
		var pairs [][2]string
		for rows.Next() {
			var lid, pn sql.NullString
			if err := rows.Scan(&lid, &pn); err == nil {
				pairs = append(pairs, [2]string{lid.String, pn.String})
			}
		}
		_ = rows.Close()

		for _, p := range pairs {
			if p[0] != "" {
				out = append(out, p[0]+"@lid")
			}
			if p[1] != "" {
				out = append(out, p[1]+"@s.whatsapp.net")
			}
		}
	}
	return out
}

// ResolveJIDAliases resolves a phone number, JID, @lid, or contact/group name to all known JID aliases.
// Safe for SetMaxOpenConns(1): never issues nested queries while sql.Rows is open.
func (s *MessageStore) ResolveJIDAliases(target string) []string {
	clean := util.StripADDevice(target)
	if clean == "" {
		return nil
	}

	seen := make(map[string]bool)
	var aliases []string
	addAlias := func(j string) {
		j = util.StripADDevice(j)
		if j != "" && !seen[j] {
			seen[j] = true
			aliases = append(aliases, j)
		}
	}

	addAlias(clean)

	// Normalize numeric phone targets only (never turn @g.us / @lid / names into phone numbers)
	var digits string
	if isStorePhoneLike(clean) {
		digits = normalizeStorePhone(clean)
		if len(digits) >= 7 {
			addAlias(digits + "@s.whatsapp.net")
		}
	} else if strings.HasSuffix(strings.ToLower(clean), "@s.whatsapp.net") {
		userPart := util.StripADDevice(strings.Split(clean, "@")[0])
		digits = normalizeStorePhone(userPart)
		if len(digits) >= 7 {
			addAlias(digits + "@s.whatsapp.net")
		}
	}

	// Resolve via whatsmeow_lid_map (lid <-> pn)
	userPart := strings.Split(clean, "@")[0]
	for _, mapped := range s.lookupLIDMappings(userPart, digits) {
		addAlias(mapped)
	}

	// If target looks like a contact or group name (not a JID and not a phone number),
	// prefer exact case-insensitive matches first before falling back to escaped substring LIKE.
	if !strings.Contains(clean, "@") && !isStorePhoneLike(clean) {
		exactJIDs := s.queryNameMatches(clean, true)
		matchedJIDs := exactJIDs
		if len(matchedJIDs) == 0 && len([]rune(clean)) >= 2 {
			matchedJIDs = s.queryNameMatches(clean, false)
		}

		for _, jid := range matchedJIDs {
			addAlias(jid)
		}
		// Close previous rows completely before querying whatsmeow_lid_map
		if len(matchedJIDs) > 0 {
			for _, mapped := range s.lookupLIDMappings(matchedJIDs...) {
				addAlias(mapped)
			}
		}
	}

	return aliases
}

// LookupDisplayName returns the human-readable contact or group name for a JID if known locally.
func (s *MessageStore) LookupDisplayName(jid string) string {
	clean := strings.TrimSpace(jid)
	if clean == "" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(clean), "@g.us") {
		var name sql.NullString
		if err := s.db.QueryRow(`SELECT chat_name FROM mcp_chat_meta WHERE chat_jid = ?`, clean).Scan(&name); err == nil && strings.TrimSpace(name.String) != "" {
			return strings.TrimSpace(name.String)
		}
		return ""
	}

	aliases := s.lookupLIDMappings(clean)
	candidates := append([]string{clean}, aliases...)
	for _, c := range candidates {
		var full, push, first sql.NullString
		err := s.db.QueryRow(
			`SELECT full_name, push_name, first_name FROM whatsmeow_contacts WHERE their_jid = ? LIMIT 1`,
			c,
		).Scan(&full, &push, &first)
		if err == nil {
			for _, v := range []sql.NullString{full, push, first} {
				if v.Valid && strings.TrimSpace(v.String) != "" {
					return strings.TrimSpace(v.String)
				}
			}
		}
	}
	return ""
}

// ResolvePermissionTargets returns exact/canonical JIDs for guardrail checks.
// Returns matched JIDs without letting substring group matches shadow exact private contacts.
func (s *MessageStore) ResolvePermissionTargets(target string) []string {
	clean := strings.TrimSpace(target)
	if clean == "" {
		return nil
	}

	// Direct JID or phone number: resolve lid <-> pn directly
	clean = util.StripADDevice(clean)
	if strings.Contains(clean, "@") || isStorePhoneLike(clean) {
		return s.ResolveJIDAliases(clean)
	}

	// Name target: exact match takes strict precedence over partial match
	exact := s.queryNameMatches(clean, true)
	var base []string
	if len(exact) > 0 {
		base = exact
	} else if len([]rune(clean)) >= 2 {
		base = s.queryNameMatches(clean, false)
	}

	if len(base) == 0 {
		return []string{clean}
	}

	seen := make(map[string]bool)
	var out []string
	add := func(j string) {
		j = strings.TrimSpace(j)
		if j != "" && !seen[j] {
			seen[j] = true
			out = append(out, j)
		}
	}
	for _, j := range base {
		add(j)
	}
	for _, mapped := range s.lookupLIDMappings(base...) {
		add(mapped)
	}
	return out
}

func (s *MessageStore) queryNameMatches(clean string, exact bool) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(j string) {
		j = strings.TrimSpace(j)
		if j != "" && !seen[j] {
			seen[j] = true
			out = append(out, j)
		}
	}

	var cRows *sql.Rows
	var err error
	if exact {
		cRows, err = s.db.Query(
			`SELECT their_jid FROM whatsmeow_contacts
			 WHERE LOWER(full_name) = LOWER(?) OR LOWER(push_name) = LOWER(?)
			 LIMIT 20`,
			clean, clean,
		)
	} else {
		pattern := "%" + escapeLike(clean) + "%"
		cRows, err = s.db.Query(
			`SELECT their_jid FROM whatsmeow_contacts
			 WHERE LOWER(full_name) LIKE LOWER(?) ESCAPE '\' OR LOWER(push_name) LIKE LOWER(?) ESCAPE '\'
			 LIMIT 10`,
			pattern, pattern,
		)
	}
	if err == nil {
		for cRows.Next() {
			var jid string
			if scanErr := cRows.Scan(&jid); scanErr == nil {
				add(jid)
			}
		}
		_ = cRows.Close()
	}

	var mRows *sql.Rows
	if exact {
		mRows, err = s.db.Query(
			`SELECT chat_jid FROM mcp_chat_meta WHERE LOWER(chat_name) = LOWER(?) LIMIT 20`,
			clean,
		)
	} else {
		pattern := "%" + escapeLike(clean) + "%"
		mRows, err = s.db.Query(
			`SELECT chat_jid FROM mcp_chat_meta WHERE LOWER(chat_name) LIKE LOWER(?) ESCAPE '\' LIMIT 10`,
			pattern,
		)
	}
	if err == nil {
		for mRows.Next() {
			var jid string
			if scanErr := mRows.Scan(&jid); scanErr == nil {
				add(jid)
			}
		}
		_ = mRows.Close()
	}

	return out
}

func (s *MessageStore) GetChatMessages(target string, limit int, unreadOnly bool) ([]MessageRecord, error) {
	limit = util.ClampLimit(limit, 20, 200)

	aliases := s.ResolveJIDAliases(target)
	records := make([]MessageRecord, 0)
	if len(aliases) == 0 {
		return records, nil
	}

	placeholders := strings.Repeat("?,", len(aliases))
	placeholders = placeholders[:len(placeholders)-1]

	args := make([]interface{}, 0, len(aliases)*2+1)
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

	// Only match sender_jid for 1-on-1 chats so querying a contact does not pull their messages from unrelated groups,
	// and exclude status@broadcast / @newsletter on legacy databases.
	query := fmt.Sprintf(`SELECT id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read, (media_info != '') as has_media
		FROM mcp_messages
		WHERE (chat_jid IN (%s) OR (is_group = 0 AND sender_jid IN (%s)))
			AND chat_jid != 'status@broadcast'
			AND chat_jid NOT LIKE '%%@newsletter'%s
		ORDER BY timestamp DESC LIMIT ?;`, placeholders, placeholders, unreadFilter)
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var r MessageRecord
		var ts int64
		if err := rows.Scan(&r.ID, &r.ChatJID, &r.SenderJID, &r.SenderName, &r.Text, &ts, &r.IsFromMe, &r.IsGroup, &r.IsRead, &r.HasMedia); err != nil {
			return nil, err
		}
		r.Timestamp = time.Unix(ts, 0)
		records = append(records, r)
	}
	return records, rows.Err()
}

func (s *MessageStore) GetUnreadMessages(limit int) ([]MessageRecord, error) {
	return s.GetUnreadMessagesFiltered(limit, nil)
}

// GetUnreadMessagesFiltered scans unread messages in pages (excluding status@broadcast and @newsletter)
// and collects up to `limit` rows that pass allowFn, preventing post-LIMIT empty results.
func (s *MessageStore) GetUnreadMessagesFiltered(limit int, allowFn func(chatJID string) bool) ([]MessageRecord, error) {
	limit = util.ClampLimit(limit, 50, 200)

	records := make([]MessageRecord, 0)
	const batchSize = 200
	const maxScan = 5000

	for offset := 0; offset < maxScan && len(records) < limit; offset += batchSize {
		query := `SELECT id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read, (media_info != '') as has_media
			FROM mcp_messages
			WHERE is_read = 0 AND is_from_me = 0
				AND chat_jid != 'status@broadcast'
				AND chat_jid NOT LIKE '%@newsletter'
			ORDER BY timestamp DESC LIMIT ? OFFSET ?;`

		rows, err := s.db.Query(query, batchSize, offset)
		if err != nil {
			return nil, err
		}

		var batch []MessageRecord
		for rows.Next() {
			var r MessageRecord
			var ts int64
			if err := rows.Scan(&r.ID, &r.ChatJID, &r.SenderJID, &r.SenderName, &r.Text, &ts, &r.IsFromMe, &r.IsGroup, &r.IsRead, &r.HasMedia); err != nil {
				_ = rows.Close()
				return nil, err
			}
			r.Timestamp = time.Unix(ts, 0)
			batch = append(batch, r)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
		if len(batch) == 0 {
			break
		}

		for _, r := range batch {
			if allowFn == nil || allowFn(r.ChatJID) {
				records = append(records, r)
				if len(records) >= limit {
					break
				}
			}
		}
		if len(batch) < batchSize {
			break
		}
	}

	return records, nil
}

func (s *MessageStore) SearchMessages(term string, limit int) ([]MessageRecord, error) {
	return s.SearchMessagesFiltered(term, limit, nil)
}

// SearchMessagesFiltered searches message text safely (escaping LIKE wildcards, excluding status@broadcast/@newsletter)
// and collects up to `limit` rows passing allowFn.
func (s *MessageStore) SearchMessagesFiltered(term string, limit int, allowFn func(chatJID string) bool) ([]MessageRecord, error) {
	limit = util.ClampLimit(limit, 20, 100)

	records := make([]MessageRecord, 0)
	pattern := "%" + escapeLike(term) + "%"
	const batchSize = 200
	const maxScan = 5000

	for offset := 0; offset < maxScan && len(records) < limit; offset += batchSize {
		query := `SELECT id, chat_jid, sender_jid, sender_name, text, timestamp, is_from_me, is_group, is_read, (media_info != '') as has_media
			FROM mcp_messages
			WHERE text LIKE ? ESCAPE '\'
				AND chat_jid != 'status@broadcast'
				AND chat_jid NOT LIKE '%@newsletter'
			ORDER BY timestamp DESC LIMIT ? OFFSET ?;`

		rows, err := s.db.Query(query, pattern, batchSize, offset)
		if err != nil {
			return nil, err
		}

		var batch []MessageRecord
		for rows.Next() {
			var r MessageRecord
			var ts int64
			if err := rows.Scan(&r.ID, &r.ChatJID, &r.SenderJID, &r.SenderName, &r.Text, &ts, &r.IsFromMe, &r.IsGroup, &r.IsRead, &r.HasMedia); err != nil {
				_ = rows.Close()
				return nil, err
			}
			r.Timestamp = time.Unix(ts, 0)
			batch = append(batch, r)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
		if len(batch) == 0 {
			break
		}

		for _, r := range batch {
			if allowFn == nil || allowFn(r.ChatJID) {
				records = append(records, r)
				if len(records) >= limit {
					break
				}
			}
		}
		if len(batch) < batchSize {
			break
		}
	}

	return records, nil
}

func (s *MessageStore) GetRecentChats(limit int, unreadOnly bool) ([]RecentChat, error) {
	limit = util.ClampLimit(limit, 15, 50)

	unreadWhere := ""
	if unreadOnly {
		unreadWhere = " AND (a.unread_cnt > 0 OR COALESCE(m.unread_count, 0) > 0)"
	}

	query := fmt.Sprintf(`WITH filtered AS (
			SELECT chat_jid, sender_name, text, timestamp, is_group, is_read, is_from_me
			FROM mcp_messages
			WHERE chat_jid != 'status@broadcast'
				AND chat_jid NOT LIKE '%%@newsletter'
		),
		ranked AS (
			SELECT chat_jid, sender_name, text, timestamp, is_group,
				ROW_NUMBER() OVER (PARTITION BY chat_jid ORDER BY timestamp DESC) as rn
			FROM filtered
		),
		agg AS (
			SELECT chat_jid,
				COUNT(*) as cnt,
				SUM(CASE WHEN is_read = 0 AND is_from_me = 0 THEN 1 ELSE 0 END) as unread_cnt
			FROM filtered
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

	chats := make([]RecentChat, 0)
	for rows.Next() {
		var c RecentChat
		var ts int64
		if err := rows.Scan(&c.ChatJID, &c.ChatName, &c.LastSender, &c.LastMessage, &ts, &c.MessageCount, &c.UnreadCount, &c.IsGroup); err != nil {
			return nil, err
		}
		c.LastTimestamp = time.Unix(ts, 0)
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

func (s *MessageStore) GetTotalMessagesCount() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mcp_messages WHERE chat_jid != 'status@broadcast' AND chat_jid NOT LIKE '%@newsletter';`).Scan(&count)
	return count, err
}

func (s *MessageStore) GetTotalUnreadCount() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mcp_messages WHERE is_read = 0 AND is_from_me = 0 AND chat_jid != 'status@broadcast' AND chat_jid NOT LIKE '%@newsletter';`).Scan(&count)
	return count, err
}

// ScheduledMessage represents a persisted outgoing message scheduled for future delivery.
type ScheduledMessage struct {
	ID            string    `json:"id"`
	RecipientJID  string    `json:"recipient_jid"`
	DisplayName   string    `json:"display_name,omitempty"`
	Message       string    `json:"message"`
	SendAt        time.Time `json:"send_at"`
	Status        string    `json:"status"` // pending, sending, sent, cancelled, expired, failed
	Error         string    `json:"error,omitempty"`
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"next_attempt_at,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

func (s *MessageStore) AddScheduledMessage(rec *ScheduledMessage) error {
	_, err := s.db.Exec(
		`INSERT INTO mcp_scheduled_messages (id, recipient_jid, display_name, message, send_at, status, error, attempts, next_attempt_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID,
		rec.RecipientJID,
		rec.DisplayName,
		rec.Message,
		rec.SendAt.Unix(),
		rec.Status,
		rec.Error,
		rec.Attempts,
		0,
		rec.CreatedAt.Unix(),
	)
	return err
}

func (s *MessageStore) ListScheduledMessages(statusFilter string, limit int) ([]ScheduledMessage, error) {
	limit = util.ClampLimit(limit, 25, 100)
	sf := strings.ToLower(strings.TrimSpace(statusFilter))
	var rows *sql.Rows
	var err error
	if sf == "" || sf == "all" {
		rows, err = s.db.Query(
			`SELECT id, recipient_jid, display_name, message, send_at, status, error, attempts, next_attempt_at, created_at
			 FROM mcp_scheduled_messages ORDER BY send_at ASC LIMIT ?`,
			limit,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT id, recipient_jid, display_name, message, send_at, status, error, attempts, next_attempt_at, created_at
			 FROM mcp_scheduled_messages WHERE status = ? ORDER BY send_at ASC LIMIT ?`,
			sf, limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ScheduledMessage, 0)
	for rows.Next() {
		var r ScheduledMessage
		var sendAt, nextAttempt, createdAt int64
		if err := rows.Scan(&r.ID, &r.RecipientJID, &r.DisplayName, &r.Message, &sendAt, &r.Status, &r.Error, &r.Attempts, &nextAttempt, &createdAt); err != nil {
			return nil, err
		}
		r.SendAt = time.Unix(sendAt, 0)
		if nextAttempt > 0 {
			r.NextAttemptAt = time.Unix(nextAttempt, 0)
		}
		r.CreatedAt = time.Unix(createdAt, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *MessageStore) CancelScheduledMessage(id string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE mcp_scheduled_messages SET status = 'cancelled' WHERE id = ? AND status = 'pending'`,
		strings.TrimSpace(id),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *MessageStore) GetDueScheduledMessages(nowUnix int64) ([]ScheduledMessage, error) {
	rows, err := s.db.Query(
		`SELECT id, recipient_jid, display_name, message, send_at, status, error, attempts, next_attempt_at, created_at
		 FROM mcp_scheduled_messages
		 WHERE status = 'pending' AND send_at <= ? AND (next_attempt_at = 0 OR next_attempt_at <= ?)
		 ORDER BY send_at ASC LIMIT 20`,
		nowUnix, nowUnix,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ScheduledMessage, 0)
	for rows.Next() {
		var r ScheduledMessage
		var sendAt, nextAttempt, createdAt int64
		if err := rows.Scan(&r.ID, &r.RecipientJID, &r.DisplayName, &r.Message, &sendAt, &r.Status, &r.Error, &r.Attempts, &nextAttempt, &createdAt); err != nil {
			return nil, err
		}
		r.SendAt = time.Unix(sendAt, 0)
		if nextAttempt > 0 {
			r.NextAttemptAt = time.Unix(nextAttempt, 0)
		}
		r.CreatedAt = time.Unix(createdAt, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecoverInterruptedScheduledMessages marks any rows stuck in 'sending' from a previous unclean shutdown
// as 'failed' rather than risking duplicate sends.
func (s *MessageStore) RecoverInterruptedScheduledMessages() (int64, error) {
	res, err := s.db.Exec(
		`UPDATE mcp_scheduled_messages
		 SET status = 'failed', error = 'interrupted during previous shutdown'
		 WHERE status = 'sending'`,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ClaimDueScheduledMessages expires overly stale pending rows (older than maxLatenessSec)
// and atomically claims due rows into 'sending' status inside a transaction.
func (s *MessageStore) ClaimDueScheduledMessages(nowUnix, maxLatenessSec int64) ([]ScheduledMessage, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if maxLatenessSec > 0 {
		cutoff := nowUnix - maxLatenessSec
		if _, err := tx.Exec(
			`UPDATE mcp_scheduled_messages
			 SET status = 'expired', error = 'missed delivery window'
			 WHERE status = 'pending' AND send_at < ?`,
			cutoff,
		); err != nil {
			return nil, err
		}
	}

	rows, err := tx.Query(
		`SELECT id, recipient_jid, display_name, message, send_at, status, error, attempts, next_attempt_at, created_at
		 FROM mcp_scheduled_messages
		 WHERE status = 'pending' AND send_at <= ? AND (next_attempt_at = 0 OR next_attempt_at <= ?)
		 ORDER BY send_at ASC LIMIT 20`,
		nowUnix, nowUnix,
	)
	if err != nil {
		return nil, err
	}
	var candidates []ScheduledMessage
	for rows.Next() {
		var r ScheduledMessage
		var sendAt, nextAttempt, createdAt int64
		if err := rows.Scan(&r.ID, &r.RecipientJID, &r.DisplayName, &r.Message, &sendAt, &r.Status, &r.Error, &r.Attempts, &nextAttempt, &createdAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		r.SendAt = time.Unix(sendAt, 0)
		if nextAttempt > 0 {
			r.NextAttemptAt = time.Unix(nextAttempt, 0)
		}
		r.CreatedAt = time.Unix(createdAt, 0)
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	claimed := make([]ScheduledMessage, 0, len(candidates))
	for _, r := range candidates {
		res, err := tx.Exec(
			`UPDATE mcp_scheduled_messages
			 SET status = 'sending', attempts = attempts + 1
			 WHERE id = ? AND status = 'pending'`,
			r.ID,
		)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			r.Status = "sending"
			r.Attempts++
			claimed = append(claimed, r)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

// MarkScheduledMessageSent transitions a claimed message to 'sent'.
func (s *MessageStore) MarkScheduledMessageSent(id string) error {
	_, err := s.db.Exec(
		`UPDATE mcp_scheduled_messages SET status = 'sent', error = '', next_attempt_at = 0 WHERE id = ?`,
		id,
	)
	return err
}

// RescheduleOrFailScheduledMessage retries transient errors up to maxAttempts with backoff,
// or marks the row 'failed' permanently once attempts are exhausted.
func (s *MessageStore) RescheduleOrFailScheduledMessage(id string, currentAttempts, maxAttempts int, backoffSec, nowUnix int64, errMsg string) (bool, error) {
	if maxAttempts > 0 && currentAttempts < maxAttempts {
		nextAt := nowUnix + backoffSec
		_, err := s.db.Exec(
			`UPDATE mcp_scheduled_messages
			 SET status = 'pending', error = ?, next_attempt_at = ?
			 WHERE id = ? AND status = 'sending'`,
			errMsg, nextAt, id,
		)
		return true, err
	}
	_, err := s.db.Exec(
		`UPDATE mcp_scheduled_messages
		 SET status = 'failed', error = ?, next_attempt_at = 0
		 WHERE id = ?`,
		errMsg, id,
	)
	return false, err
}

func (s *MessageStore) UpdateScheduledMessageStatus(id, status, errMsg string) error {
	_, err := s.db.Exec(
		`UPDATE mcp_scheduled_messages SET status = ?, error = ? WHERE id = ?`,
		status, errMsg, id,
	)
	return err
}
