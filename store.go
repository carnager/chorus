package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// MsgStore keeps unified chats, messages, contacts, groups, MAM cursors, link
// previews, drafts, settings, and plugin state across WhatsApp, Signal, and XMPP.
// All chat IDs are protocol-prefixed ("wa:...", "sig:...", "xmpp:...").
type MsgStore struct {
	db *sql.DB
	mu sync.Mutex
}

type Chat struct {
	JID         string
	Name        string
	LastTS      int64
	LastText    string
	LastFromMe  bool
	LastKind    string
	Unread      int
	Pinned      bool
	Archived    bool
	MutedUntil  int64  // unix seconds; -1 = forever; 0 = not muted
	ExpireTimer uint32 // Signal disappearing messages timer in seconds
	Encrypted   bool   // XMPP OMEMO default-on flag
}

func (c Chat) Muted(now int64) bool { return c.MutedUntil < 0 || c.MutedUntil > now }
func (c Chat) Proto() string        { p, _ := splitChatID(c.JID); return p }

// AttachmentMeta stores protocol-neutral attachment metadata in messages.meta.
type AttachmentMeta struct {
	// Signal CDN fields
	CDNNumber     uint32 `json:"cdn_number,omitempty"`
	CDNID         uint64 `json:"cdn_id,omitempty"`
	CDNKey        string `json:"cdn_key,omitempty"`
	Key           []byte `json:"key,omitempty"`
	Digest        []byte `json:"digest,omitempty"`
	PlaintextHash []byte `json:"plaintext_hash,omitempty"`
	PackID        []byte `json:"pack_id,omitempty"`
	PackKey       []byte `json:"pack_key,omitempty"`
	StickerID     uint32 `json:"sticker_id,omitempty"`
	// XMPP HTTP Upload / AESGCM fields
	URL       string `json:"url,omitempty"`
	Hash      string `json:"hash,omitempty"`
	Encrypted bool   `json:"encrypted,omitempty"`
	// Shared fields
	Size        uint64  `json:"size,omitempty"`
	Mime        string  `json:"mime,omitempty"`
	FileName    string  `json:"file_name,omitempty"`
	Width       uint32  `json:"width,omitempty"`
	Height      uint32  `json:"height,omitempty"`
	DurationSec float32 `json:"duration_sec,omitempty"`
	BlurHash    string  `json:"blur_hash,omitempty"`
	VoiceNote   bool    `json:"voice_note,omitempty"`
	ViewOnce    bool    `json:"view_once,omitempty"`
	Consumed    bool    `json:"consumed,omitempty"`
}

// BodyRangeMeta stores Signal UTF-16 formatting and mention ranges.
type BodyRangeMeta struct {
	Start      uint32 `json:"start"`
	Length     uint32 `json:"length"`
	Style      string `json:"style,omitempty"`
	MentionACI string `json:"mention_aci,omitempty"`
}

// LinkPreviewMeta stores a sender-attached or imported link preview.
type LinkPreviewMeta struct {
	URL       string          `json:"url,omitempty"`
	Title     string          `json:"title,omitempty"`
	Desc      string          `json:"desc,omitempty"`
	Image     *AttachmentMeta `json:"image,omitempty"`
	ImagePath string          `json:"image_path,omitempty"`
}

// QuoteMeta stores reply/quote metadata.
type QuoteMeta struct {
	TargetID  string          `json:"target_id,omitempty"`
	TargetTS  uint64          `json:"target_ts,omitempty"`
	AuthorACI string          `json:"author_aci,omitempty"`
	AuthorJID string          `json:"author_jid,omitempty"`
	Text      string          `json:"text,omitempty"`
	Thumb     *AttachmentMeta `json:"thumb,omitempty"`
	ThumbPath string          `json:"thumb_path,omitempty"`
	Video     bool            `json:"video,omitempty"`
}

// MsgMeta is JSON-serialized into messages.meta.
type MsgMeta struct {
	Attachment *AttachmentMeta  `json:"attachment,omitempty"`
	Preview    *LinkPreviewMeta `json:"preview,omitempty"`
	BodyRanges []BodyRangeMeta  `json:"body_ranges,omitempty"`
	Quote      *QuoteMeta       `json:"quote,omitempty"`
	EditedAt   int64            `json:"edited_at,omitempty"`
	Encrypted  bool             `json:"encrypted,omitempty"`
}

type Msg struct {
	ID          string
	StanzaID    string // XMPP server-assigned XEP-0359 stanza-id
	Chat        string
	SentTS      uint64 // ms timestamp (Signal sent_ts / XMPP sub-second order)
	Sender      string
	SenderName  string
	FromMe      bool
	TS          int64 // unix seconds
	Text        string
	Kind        string // "", image, video, audio, voice, document, sticker, viewonce
	Media       string // local file path
	Status      int    // own messages: 0 sent, 1 delivered, 2 read
	Raw         []byte // WhatsApp waE2E.Message protobuf blob
	Meta        MsgMeta
	QuoteID     string
	QuoteSender string
	QuoteText   string
	Reactions   map[string]string
	Edited      bool
	Deleted     bool
	Forwarded   bool
	ExpireTimer uint32
	ExpiresAt   int64
}

type StoredContact struct {
	ID           string // protocol-prefixed key (or raw in ScopedStore)
	ACI          string
	PNI          string
	Phone        string
	Username     string
	Name         string
	ProfileName  string
	Nick         string
	About        string
	Subscription string
	AvatarPath   string
	AvatarHash   string
	Verified     int
	UpdatedAt    int64
}

type StoredGroupMember struct {
	ACI  string `json:"aci"`
	Role string `json:"role,omitempty"`
}

type StoredGroup struct {
	ID          string
	MasterKey   string
	Title       string
	Description string
	AvatarPath  string
	Members     []StoredGroupMember
	ExpireTimer uint32
	Revision    uint32
	UpdatedAt   int64
}

type MAMState struct {
	Chat   string
	LastID string
	LastTS int64
}

const (
	StatusSent = iota
	StatusDelivered
	StatusRead
)

func bareJID(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}

func isValidJID(s string) bool {
	s = bareJID(s)
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	return strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

func aciChatID(aci string) string {
	if aci == "" {
		return ""
	}
	if strings.HasPrefix(aci, "aci:") {
		return aci
	}
	return "aci:" + strings.ToLower(aci)
}

func groupChatID(gid string) string {
	if gid == "" {
		return ""
	}
	if strings.HasPrefix(gid, "group:") {
		return gid
	}
	return "group:" + gid
}

func signalMsgID(sentTS uint64, authorACI string) string {
	return fmt.Sprintf("%d_%s", sentTS, strings.ToLower(strings.TrimPrefix(authorACI, "aci:")))
}

func OpenMsgStore(path string) (*MsgStore, error) {
	db, err := sql.Open("sqlite3", "file:"+path+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS chats (
	jid          TEXT PRIMARY KEY,
	name         TEXT NOT NULL DEFAULT '',
	last_ts      INTEGER NOT NULL DEFAULT 0,
	unread       INTEGER NOT NULL DEFAULT 0,
	pinned       INTEGER NOT NULL DEFAULT 0,
	archived     INTEGER NOT NULL DEFAULT 0,
	muted_until  INTEGER NOT NULL DEFAULT 0,
	expire_timer INTEGER NOT NULL DEFAULT 0,
	encrypted    INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS messages (
	chat         TEXT NOT NULL,
	id           TEXT NOT NULL,
	stanza_id    TEXT NOT NULL DEFAULT '',
	sent_ts      INTEGER NOT NULL DEFAULT 0,
	sender       TEXT NOT NULL DEFAULT '',
	sender_name  TEXT NOT NULL DEFAULT '',
	from_me      INTEGER NOT NULL DEFAULT 0,
	ts           INTEGER NOT NULL,
	text         TEXT NOT NULL DEFAULT '',
	kind         TEXT NOT NULL DEFAULT '',
	media        TEXT NOT NULL DEFAULT '',
	status       INTEGER NOT NULL DEFAULT 0,
	read         INTEGER NOT NULL DEFAULT 0,
	raw          BLOB,
	meta         TEXT NOT NULL DEFAULT '',
	quote_id     TEXT NOT NULL DEFAULT '',
	quote_sender TEXT NOT NULL DEFAULT '',
	quote_text   TEXT NOT NULL DEFAULT '',
	reactions    TEXT NOT NULL DEFAULT '',
	edited       INTEGER NOT NULL DEFAULT 0,
	deleted      INTEGER NOT NULL DEFAULT 0,
	forwarded    INTEGER NOT NULL DEFAULT 0,
	expire_timer INTEGER NOT NULL DEFAULT 0,
	expires_at   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat, id)
);
CREATE INDEX IF NOT EXISTS messages_chat_ts ON messages(chat, ts);
CREATE INDEX IF NOT EXISTS messages_chat_sent_ts ON messages(chat, sent_ts);
CREATE INDEX IF NOT EXISTS messages_sent_ts ON messages(sent_ts);
CREATE INDEX IF NOT EXISTS messages_chat_stanza_id ON messages(chat, stanza_id) WHERE stanza_id != '';
CREATE INDEX IF NOT EXISTS messages_expires_at ON messages(expires_at) WHERE expires_at > 0;
CREATE TABLE IF NOT EXISTS contacts (
	id           TEXT PRIMARY KEY,
	aci          TEXT NOT NULL DEFAULT '',
	pni          TEXT NOT NULL DEFAULT '',
	phone        TEXT NOT NULL DEFAULT '',
	username     TEXT NOT NULL DEFAULT '',
	name         TEXT NOT NULL DEFAULT '',
	profile_name TEXT NOT NULL DEFAULT '',
	nick         TEXT NOT NULL DEFAULT '',
	about        TEXT NOT NULL DEFAULT '',
	subscription TEXT NOT NULL DEFAULT '',
	avatar_path  TEXT NOT NULL DEFAULT '',
	avatar_hash  TEXT NOT NULL DEFAULT '',
	verified     INTEGER NOT NULL DEFAULT 0,
	updated_at   INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS groups (
	id           TEXT PRIMARY KEY,
	master_key   TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	description  TEXT NOT NULL DEFAULT '',
	avatar_path  TEXT NOT NULL DEFAULT '',
	members      TEXT NOT NULL DEFAULT '[]',
	expire_timer INTEGER NOT NULL DEFAULT 0,
	revision     INTEGER NOT NULL DEFAULT 0,
	updated_at   INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS mam_state (
	chat    TEXT PRIMARY KEY,
	last_id TEXT NOT NULL DEFAULT '',
	last_ts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS link_previews (
	url     TEXT PRIMARY KEY,
	title   TEXT NOT NULL DEFAULT '',
	descr   TEXT NOT NULL DEFAULT '',
	site    TEXT NOT NULL DEFAULT '',
	image   TEXT NOT NULL DEFAULT '',
	video   INTEGER NOT NULL DEFAULT 0,
	fetched INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS chat_tombstones (
	jid  TEXT PRIMARY KEY,
	upto INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS drafts (
	jid  TEXT PRIMARY KEY,
	text TEXT NOT NULL DEFAULT '',
	data TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`)
	if err != nil {
		return nil, err
	}
	return &MsgStore{db: db}, nil
}

func (s *MsgStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

func (s *MsgStore) Scope(proto string) *ScopedStore {
	return &ScopedStore{base: s, proto: proto}
}

func (s *MsgStore) exec(q string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(q, args...)
}

func (s *MsgStore) Setting(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var v string
	s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	return v
}

func (s *MsgStore) SetSetting(key, value string) {
	s.exec(`INSERT INTO settings(key, value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
}

func (s *MsgStore) UpsertChat(jid, name string, ts int64, unread int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts <= s.deletedUpto(jid) {
		return
	}
	s.db.Exec(`INSERT INTO chats(jid, name, last_ts, unread) VALUES(?,?,?,MAX(?,0))
		ON CONFLICT(jid) DO UPDATE SET
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE chats.name END,
			last_ts = MAX(chats.last_ts, excluded.last_ts),
			unread = CASE WHEN ? >= 0 THEN excluded.unread ELSE chats.unread END`,
		jid, name, ts, unread, unread)
}

func (s *MsgStore) SetChatName(jid, name string) {
	if name != "" {
		s.exec(`UPDATE chats SET name = ? WHERE jid = ?`, name, jid)
	}
}

func (s *MsgStore) ClearChatName(jid string) {
	s.exec(`UPDATE chats SET name = '' WHERE jid = ?`, jid)
}

func (s *MsgStore) SetPinned(jid string, v bool) {
	s.exec(`UPDATE chats SET pinned = ? WHERE jid = ?`, v, jid)
}

func (s *MsgStore) SetArchived(jid string, v bool) {
	s.exec(`UPDATE chats SET archived = ? WHERE jid = ?`, v, jid)
}

func (s *MsgStore) SetMuted(jid string, until int64) {
	s.exec(`UPDATE chats SET muted_until = ? WHERE jid = ?`, until, jid)
}

func (s *MsgStore) SetUnread(jid string, n int) {
	s.exec(`UPDATE chats SET unread = ? WHERE jid = ?`, n, jid)
}

func (s *MsgStore) SetExpireTimer(jid string, seconds uint32) {
	s.exec(`INSERT INTO chats(jid, expire_timer) VALUES(?,?)
		ON CONFLICT(jid) DO UPDATE SET expire_timer = excluded.expire_timer`, jid, seconds)
}

func (s *MsgStore) ExpireTimer(jid string) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var t uint32
	s.db.QueryRow(`SELECT expire_timer FROM chats WHERE jid = ?`, jid).Scan(&t)
	return t
}

func (s *MsgStore) SetEncrypted(jid string, enc bool) {
	s.exec(`INSERT INTO chats(jid, encrypted) VALUES(?,?)
		ON CONFLICT(jid) DO UPDATE SET encrypted = excluded.encrypted`, jid, enc)
}

func (s *MsgStore) Encrypted(jid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var enc bool
	if err := s.db.QueryRow(`SELECT encrypted FROM chats WHERE jid = ?`, jid).Scan(&enc); err != nil {
		return true
	}
	return enc
}

func (s *MsgStore) deletedUpto(jid string) int64 {
	var upto int64
	s.db.QueryRow(`SELECT upto FROM chat_tombstones WHERE jid = ?`, jid).Scan(&upto)
	return upto
}

func (s *MsgStore) RemoveChat(jid string, upto int64, keepRow bool) (ids []string, media []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`INSERT INTO chat_tombstones(jid, upto) VALUES(?,?)
		ON CONFLICT(jid) DO UPDATE SET upto = MAX(upto, excluded.upto)`, jid, upto)
	if rows, err := s.db.Query(`SELECT id, media FROM messages WHERE chat = ? AND ts <= ?`, jid, upto); err == nil {
		for rows.Next() {
			var id, m string
			if rows.Scan(&id, &m) == nil {
				ids = append(ids, id)
				if m != "" {
					media = append(media, m)
				}
			}
		}
		rows.Close()
	}
	s.db.Exec(`DELETE FROM messages WHERE chat = ? AND ts <= ?`, jid, upto)
	var left int
	s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat = ?`, jid).Scan(&left)
	switch {
	case left > 0:
		s.db.Exec(`UPDATE chats SET
			last_ts = (SELECT MAX(ts) FROM messages WHERE chat = ?1),
			unread = (SELECT COUNT(*) FROM messages WHERE chat = ?1 AND read = 0 AND from_me = 0)
			WHERE jid = ?1`, jid)
	case keepRow:
		s.db.Exec(`UPDATE chats SET unread = 0 WHERE jid = ?`, jid)
	default:
		s.db.Exec(`DELETE FROM chats WHERE jid = ?`, jid)
	}
	return ids, media
}

func (s *MsgStore) RemoveMessage(chat, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`DELETE FROM messages WHERE chat = ? AND id = ?`, chat, id)
	s.db.Exec(`UPDATE chats SET
		last_ts = COALESCE((SELECT MAX(ts) FROM messages WHERE chat = ?1), last_ts),
		unread = (SELECT COUNT(*) FROM messages WHERE chat = ?1 AND read = 0 AND from_me = 0)
		WHERE jid = ?1`, chat)
}

func (s *MsgStore) MediaInUse(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE media = ?`, path).Scan(&n)
	return n > 0
}

func marshalMeta(meta MsgMeta) string {
	if meta.Attachment == nil && meta.Preview == nil && len(meta.BodyRanges) == 0 && meta.Quote == nil && meta.EditedAt == 0 && !meta.Encrypted {
		return ""
	}
	b, _ := json.Marshal(meta)
	return string(b)
}

func (s *MsgStore) AddMessage(m Msg, countUnread bool) bool {
	if m.SentTS == 0 && m.TS > 0 {
		m.SentTS = uint64(m.TS) * 1000
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.TS <= s.deletedUpto(m.Chat) {
		return false
	}
	if m.StanzaID != "" {
		var existingID string
		if s.db.QueryRow(`SELECT id FROM messages WHERE chat = ? AND stanza_id = ? LIMIT 1`, m.Chat, m.StanzaID).Scan(&existingID) == nil {
			return false
		}
	}
	read := 1
	if countUnread && !m.FromMe {
		read = 0
	}
	metaJSON := marshalMeta(m.Meta)
	res, err := s.db.Exec(`INSERT OR IGNORE INTO messages(
		chat,id,stanza_id,sent_ts,sender,sender_name,from_me,ts,text,kind,media,status,read,raw,meta,
		quote_id,quote_sender,quote_text,edited,deleted,forwarded,expire_timer,expires_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.Chat, m.ID, m.StanzaID, m.SentTS, m.Sender, m.SenderName, m.FromMe, m.TS, m.Text, m.Kind, m.Media,
		m.Status, read, m.Raw, metaJSON, m.QuoteID, m.QuoteSender, m.QuoteText, m.Edited, m.Deleted, m.Forwarded,
		m.ExpireTimer, m.ExpiresAt)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if m.StanzaID != "" {
			s.db.Exec(`UPDATE messages SET stanza_id = ? WHERE chat = ? AND id = ? AND stanza_id = ''`, m.StanzaID, m.Chat, m.ID)
		}
		return false
	}
	inc := 0
	if read == 0 {
		inc = 1
	}
	s.db.Exec(`INSERT INTO chats(jid, last_ts, unread) VALUES(?,?,?)
		ON CONFLICT(jid) DO UPDATE SET last_ts = MAX(chats.last_ts, excluded.last_ts), unread = chats.unread + excluded.unread`,
		m.Chat, m.TS, inc)
	if read == 0 {
		s.db.Exec(`UPDATE chats SET archived = 0 WHERE jid = ? AND muted_until = 0`, m.Chat)
	}
	return true
}

func (s *MsgStore) EditMessage(chat, id, text string, ranges []BodyRangeMeta, editedAt int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var realID, rawMeta string
	if s.db.QueryRow(`SELECT id, meta FROM messages WHERE chat = ? AND (id = ? OR stanza_id = ?) LIMIT 1`, chat, id, id).Scan(&realID, &rawMeta) != nil {
		return false
	}
	var meta MsgMeta
	if rawMeta != "" {
		json.Unmarshal([]byte(rawMeta), &meta)
	}
	if ranges != nil {
		meta.BodyRanges = ranges
	}
	if editedAt > 0 {
		meta.EditedAt = editedAt
	}
	s.db.Exec(`UPDATE messages SET text = ?, meta = ?, edited = 1 WHERE chat = ? AND id = ?`,
		text, marshalMeta(meta), chat, realID)
	return true
}

func (s *MsgStore) UpdateMeta(chat, id string, fn func(*MsgMeta)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rawMeta string
	if s.db.QueryRow(`SELECT meta FROM messages WHERE chat = ? AND id = ?`, chat, id).Scan(&rawMeta) != nil {
		return false
	}
	var meta MsgMeta
	if rawMeta != "" {
		json.Unmarshal([]byte(rawMeta), &meta)
	}
	fn(&meta)
	s.db.Exec(`UPDATE messages SET meta = ? WHERE chat = ? AND id = ?`, marshalMeta(meta), chat, id)
	return true
}

func (s *MsgStore) DeleteMessage(chat, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE messages SET text = '', media = '', kind = '', raw = NULL, meta = '', deleted = 1, reactions = ''
		WHERE chat = ? AND (id = ? OR stanza_id = ?)`, chat, id, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *MsgStore) SetMedia(chat, id, path string) {
	s.exec(`UPDATE messages SET media = ? WHERE chat = ? AND id = ?`, path, chat, id)
}

func (s *MsgStore) SetKind(chat, id, kind string) {
	s.exec(`UPDATE messages SET kind = ? WHERE chat = ? AND id = ?`, kind, chat, id)
}

func (s *MsgStore) SetKindTextMedia(chat, id, kind, text, media string) {
	s.exec(`UPDATE messages SET kind = ?, text = CASE WHEN ? != '' THEN ? ELSE text END, media = CASE WHEN ? != '' THEN ? ELSE media END WHERE chat = ? AND id = ?`,
		kind, text, text, media, media, chat, id)
}

func (s *MsgStore) Raw(chat, id string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b []byte
	s.db.QueryRow(`SELECT raw FROM messages WHERE chat = ? AND id = ?`, chat, id).Scan(&b)
	return b
}

func (s *MsgStore) UntypedMedia(prefix string) []Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT chat, id, raw FROM messages WHERE chat LIKE ? AND kind = '' AND raw IS NOT NULL`, prefix+":%")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Msg
	for rows.Next() {
		var m Msg
		if rows.Scan(&m.Chat, &m.ID, &m.Raw) == nil {
			out = append(out, m)
		}
	}
	return out
}

func (s *MsgStore) SetReaction(chat, id, sender, emoji string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var realID, raw string
	if s.db.QueryRow(`SELECT id, reactions FROM messages WHERE chat = ? AND (id = ? OR stanza_id = ?) LIMIT 1`, chat, id, id).Scan(&realID, &raw) != nil {
		return false
	}
	r := map[string]string{}
	json.Unmarshal([]byte(raw), &r)
	if emoji == "" {
		delete(r, sender)
	} else {
		r[sender] = emoji
	}
	out := ""
	if len(r) > 0 {
		b, _ := json.Marshal(r)
		out = string(b)
	}
	s.db.Exec(`UPDATE messages SET reactions = ? WHERE chat = ? AND id = ?`, out, chat, realID)
	return true
}

func (s *MsgStore) SetStatus(chat string, ids []string, status int) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		s.db.Exec(`UPDATE messages SET status = MAX(status, ?) WHERE chat = ? AND from_me = 1 AND (id = ? OR stanza_id = ?)`,
			status, chat, id, id)
	}
}

func (s *MsgStore) MarkStatusUpTo(chat, targetID string, status int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ts int64
	var sentTS uint64
	if s.db.QueryRow(`SELECT ts, sent_ts FROM messages WHERE chat = ? AND (id = ? OR stanza_id = ?) LIMIT 1`, chat, targetID, targetID).Scan(&ts, &sentTS) != nil {
		return false
	}
	s.db.Exec(`UPDATE messages SET status = MAX(status, ?) WHERE chat = ? AND from_me = 1 AND (ts < ? OR (ts = ? AND sent_ts <= ?))`,
		status, chat, ts, ts, sentTS)
	return true
}

func (s *MsgStore) SetStatusBySentTS(proto string, sentTS []uint64, status int) []string {
	if len(sentTS) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	placeholders := "?" + strings.Repeat(",?", len(sentTS)-1)
	args := make([]any, 0, len(sentTS)+2)
	args = append(args, proto+":%")
	for _, ts := range sentTS {
		args = append(args, ts)
	}
	rows, err := s.db.Query(`SELECT DISTINCT chat FROM messages WHERE chat LIKE ? AND from_me = 1 AND sent_ts IN (`+placeholders+`)`, args...)
	var chats []string
	if err == nil {
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				chats = append(chats, c)
			}
		}
		rows.Close()
	}
	uargs := append([]any{status}, args...)
	s.db.Exec(`UPDATE messages SET status = MAX(status, ?) WHERE chat LIKE ? AND from_me = 1 AND sent_ts IN (`+placeholders+`)`, uargs...)
	return chats
}

func (s *MsgStore) MarkReadBySentTS(proto, sender string, sentTS uint64, now int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var chat string
	if s.db.QueryRow(`SELECT chat FROM messages WHERE chat LIKE ? AND sent_ts = ? AND (sender = ? OR ? = '') LIMIT 1`,
		proto+":%", sentTS, sender, sender).Scan(&chat) != nil {
		return ""
	}
	s.db.Exec(`UPDATE messages SET read = 1,
		expires_at = CASE WHEN expire_timer > 0 AND expires_at = 0 THEN ? + expire_timer ELSE expires_at END
		WHERE chat = ? AND sent_ts <= ? AND from_me = 0 AND read = 0`, now, chat, sentTS)
	s.db.Exec(`UPDATE chats SET unread = (SELECT COUNT(*) FROM messages WHERE chat = ?1 AND read = 0 AND from_me = 0) WHERE jid = ?1`, chat)
	return chat
}

func (s *MsgStore) MarkViewOnceConsumed(chat string, sentTS uint64) (id string, media string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rawMeta string
	if s.db.QueryRow(`SELECT id, media, meta FROM messages WHERE chat = ? AND sent_ts = ? LIMIT 1`, chat, sentTS).Scan(&id, &media, &rawMeta) != nil {
		return "", "", false
	}
	var meta MsgMeta
	if rawMeta != "" {
		json.Unmarshal([]byte(rawMeta), &meta)
	}
	if meta.Attachment != nil {
		meta.Attachment.Consumed = true
		meta.Attachment.Key = nil
		meta.Attachment.CDNKey = ""
		meta.Attachment.CDNID = 0
	}
	s.db.Exec(`UPDATE messages SET media = '', meta = ? WHERE chat = ? AND id = ?`, marshalMeta(meta), chat, id)
	return id, media, true
}

func (s *MsgStore) ReapExpired(now int64) (chats []string, media []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT chat, id, media FROM messages WHERE expires_at > 0 AND expires_at <= ?`, now)
	if err != nil {
		return nil, nil
	}
	chatSet := map[string]bool{}
	var ids [][2]string
	for rows.Next() {
		var c, id, m string
		if rows.Scan(&c, &id, &m) == nil {
			chatSet[c] = true
			ids = append(ids, [2]string{c, id})
			if m != "" {
				media = append(media, m)
			}
		}
	}
	rows.Close()
	if len(ids) == 0 {
		return nil, nil
	}
	s.db.Exec(`DELETE FROM messages WHERE expires_at > 0 AND expires_at <= ?`, now)
	for c := range chatSet {
		chats = append(chats, c)
		s.db.Exec(`UPDATE chats SET
			last_ts = COALESCE((SELECT MAX(ts) FROM messages WHERE chat = ?1), last_ts),
			unread = (SELECT COUNT(*) FROM messages WHERE chat = ?1 AND read = 0 AND from_me = 0)
			WHERE jid = ?1`, c)
	}
	return chats, media
}

func (s *MsgStore) Chats() []Chat {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT c.jid, c.name, c.last_ts, c.unread, c.pinned, c.archived, c.muted_until, c.expire_timer, c.encrypted,
		COALESCE(m.text, ''), COALESCE(m.from_me, 0), COALESCE(m.kind, '')
		FROM chats c LEFT JOIN messages m ON m.rowid = (SELECT rowid FROM messages WHERE chat = c.jid AND deleted = 0 ORDER BY ts DESC, sent_ts DESC LIMIT 1)
		WHERE c.last_ts > 0 ORDER BY c.pinned DESC, c.last_ts DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		rows.Scan(&c.JID, &c.Name, &c.LastTS, &c.Unread, &c.Pinned, &c.Archived, &c.MutedUntil, &c.ExpireTimer, &c.Encrypted,
			&c.LastText, &c.LastFromMe, &c.LastKind)
		out = append(out, c)
	}
	return out
}

func (s *MsgStore) Chat(jid string) (Chat, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := Chat{JID: jid, Encrypted: true}
	err := s.db.QueryRow(`SELECT name, last_ts, unread, pinned, archived, muted_until, expire_timer, encrypted FROM chats WHERE jid = ?`, jid).
		Scan(&c.Name, &c.LastTS, &c.Unread, &c.Pinned, &c.Archived, &c.MutedUntil, &c.ExpireTimer, &c.Encrypted)
	return c, err == nil
}

func (s *MsgStore) ChatName(jid string) string {
	c, _ := s.Chat(jid)
	return c.Name
}

func (s *MsgStore) SenderName(jid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n string
	s.db.QueryRow(`SELECT sender_name FROM messages WHERE sender = ? AND sender_name != '' ORDER BY ts DESC LIMIT 1`, jid).Scan(&n)
	return n
}

type ChatCounts struct {
	Messages, Media, Files int
	First                  int64
}

func (s *MsgStore) ChatCounts(chat string) ChatCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c ChatCounts
	s.db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(ts), 0),
		COALESCE(SUM(kind IN ('image','video')), 0), COALESCE(SUM(kind = 'document'), 0)
		FROM messages WHERE chat = ? AND deleted = 0`, chat).Scan(&c.Messages, &c.First, &c.Media, &c.Files)
	return c
}

func (s *MsgStore) History(chat string, limit int, kinds ...string) []Msg {
	if len(kinds) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	args := []any{chat}
	for _, k := range kinds {
		args = append(args, k)
	}
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT id, kind, media, text, ts, from_me, raw, meta FROM messages
		WHERE chat = ? AND deleted = 0 AND kind IN (?`+strings.Repeat(",?", len(kinds)-1)+`)
		ORDER BY ts DESC, rowid DESC LIMIT ?`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Msg
	for rows.Next() {
		m := Msg{Chat: chat}
		var rawMeta string
		if rows.Scan(&m.ID, &m.Kind, &m.Media, &m.Text, &m.TS, &m.FromMe, &m.Raw, &rawMeta) == nil {
			if rawMeta != "" {
				json.Unmarshal([]byte(rawMeta), &m.Meta)
			}
			out = append(out, m)
		}
	}
	return out
}

func (s *MsgStore) LinkMessages(chat string) []Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, text, ts, raw, meta FROM messages
		WHERE chat = ? AND deleted = 0 AND text LIKE '%http%' ORDER BY ts DESC, rowid DESC`, chat)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Msg
	for rows.Next() {
		m := Msg{Chat: chat}
		var rawMeta string
		if rows.Scan(&m.ID, &m.Text, &m.TS, &m.Raw, &rawMeta) == nil {
			if rawMeta != "" {
				json.Unmarshal([]byte(rawMeta), &m.Meta)
			}
			out = append(out, m)
		}
	}
	return out
}

const msgCols = `id, stanza_id, chat, sent_ts, sender, sender_name, from_me, ts, text, kind, media, status, raw, meta, quote_id, quote_sender, quote_text, reactions, edited, deleted, forwarded, expire_timer, expires_at`

func scanMsg(sc interface{ Scan(...any) error }) (Msg, error) {
	var m Msg
	var rawMeta, reactions string
	err := sc.Scan(&m.ID, &m.StanzaID, &m.Chat, &m.SentTS, &m.Sender, &m.SenderName, &m.FromMe, &m.TS, &m.Text,
		&m.Kind, &m.Media, &m.Status, &m.Raw, &rawMeta, &m.QuoteID, &m.QuoteSender, &m.QuoteText,
		&reactions, &m.Edited, &m.Deleted, &m.Forwarded, &m.ExpireTimer, &m.ExpiresAt)
	if rawMeta != "" {
		json.Unmarshal([]byte(rawMeta), &m.Meta)
	}
	if reactions != "" {
		json.Unmarshal([]byte(reactions), &m.Reactions)
	}
	return m, err
}

func (s *MsgStore) Messages(chat string, limit int) []Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM
		(SELECT *, rowid AS rid FROM messages WHERE chat = ? ORDER BY ts DESC, sent_ts DESC, rowid DESC LIMIT ?) ORDER BY ts ASC, sent_ts ASC, rid ASC`, chat, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Msg
	for rows.Next() {
		if m, err := scanMsg(rows); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func (s *MsgStore) Message(chat, id string) (Msg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE chat = ? AND (id = ? OR stanza_id = ?) LIMIT 1`, chat, id, id))
	return m, err == nil
}

func (s *MsgStore) MessageBySentTS(chat string, sentTS uint64, sender string) (Msg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sender != "" {
		m, err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE chat = ? AND sent_ts = ? AND sender = ? LIMIT 1`, chat, sentTS, sender))
		if err == nil {
			return m, true
		}
	}
	m, err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE chat = ? AND sent_ts = ? LIMIT 1`, chat, sentTS))
	return m, err == nil
}

func (s *MsgStore) LastMessage(chat string) (Msg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE chat = ? ORDER BY ts DESC, sent_ts DESC LIMIT 1`, chat))
	return m, err == nil
}

func (s *MsgStore) OldestMessage(chat string) (Msg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE chat = ? ORDER BY ts ASC, sent_ts ASC LIMIT 1`, chat))
	return m, err == nil
}

func (s *MsgStore) TakeUnread(chat string) []Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, stanza_id, sent_ts, sender, ts FROM messages WHERE chat = ? AND read = 0 AND from_me = 0 ORDER BY ts ASC, sent_ts ASC`, chat)
	var out []Msg
	if err == nil {
		for rows.Next() {
			m := Msg{Chat: chat}
			rows.Scan(&m.ID, &m.StanzaID, &m.SentTS, &m.Sender, &m.TS)
			out = append(out, m)
		}
		rows.Close()
	}
	now := time.Now().Unix()
	s.db.Exec(`UPDATE messages SET read = 1,
		expires_at = CASE WHEN expire_timer > 0 AND expires_at = 0 THEN ? + expire_timer ELSE expires_at END
		WHERE chat = ? AND read = 0`, now, chat)
	s.db.Exec(`UPDATE chats SET unread = 0 WHERE jid = ?`, chat)
	return out
}

// ---- Contacts, Groups, MAM ----

func (s *MsgStore) UpsertContact(c StoredContact) {
	if c.ID == "" {
		return
	}
	if c.UpdatedAt == 0 {
		c.UpdatedAt = time.Now().Unix()
	}
	s.exec(`INSERT INTO contacts(id,aci,pni,phone,username,name,profile_name,nick,about,subscription,avatar_path,avatar_hash,verified,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			aci = CASE WHEN excluded.aci != '' THEN excluded.aci ELSE contacts.aci END,
			pni = CASE WHEN excluded.pni != '' THEN excluded.pni ELSE contacts.pni END,
			phone = CASE WHEN excluded.phone != '' THEN excluded.phone ELSE contacts.phone END,
			username = CASE WHEN excluded.username != '' THEN excluded.username ELSE contacts.username END,
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE contacts.name END,
			profile_name = CASE WHEN excluded.profile_name != '' THEN excluded.profile_name ELSE contacts.profile_name END,
			nick = CASE WHEN excluded.nick != '' THEN excluded.nick ELSE contacts.nick END,
			about = CASE WHEN excluded.about != '' THEN excluded.about ELSE contacts.about END,
			subscription = CASE WHEN excluded.subscription != '' THEN excluded.subscription ELSE contacts.subscription END,
			avatar_path = CASE WHEN excluded.avatar_path != '' THEN excluded.avatar_path ELSE contacts.avatar_path END,
			avatar_hash = CASE WHEN excluded.avatar_hash != '' THEN excluded.avatar_hash ELSE contacts.avatar_hash END,
			verified = CASE WHEN excluded.verified != 0 THEN excluded.verified ELSE contacts.verified END,
			updated_at = excluded.updated_at`,
		c.ID, c.ACI, c.PNI, c.Phone, c.Username, c.Name, c.ProfileName, c.Nick, c.About, c.Subscription, c.AvatarPath, c.AvatarHash, c.Verified, c.UpdatedAt)
}

func (s *MsgStore) Contact(id string) (StoredContact, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c StoredContact
	err := s.db.QueryRow(`SELECT id,aci,pni,phone,username,name,profile_name,nick,about,subscription,avatar_path,avatar_hash,verified,updated_at
		FROM contacts WHERE id = ?`, id).
		Scan(&c.ID, &c.ACI, &c.PNI, &c.Phone, &c.Username, &c.Name, &c.ProfileName, &c.Nick, &c.About, &c.Subscription, &c.AvatarPath, &c.AvatarHash, &c.Verified, &c.UpdatedAt)
	return c, err == nil
}

func (s *MsgStore) ContactsByProto(proto string) []StoredContact {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id,aci,pni,phone,username,name,profile_name,nick,about,subscription,avatar_path,avatar_hash,verified,updated_at
		FROM contacts WHERE id LIKE ?`, proto+":%")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []StoredContact
	for rows.Next() {
		var c StoredContact
		if rows.Scan(&c.ID, &c.ACI, &c.PNI, &c.Phone, &c.Username, &c.Name, &c.ProfileName, &c.Nick, &c.About, &c.Subscription, &c.AvatarPath, &c.AvatarHash, &c.Verified, &c.UpdatedAt) == nil {
			out = append(out, c)
		}
	}
	return out
}

func (s *MsgStore) UpsertGroup(g StoredGroup) {
	if g.ID == "" {
		return
	}
	if g.UpdatedAt == 0 {
		g.UpdatedAt = time.Now().Unix()
	}
	membersJSON, _ := json.Marshal(g.Members)
	if len(g.Members) == 0 {
		membersJSON = []byte("[]")
	}
	s.exec(`INSERT INTO groups(id,master_key,title,description,avatar_path,members,expire_timer,revision,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			master_key = CASE WHEN excluded.master_key != '' THEN excluded.master_key ELSE groups.master_key END,
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE groups.title END,
			description = excluded.description,
			avatar_path = excluded.avatar_path,
			members = CASE WHEN excluded.members != '[]' THEN excluded.members ELSE groups.members END,
			expire_timer = excluded.expire_timer,
			revision = MAX(groups.revision, excluded.revision),
			updated_at = excluded.updated_at`,
		g.ID, g.MasterKey, g.Title, g.Description, g.AvatarPath, string(membersJSON), g.ExpireTimer, g.Revision, g.UpdatedAt)
}

func (s *MsgStore) Group(id string) (StoredGroup, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var g StoredGroup
	var membersJSON string
	err := s.db.QueryRow(`SELECT id,master_key,title,description,avatar_path,members,expire_timer,revision,updated_at
		FROM groups WHERE id = ?`, id).
		Scan(&g.ID, &g.MasterKey, &g.Title, &g.Description, &g.AvatarPath, &membersJSON, &g.ExpireTimer, &g.Revision, &g.UpdatedAt)
	if err == nil && membersJSON != "" {
		json.Unmarshal([]byte(membersJSON), &g.Members)
	}
	return g, err == nil
}

func (s *MsgStore) GroupsByProto(proto string) []StoredGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id,master_key,title,description,avatar_path,members,expire_timer,revision,updated_at FROM groups WHERE id LIKE ?`, proto+":%")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []StoredGroup
	for rows.Next() {
		var g StoredGroup
		var membersJSON string
		if rows.Scan(&g.ID, &g.MasterKey, &g.Title, &g.Description, &g.AvatarPath, &membersJSON, &g.ExpireTimer, &g.Revision, &g.UpdatedAt) == nil {
			if membersJSON != "" {
				json.Unmarshal([]byte(membersJSON), &g.Members)
			}
			out = append(out, g)
		}
	}
	return out
}

func (s *MsgStore) GetMAMState(chat string) MAMState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := MAMState{Chat: chat}
	s.db.QueryRow(`SELECT last_id, last_ts FROM mam_state WHERE chat = ?`, chat).Scan(&st.LastID, &st.LastTS)
	return st
}

func (s *MsgStore) SetMAMState(chat, lastID string, lastTS int64) {
	s.exec(`INSERT INTO mam_state(chat, last_id, last_ts) VALUES(?,?,?)
		ON CONFLICT(chat) DO UPDATE SET
			last_id = CASE WHEN excluded.last_ts >= mam_state.last_ts AND excluded.last_id != '' THEN excluded.last_id ELSE mam_state.last_id END,
			last_ts = MAX(mam_state.last_ts, excluded.last_ts)`, chat, lastID, lastTS)
}

func (s *MsgStore) LinkPreview(url string) (*LinkPreview, int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lp := &LinkPreview{URL: url}
	var fetched int64
	err := s.db.QueryRow(`SELECT title, descr, site, image, video, fetched FROM link_previews WHERE url = ?`, url).
		Scan(&lp.Title, &lp.Desc, &lp.Site, &lp.Image, &lp.Video, &fetched)
	if err != nil {
		return nil, 0, false
	}
	if lp.Image != "" {
		if _, err := os.Stat(lp.Image); err != nil {
			lp.Image = ""
		}
	}
	return lp, fetched, true
}

func (s *MsgStore) SaveLinkPreview(lp *LinkPreview) {
	s.exec(`INSERT OR REPLACE INTO link_previews (url, title, descr, site, image, video, fetched) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		lp.URL, lp.Title, lp.Desc, lp.Site, lp.Image, lp.Video, time.Now().Unix())
}

func (s *MsgStore) SetDraft(jid, text, data string) {
	if data == "" {
		s.exec(`DELETE FROM drafts WHERE jid = ?`, jid)
		return
	}
	s.exec(`INSERT INTO drafts(jid, text, data) VALUES(?,?,?)
		ON CONFLICT(jid) DO UPDATE SET text = excluded.text, data = excluded.data`, jid, text, data)
}

func (s *MsgStore) Drafts() (texts, data map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	texts, data = map[string]string{}, map[string]string{}
	rows, err := s.db.Query(`SELECT jid, text, data FROM drafts`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var j, t, d string
		if rows.Scan(&j, &t, &d) == nil {
			texts[j], data[j] = t, d
		}
	}
	return
}

type FindHit struct {
	ID    string `json:"id"`
	Depth int    `json:"depth"`
}

// FirstUnread returns the anchor and its depth in the same order as Messages.
// Some imported histories only have an unread count on the chat.
func (s *MsgStore) FirstUnread(chat string, count int) FindHit {
	if count <= 0 {
		return FindHit{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var hit FindHit
	var ts, sent, row int64
	err := s.db.QueryRow(`SELECT id,ts,sent_ts,rowid FROM messages
  WHERE chat=? AND from_me=0 AND read=0 ORDER BY ts,sent_ts,rowid LIMIT 1`, chat).Scan(&hit.ID, &ts, &sent, &row)
	if err == sql.ErrNoRows {
		err = s.db.QueryRow(`SELECT id,ts,sent_ts,rowid FROM messages
   WHERE chat=? AND from_me=0 ORDER BY ts DESC,sent_ts DESC,rowid DESC LIMIT 1 OFFSET ?`, chat, count-1).Scan(&hit.ID, &ts, &sent, &row)
	}
	if err != nil {
		return FindHit{}
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat=? AND (ts,sent_ts,rowid)>=(?,?,?)`, chat, ts, sent, row).Scan(&hit.Depth); err != nil {
		return FindHit{}
	}
	return hit
}

func (s *MsgStore) Find(chat, q string, limit int) []FindHit {
	q = strings.ToLower(q)
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, text, deleted FROM messages WHERE chat = ? ORDER BY ts DESC, sent_ts DESC, rowid DESC`, chat)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []FindHit
	depth := 0
	for rows.Next() {
		var id, text string
		var deleted bool
		if rows.Scan(&id, &text, &deleted) != nil {
			continue
		}
		depth++
		if !deleted && text != "" && strings.Contains(strings.ToLower(stripMarkup(text)), q) {
			out = append(out, FindHit{id, depth})
			if len(out) == limit {
				break
			}
		}
	}
	return out
}

// ---- ScopedStore: gives each protocol backend a clean unprefixed view of MsgStore ----

type ScopedStore struct {
	base  *MsgStore
	proto string
}

func (sc *ScopedStore) p(id string) string { return joinChatID(sc.proto, id) }
func (sc *ScopedStore) u(id string) string {
	_, raw := splitChatID(id)
	return raw
}

// A later copy can decrypt after the initial live delivery failed. Keep the
// existing read state and avoid issuing a second notification.
func (sc *ScopedStore) recoverEncrypted(m Msg) bool {
	m = sc.prefixMsg(m)
	sc.base.mu.Lock()
	defer sc.base.mu.Unlock()
	res, err := sc.base.db.Exec(`UPDATE messages SET text=?,kind=?,meta=?,quote_id=?,quote_sender=?,quote_text=?
		WHERE chat=? AND id=? AND sender=? AND kind='decrypt-error' AND deleted=0`,
		m.Text, m.Kind, marshalMeta(m.Meta), m.QuoteID, m.QuoteSender, m.QuoteText, m.Chat, m.ID, m.Sender)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (sc *ScopedStore) prefixMsg(m Msg) Msg {
	m.Chat = sc.p(m.Chat)
	if m.Sender != "" {
		m.Sender = sc.p(m.Sender)
	}
	if m.QuoteSender != "" {
		m.QuoteSender = sc.p(m.QuoteSender)
	}
	return m
}

func (sc *ScopedStore) unprefixMsg(m Msg) Msg {
	m.Chat = sc.u(m.Chat)
	m.Sender = sc.u(m.Sender)
	m.QuoteSender = sc.u(m.QuoteSender)
	if len(m.Reactions) > 0 {
		out := make(map[string]string, len(m.Reactions))
		for k, v := range m.Reactions {
			out[sc.u(k)] = v
		}
		m.Reactions = out
	}
	return m
}

func (sc *ScopedStore) Setting(k string) string                { return sc.base.Setting(sc.proto + "." + k) }
func (sc *ScopedStore) SetSetting(k, v string)                 { sc.base.SetSetting(sc.proto+"."+k, v) }
func (sc *ScopedStore) UpsertChat(j, n string, ts int64, u int) { sc.base.UpsertChat(sc.p(j), n, ts, u) }
func (sc *ScopedStore) SetChatName(j, n string)                { sc.base.SetChatName(sc.p(j), n) }
func (sc *ScopedStore) ClearChatName(j string)                 { sc.base.ClearChatName(sc.p(j)) }
func (sc *ScopedStore) SetPinned(j string, v bool)             { sc.base.SetPinned(sc.p(j), v) }
func (sc *ScopedStore) SetArchived(j string, v bool)           { sc.base.SetArchived(sc.p(j), v) }
func (sc *ScopedStore) SetMuted(j string, until int64)         { sc.base.SetMuted(sc.p(j), until) }
func (sc *ScopedStore) SetUnread(j string, n int)              { sc.base.SetUnread(sc.p(j), n) }
func (sc *ScopedStore) SetExpireTimer(j string, sec uint32)    { sc.base.SetExpireTimer(sc.p(j), sec) }
func (sc *ScopedStore) ExpireTimer(j string) uint32            { return sc.base.ExpireTimer(sc.p(j)) }
func (sc *ScopedStore) SetEncrypted(j string, enc bool)        { sc.base.SetEncrypted(sc.p(j), enc) }
func (sc *ScopedStore) Encrypted(j string) bool                { return sc.base.Encrypted(sc.p(j)) }
func (sc *ScopedStore) RemoveChat(j string, upto int64, keep bool) ([]string, []string) {
	return sc.base.RemoveChat(sc.p(j), upto, keep)
}
func (sc *ScopedStore) RemoveMessage(chat, id string)    { sc.base.RemoveMessage(sc.p(chat), id) }
func (sc *ScopedStore) MediaInUse(path string) bool      { return sc.base.MediaInUse(path) }
func (sc *ScopedStore) AddMessage(m Msg, cu bool) bool   { return sc.base.AddMessage(sc.prefixMsg(m), cu) }
func (sc *ScopedStore) EditMessage(chat, id, text string, ranges []BodyRangeMeta, editedAt int64) bool {
	return sc.base.EditMessage(sc.p(chat), id, text, ranges, editedAt)
}
func (sc *ScopedStore) EditMessagePlain(chat, id, text string) {
	sc.base.EditMessage(sc.p(chat), id, text, nil, time.Now().Unix())
}
func (sc *ScopedStore) UpdateMeta(chat, id string, fn func(*MsgMeta)) bool {
	return sc.base.UpdateMeta(sc.p(chat), id, fn)
}
func (sc *ScopedStore) DeleteMessage(chat, id string) bool { return sc.base.DeleteMessage(sc.p(chat), id) }
func (sc *ScopedStore) SetMedia(chat, id, path string)     { sc.base.SetMedia(sc.p(chat), id, path) }
func (sc *ScopedStore) SetKind(chat, id, kind string) { sc.base.SetKind(sc.p(chat), id, kind) }
func (sc *ScopedStore) SetKindTextMedia(chat, id, kind, text, media string) {
	sc.base.SetKindTextMedia(sc.p(chat), id, kind, text, media)
}
func (sc *ScopedStore) Raw(chat, id string) []byte         { return sc.base.Raw(sc.p(chat), id) }
func (sc *ScopedStore) SetReaction(chat, id, sender, emoji string) bool {
	return sc.base.SetReaction(sc.p(chat), id, sc.p(sender), emoji)
}
func (sc *ScopedStore) SetStatus(chat string, ids []string, st int) {
	sc.base.SetStatus(sc.p(chat), ids, st)
}
func (sc *ScopedStore) MarkStatusUpTo(chat, targetID string, st int) bool {
	return sc.base.MarkStatusUpTo(sc.p(chat), targetID, st)
}
func (sc *ScopedStore) SetStatusBySentTS(sentTS []uint64, st int) []string {
	chats := sc.base.SetStatusBySentTS(sc.proto, sentTS, st)
	for i := range chats {
		chats[i] = sc.u(chats[i])
	}
	return chats
}
func (sc *ScopedStore) MarkReadBySentTS(sender string, sentTS uint64, now int64) string {
	s := sender
	if s != "" {
		s = sc.p(s)
	}
	return sc.u(sc.base.MarkReadBySentTS(sc.proto, s, sentTS, now))
}
func (sc *ScopedStore) MarkViewOnceConsumed(chat string, sentTS uint64) (string, string, bool) {
	return sc.base.MarkViewOnceConsumed(sc.p(chat), sentTS)
}
func (sc *ScopedStore) ReapExpired(now int64) ([]string, []string) {
	chats, media := sc.base.ReapExpired(now)
	var out []string
	for _, c := range chats {
		if p, raw := splitChatID(c); p == sc.proto {
			out = append(out, raw)
		}
	}
	return out, media
}
func (sc *ScopedStore) ChatName(j string) string   { return sc.base.ChatName(sc.p(j)) }
func (sc *ScopedStore) SenderName(j string) string { return sc.base.SenderName(sc.p(j)) }
func (sc *ScopedStore) Message(chat, id string) (Msg, bool) {
	m, ok := sc.base.Message(sc.p(chat), id)
	return sc.unprefixMsg(m), ok
}
func (sc *ScopedStore) MessageBySentTS(chat string, sentTS uint64, sender string) (Msg, bool) {
	s := sender
	if s != "" {
		s = sc.p(s)
	}
	m, ok := sc.base.MessageBySentTS(sc.p(chat), sentTS, s)
	return sc.unprefixMsg(m), ok
}
func (sc *ScopedStore) LastMessage(chat string) (Msg, bool) {
	m, ok := sc.base.LastMessage(sc.p(chat))
	return sc.unprefixMsg(m), ok
}
func (sc *ScopedStore) OldestMessage(chat string) (Msg, bool) {
	m, ok := sc.base.OldestMessage(sc.p(chat))
	return sc.unprefixMsg(m), ok
}
func (sc *ScopedStore) TakeUnread(chat string) []Msg {
	list := sc.base.TakeUnread(sc.p(chat))
	for i := range list {
		list[i] = sc.unprefixMsg(list[i])
	}
	return list
}
func (sc *ScopedStore) UntypedMedia() []Msg {
	list := sc.base.UntypedMedia(sc.proto)
	for i := range list {
		list[i] = sc.unprefixMsg(list[i])
	}
	return list
}
func (sc *ScopedStore) UpsertContact(c StoredContact) {
	if c.ID == "" && c.ACI != "" {
		c.ID = strings.ToLower(strings.TrimPrefix(c.ACI, "aci:"))
	}
	c.ID = sc.p(c.ID)
	sc.base.UpsertContact(c)
}
func (sc *ScopedStore) Contact(id string) (StoredContact, bool) {
	id = strings.ToLower(strings.TrimPrefix(id, "aci:"))
	c, ok := sc.base.Contact(sc.p(id))
	c.ID = sc.u(c.ID)
	return c, ok
}
func (sc *ScopedStore) AllContacts() []StoredContact {
	list := sc.base.ContactsByProto(sc.proto)
	for i := range list {
		list[i].ID = sc.u(list[i].ID)
	}
	return list
}
func (sc *ScopedStore) UpsertGroup(g StoredGroup) {
	g.ID = sc.p(strings.TrimPrefix(g.ID, "group:"))
	sc.base.UpsertGroup(g)
}
func (sc *ScopedStore) Group(id string) (StoredGroup, bool) {
	g, ok := sc.base.Group(sc.p(strings.TrimPrefix(id, "group:")))
	g.ID = sc.u(g.ID)
	return g, ok
}
func (sc *ScopedStore) AllGroups() []StoredGroup {
	list := sc.base.GroupsByProto(sc.proto)
	for i := range list {
		list[i].ID = sc.u(list[i].ID)
	}
	return list
}
func (sc *ScopedStore) GetMAMState(chat string) MAMState {
	key := sc.proto
	if chat != "" {
		key = sc.p(bareJID(chat))
	}
	st := sc.base.GetMAMState(key)
	st.Chat = chat
	return st
}
func (sc *ScopedStore) SetMAMState(chat, lastID string, lastTS int64) {
	key := sc.proto
	if chat != "" {
		key = sc.p(bareJID(chat))
	}
	sc.base.SetMAMState(key, lastID, lastTS)
}
func (sc *ScopedStore) SaveLinkPreview(lp *LinkPreview) { sc.base.SaveLinkPreview(lp) }
