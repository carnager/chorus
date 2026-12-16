package main

import (
	"context"
	"encoding/xml"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"mellium.im/xmlstream"
	"mellium.im/xmpp/history"
	"mellium.im/xmpp/jid"
)

type xmppTestUI struct {
	UI
	incoming []Msg
}

func (u *xmppTestUI) Changed(string)         {}
func (u *xmppTestUI) PresenceChanged(string) {}
func (u *xmppTestUI) Incoming(m Msg)         { u.incoming = append(u.incoming, m) }

func TestXMPPReceive(t *testing.T) {
	db, err := OpenMsgStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ui := &xmppTestUI{}
	x := &XMPP{accountJID: jid.MustParse("me@example.org"), ui: ui, store: db.Scope(ProtoXMPP), presence: make(map[string]map[string]presenceInfo)}
	receive := func(raw string) {
		t.Helper()
		d := xml.NewDecoder(strings.NewReader(raw))
		tok, err := d.Token()
		if err != nil {
			t.Fatal(err)
		}
		start := tok.(xml.StartElement)
		// Session.Serve has already consumed the opening tag.
		stream := struct {
			xml.TokenReader
			*xml.Encoder
		}{xmlstream.InnerElement(d), xml.NewEncoder(io.Discard)}
		if err := x.handleStanza(context.Background(), stream, &start); err != nil {
			t.Fatal(err)
		}
	}
	const peer = "friend@example.org"
	receive(`<message xmlns="jabber:client" from="friend@example.org/mobile" id="live"><body>Hello</body></message>`)
	receive(`<message xmlns="jabber:client"><received xmlns="urn:xmpp:carbons:2"><forwarded xmlns="urn:xmpp:forward:0"><message xmlns="jabber:client" from="friend@example.org/mobile" id="copy"><body>Phone</body></message></forwarded></received></message>`)
	receive(`<message xmlns="jabber:client"><result xmlns="urn:xmpp:mam:2" id="archived"><forwarded xmlns="urn:xmpp:forward:0"><delay xmlns="urn:xmpp:delay" stamp="2026-12-15T10:00:00Z"/><message xmlns="jabber:client" from="friend@example.org/mobile" id="past"><body>Earlier</body></message></forwarded></result></message>`)
	for id, want := range map[string]string{"live": "Hello", "copy": "Phone", "past": "Earlier"} {
		if m, ok := x.store.Message(peer, id); !ok || m.Text != want {
			t.Errorf("%s: got %q, want %q", id, m.Text, want)
		}
	}
	if len(ui.incoming) != 2 {
		t.Errorf("got %d notifications, want 2", len(ui.incoming))
	}
	receive(`<presence xmlns="jabber:client" from="friend@example.org/mobile"><show>away</show></presence>`)
	if x.presence[peer]["mobile"].show != "away" {
		t.Error("missing presence")
	}
}

func TestXMPPArchiveRecovery(t *testing.T) {
	db, err := OpenMsgStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	x := &XMPP{accountJID: jid.MustParse("me@example.org"), store: db.Scope(ProtoXMPP)}
	x.store.SetMAMState("", "skipped", 100)
	var queries []history.Query
	fetch := func(q history.Query) (history.Result, error) {
		queries = append(queries, q)
		var result history.Result
		result.Set.Last = "first"
		if q.PageID != "" {
			result.Complete = true
			result.Set.Last = "second"
		}
		return result, nil
	}
	x.syncArchive(fetch)
	x.syncArchive(fetch)
	if len(queries) != 3 || queries[0].PageID != "" || queries[0].Start.IsZero() || queries[1].PageID != "first" || !queries[1].Start.Equal(queries[0].Start) || queries[2].PageID != "second" {
		t.Fatalf("unexpected archive queries: %+v", queries)
	}
}

func TestXMPPArchiveBeyondTenPages(t *testing.T) {
	db, err := OpenMsgStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	x := &XMPP{accountJID: jid.MustParse("me@example.org"), store: db.Scope(ProtoXMPP)}
	pages := 0
	x.syncArchive(func(q history.Query) (history.Result, error) {
		pages++
		if pages > 15 {
			t.Fatal("continued past complete page")
		}
		var res history.Result
		res.Set.Last = strconv.Itoa(pages)
		res.Complete = pages == 15
		return res, nil
	})
	if pages != 15 {
		t.Fatalf("stopped after %d pages", pages)
	}
	err = x.syncArchive(func(q history.Query) (history.Result, error) {
		pages++
		if pages > 16 || q.PageID != "15" {
			t.Fatalf("unexpected request %d after %q", pages, q.PageID)
		}
		var res history.Result
		res.Set.Last = q.PageID
		return res, nil
	})
	if err == nil {
		t.Fatal("incomplete sync with repeated cursor was reported as successful")
	}
}

func TestXMPPDecryptionFailure(t *testing.T) {
	db, err := OpenMsgStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ui := &xmppTestUI{}
	x := &XMPP{accountJID: jid.MustParse("me@example.org"), ui: ui, store: db.Scope(ProtoXMPP)}
	const peer = "friend@example.org"
	m := xmlMessageFull{ID: "locked", From: peer, Body: "fallback", Encrypted: &xmlOMEMOEncrypted{Payload: "!invalid!"}}
	x.processMessage(context.Background(), &m, "", 0, true, false)
	if _, ok := x.store.Message(peer, m.ID); ok {
		t.Fatal("old archive generated a placeholder")
	}
	x.processMessage(context.Background(), &m, "", 0, false, false)
	saved, ok := x.store.Message(peer, m.ID)
	if !ok || saved.Kind != "decrypt-error" || saved.Text == m.Body || len(ui.incoming) != 1 {
		t.Fatalf("missing live failure: %+v", saved)
	}
	saved.Kind, saved.Text = "", "recovered"
	if !x.store.recoverEncrypted(saved) || x.store.recoverEncrypted(saved) {
		t.Fatal("expected exactly one recovery")
	}
	if got, _ := x.store.Message(peer, m.ID); got.Text != "recovered" || got.Kind != "" {
		t.Fatalf("after recovery: %+v", got)
	}
}
