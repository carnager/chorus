package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestScopedStoreMultiProtocolIsolation(t *testing.T) {
	dir := t.TempDir()
	ms, err := OpenMsgStore(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()

	wa := ms.Scope(ProtoWA)
	sig := ms.Scope(ProtoSig)
	xm := ms.Scope(ProtoXMPP)

	wa.AddMessage(Msg{Chat: "123@s.whatsapp.net", ID: "m1", Sender: "123@s.whatsapp.net", Text: "wa hello", TS: 100}, false)
	sig.AddMessage(Msg{Chat: "uuid-1", ID: "m1", Sender: "uuid-1", Text: "sig hello", TS: 200}, false)
	xm.AddMessage(Msg{Chat: "alice@example.org", ID: "m1", Sender: "alice@example.org", Text: "xmpp hello", TS: 300}, false)

	// Unified store sees all three with protocol prefixes.
	chats := ms.Chats()
	if len(chats) != 3 {
		t.Fatalf("expected 3 unified chats, got %d", len(chats))
	}
	if chats[0].JID != "xmpp:alice@example.org" || chats[1].JID != "sig:uuid-1" || chats[2].JID != "wa:123@s.whatsapp.net" {
		t.Fatalf("unexpected unified chat order/ids: %+v", chats)
	}

	// Each ScopedStore only sees its own unprefixed IDs.
	if got, ok := wa.Message("123@s.whatsapp.net", "m1"); !ok || got.Chat != "123@s.whatsapp.net" || got.Text != "wa hello" {
		t.Fatalf("wa scoped message mismatch: ok=%v %+v", ok, got)
	}
	if got, ok := sig.Message("uuid-1", "m1"); !ok || got.Chat != "uuid-1" || got.Text != "sig hello" {
		t.Fatalf("sig scoped message mismatch: ok=%v %+v", ok, got)
	}
	if got, ok := xm.Message("alice@example.org", "m1"); !ok || got.Chat != "alice@example.org" || got.Text != "xmpp hello" {
		t.Fatalf("xmpp scoped message mismatch: ok=%v %+v", ok, got)
	}

	// Group detection across protocols.
	if !isGroupChat("wa:12345@g.us") || isGroupChat("wa:12345@s.whatsapp.net") {
		t.Fatal("wa group detection failed")
	}
	if !isGroupChat("sig:group:abcd") || isGroupChat("sig:uuid-1") {
		t.Fatal("sig group detection failed")
	}
	if isGroupChat("xmpp:alice@example.org") {
		t.Fatal("xmpp 1:1 should not be group")
	}
}

func TestMigrateExistingClients(t *testing.T) {
	home := t.TempDir()
	dataRoot := filepath.Join(home, "data")
	cacheRoot := filepath.Join(home, "cache")
	t.Setenv("XDG_DATA_HOME", dataRoot)
	t.Setenv("XDG_CACHE_HOME", cacheRoot)

	// Create mock Stanza store with one chat & message.
	stanzaDir := filepath.Join(dataRoot, "stanza")
	if err := os.MkdirAll(stanzaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stanzaDB, err := sql.Open("sqlite3", filepath.Join(stanzaDir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = stanzaDB.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_ts INTEGER, last_text TEXT, last_kind TEXT, last_from_me INTEGER, unread INTEGER, pinned INTEGER, mute_until INTEGER, archived INTEGER, encrypted INTEGER);
		CREATE TABLE messages (chat TEXT, id TEXT, sender TEXT, sender_name TEXT, from_me INTEGER, text TEXT, ts INTEGER, status INTEGER, kind TEXT, media TEXT, quote_id TEXT, quote_sender TEXT, quote_text TEXT, reactions TEXT, edited INTEGER, deleted INTEGER, forwarded INTEGER, meta TEXT, stanza_id TEXT, encrypted INTEGER, PRIMARY KEY (chat, id));
		INSERT INTO chats VALUES ('bob@example.org', 'Bob', 500, 'hi from stanza', '', 0, 1, 0, 0, 0, 1);
		INSERT INTO messages VALUES ('bob@example.org', 'st1', 'bob@example.org', 'Bob', 0, 'hi from stanza', 500, 0, '', '', '', '', '', '', 0, 0, 0, '{}', 'st1', 1);
	`)
	stanzaDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	chorusData := filepath.Join(dataRoot, "chorus")
	chorusCache := filepath.Join(cacheRoot, "chorus")
	if err := os.MkdirAll(chorusData, 0o700); err != nil {
		t.Fatal(err)
	}
	ms, err := OpenMsgStore(filepath.Join(chorusData, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()

	res, err := MigrateExistingClients(ms, chorusData, chorusCache)
	if err != nil {
		t.Fatal(err)
	}
	if res.XMPPMessages != 1 {
		t.Fatalf("expected 1 migrated XMPP message, got %+v", res)
	}
	msgs := ms.Messages("xmpp:bob@example.org", 10)
	if len(msgs) != 1 || msgs[0].Text != "hi from stanza" {
		t.Fatalf("migrated message mismatch: %+v", msgs)
	}
}
