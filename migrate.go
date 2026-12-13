package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type MigrateResult struct {
	WhatsAppChats    int
	WhatsAppMessages int
	SignalChats      int
	SignalMessages   int
	XMPPChats        int
	XMPPMessages     int
	SessionsCopied   []string
}

// MigrateExistingClients imports existing chats, messages, contacts, groups,
// media caches, and (when Chorus doesn't already have one) session databases
// from sibling WhatsUp, Signum, and Stanza XDG directories. Safe & idempotent.
func MigrateExistingClients(store *MsgStore, dataDir, cacheDir string) (MigrateResult, error) {
	var res MigrateResult
	baseData := filepath.Dir(dataDir)
	baseCache := filepath.Dir(cacheDir)

	// 1. WhatsUp -> wa:
	waData := filepath.Join(baseData, "whatsup")
	waCache := filepath.Join(baseCache, "whatsup")
	if _, err := os.Stat(filepath.Join(waData, "messages.db")); err == nil {
		c, m := migrateClientMessages(waData, waCache, store, ProtoWA, filepath.Join(cacheDir, "media", "wa"))
		res.WhatsAppChats, res.WhatsAppMessages = c, m
		if copySessionIfMissing(filepath.Join(waData, "session.db"), filepath.Join(dataDir, "wa_session.db")) {
			res.SessionsCopied = append(res.SessionsCopied, "WhatsApp")
		}
	}

	// 2. Signum -> sig:
	sigData := filepath.Join(baseData, "signum")
	sigCache := filepath.Join(baseCache, "signum")
	if _, err := os.Stat(filepath.Join(sigData, "messages.db")); err == nil {
		c, m := migrateClientMessages(sigData, sigCache, store, ProtoSig, filepath.Join(cacheDir, "media", "sig"))
		res.SignalChats, res.SignalMessages = c, m
		migrateSignumContactsGroups(sigData, store)
		if copySessionIfMissing(filepath.Join(sigData, "session.db"), filepath.Join(dataDir, "signal_session.db")) {
			res.SessionsCopied = append(res.SessionsCopied, "Signal")
		}
	}

	// 3. Stanza -> xmpp:
	stData := filepath.Join(baseData, "stanza")
	stCache := filepath.Join(baseCache, "stanza")
	if _, err := os.Stat(filepath.Join(stData, "messages.db")); err == nil {
		c, m := migrateClientMessages(stData, stCache, store, ProtoXMPP, filepath.Join(cacheDir, "media", "xmpp"))
		res.XMPPChats, res.XMPPMessages = c, m
		migrateStanzaContactsMAM(stData, store)
		if copySessionIfMissing(filepath.Join(stData, "omemo.db"), filepath.Join(dataDir, "xmpp_omemo.db")) {
			res.SessionsCopied = append(res.SessionsCopied, "XMPP OMEMO")
		}
		if copySessionIfMissing(filepath.Join(stData, "account.json"), filepath.Join(dataDir, "xmpp_account.json")) {
			// Also copy fallback secret if present.
			_ = copySessionIfMissing(filepath.Join(stData, "credentials.secret"), filepath.Join(dataDir, "xmpp_credentials.secret"))
		}
	}

	return res, nil
}

func copySessionIfMissing(src, dst string) bool {
	if _, err := os.Stat(dst); err == nil {
		return false
	}
	if _, err := os.Stat(src); err != nil {
		return false
	}
	tmpDir, snap, err := snapshotSQLite(src)
	if err == nil {
		defer os.RemoveAll(tmpDir)
		// Checkpoint snapshot into clean single file if SQLite, else direct copy.
		if strings.HasSuffix(src, ".db") {
			if db, err := sql.Open("sqlite3", snap); err == nil {
				_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
				db.Close()
			}
		}
		return copyFile(snap, dst) == nil
	}
	return copyFile(src, dst) == nil
}

func migrateClientMessages(srcDataDir, srcCacheDir string, store *MsgStore, proto, dstMediaDir string) (chats, added int) {
	tmpDir, snap, err := snapshotSQLite(filepath.Join(srcDataDir, "messages.db"))
	if err != nil {
		return 0, 0
	}
	defer os.RemoveAll(tmpDir)

	db, err := sql.Open("sqlite3", "file:"+snap+"?_busy_timeout=5000")
	if err != nil {
		return 0, 0
	}
	defer db.Close()

	_ = os.MkdirAll(dstMediaDir, 0o700)
	sc := store.Scope(proto)

	// Detect optional columns across WhatsUp/Signum/Stanza schemas.
	cols := tableColumns(db, "messages")
	chatCols := tableColumns(db, "chats")

	// Import chats.
	qChats := `SELECT jid, name, last_ts, unread, pinned, archived, muted_until`
	if chatCols["expire_timer"] {
		qChats += `, expire_timer`
	} else {
		qChats += `, 0`
	}
	if chatCols["encrypted"] {
		qChats += `, encrypted`
	} else {
		qChats += `, 1`
	}
	qChats += ` FROM chats`
	if rows, err := db.Query(qChats); err == nil {
		for rows.Next() {
			var jid, name string
			var lastTS, muted int64
			var unread int
			var pinned, archived, encrypted bool
			var expire uint32
			if rows.Scan(&jid, &name, &lastTS, &unread, &pinned, &archived, &muted, &expire, &encrypted) != nil {
				continue
			}
			sc.UpsertChat(jid, name, lastTS, unread)
			sc.SetPinned(jid, pinned)
			sc.SetArchived(jid, archived)
			sc.SetMuted(jid, muted)
			if expire > 0 {
				sc.SetExpireTimer(jid, expire)
			}
			if proto == ProtoXMPP {
				sc.SetEncrypted(jid, encrypted)
			}
			chats++
		}
		rows.Close()
	}

	colOr := func(name, def string) string {
		if cols[name] {
			return name
		}
		return def
	}
	qMsgs := fmt.Sprintf(`SELECT chat, id, %s, %s, sender, sender_name, from_me, ts, text, kind, media, status, %s, %s,
		quote_id, quote_sender, quote_text, reactions, edited, deleted, forwarded, %s, %s FROM messages`,
		colOr("stanza_id", "''"), colOr("sent_ts", "0"), colOr("raw", "NULL"), colOr("meta", "''"),
		colOr("expire_timer", "0"), colOr("expires_at", "0"))
	if rows, err := db.Query(qMsgs); err == nil {
		for rows.Next() {
			var m Msg
			var rawMeta, reactions string
			if rows.Scan(&m.Chat, &m.ID, &m.StanzaID, &m.SentTS, &m.Sender, &m.SenderName, &m.FromMe, &m.TS, &m.Text,
				&m.Kind, &m.Media, &m.Status, &m.Raw, &rawMeta, &m.QuoteID, &m.QuoteSender, &m.QuoteText,
				&reactions, &m.Edited, &m.Deleted, &m.Forwarded, &m.ExpireTimer, &m.ExpiresAt) != nil {
				continue
			}
			if rawMeta != "" {
				_ = json.Unmarshal([]byte(rawMeta), &m.Meta)
			}
			if reactions != "" {
				_ = json.Unmarshal([]byte(reactions), &m.Reactions)
			}
			if m.Media != "" {
				if _, err := os.Stat(m.Media); err == nil {
					dst := filepath.Join(dstMediaDir, filepath.Base(m.Media))
					if _, derr := os.Stat(dst); derr != nil {
						_ = copyFile(m.Media, dst)
					}
					if _, derr := os.Stat(dst); derr == nil {
						m.Media = dst
					}
				}
			}
			if sc.AddMessage(m, false) {
				added++
				for s, e := range m.Reactions {
					sc.SetReaction(m.Chat, m.ID, s, e)
				}
			}
		}
		rows.Close()
	}

	// Copy avatar cache files into Chorus avatars cache with protocol prefix.
	srcAvatars := filepath.Join(srcCacheDir, "avatars")
	dstAvatars := filepath.Join(filepath.Dir(filepath.Dir(dstMediaDir)), "avatars")
	_ = os.MkdirAll(dstAvatars, 0o700)
	if entries, err := os.ReadDir(srcAvatars); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			dst := filepath.Join(dstAvatars, proto+"_"+e.Name())
			if _, serr := os.Stat(dst); serr != nil {
				_ = copyFile(filepath.Join(srcAvatars, e.Name()), dst)
			}
		}
	}
	return chats, added
}

func migrateSignumContactsGroups(sigData string, store *MsgStore) {
	tmpDir, snap, err := snapshotSQLite(filepath.Join(sigData, "messages.db"))
	if err != nil {
		return
	}
	defer os.RemoveAll(tmpDir)
	db, err := sql.Open("sqlite3", "file:"+snap+"?_busy_timeout=5000")
	if err != nil {
		return
	}
	defer db.Close()
	sc := store.Scope(ProtoSig)
	if rows, err := db.Query(`SELECT aci,pni,phone,username,name,profile_name,about,avatar_path,avatar_hash,verified,updated_at FROM contacts`); err == nil {
		for rows.Next() {
			var c StoredContact
			if rows.Scan(&c.ACI, &c.PNI, &c.Phone, &c.Username, &c.Name, &c.ProfileName, &c.About, &c.AvatarPath, &c.AvatarHash, &c.Verified, &c.UpdatedAt) == nil {
				c.ID = c.ACI
				sc.UpsertContact(c)
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT id,master_key,title,description,avatar_path,members,expire_timer,revision,updated_at FROM groups`); err == nil {
		for rows.Next() {
			var g StoredGroup
			var membersJSON string
			if rows.Scan(&g.ID, &g.MasterKey, &g.Title, &g.Description, &g.AvatarPath, &membersJSON, &g.ExpireTimer, &g.Revision, &g.UpdatedAt) == nil {
				_ = json.Unmarshal([]byte(membersJSON), &g.Members)
				sc.UpsertGroup(g)
			}
		}
		rows.Close()
	}
}

func migrateStanzaContactsMAM(stData string, store *MsgStore) {
	tmpDir, snap, err := snapshotSQLite(filepath.Join(stData, "messages.db"))
	if err != nil {
		return
	}
	defer os.RemoveAll(tmpDir)
	db, err := sql.Open("sqlite3", "file:"+snap+"?_busy_timeout=5000")
	if err != nil {
		return
	}
	defer db.Close()
	sc := store.Scope(ProtoXMPP)
	if rows, err := db.Query(`SELECT jid,name,nick,subscription,avatar_hash,avatar_path,updated_at FROM contacts`); err == nil {
		for rows.Next() {
			var c StoredContact
			if rows.Scan(&c.ID, &c.Name, &c.Nick, &c.Subscription, &c.AvatarHash, &c.AvatarPath, &c.UpdatedAt) == nil {
				sc.UpsertContact(c)
			}
		}
		rows.Close()
	}
	if rows, err := db.Query(`SELECT chat, last_id, last_ts FROM mam_state`); err == nil {
		for rows.Next() {
			var chat, lastID string
			var lastTS int64
			if rows.Scan(&chat, &lastID, &lastTS) == nil && lastID != "" {
				sc.SetMAMState(chat, lastID, lastTS)
			}
		}
		rows.Close()
	}
}

func tableColumns(db *sql.DB, table string) map[string]bool {
	out := map[string]bool{}
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk) == nil {
			out[name] = true
		}
	}
	return out
}
