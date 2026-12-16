package main

import (
	"path/filepath"
	"strconv"
	"testing"
)

func TestFirstUnreadMatchesMessageOrder(t *testing.T) {
	s, err := OpenMsgStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const chat = "xmpp:demo@example.org"
	add := func(id string, sent uint64, mine, unread bool) {
		t.Helper()
		if !s.AddMessage(Msg{Chat: chat, ID: id, TS: 100, SentTS: sent, FromMe: mine, Text: id}, unread) {
			t.Fatalf("adding %s", id)
		}
	}
	add("old", 100001, false, false)
	add("first", 100002, false, true)
	add("sent", 100002, true, false)
	add("history", 100001, false, false)
	add("latest", 100002, false, true)
	if got := s.FirstUnread(chat, 2); got.ID != "first" || got.Depth != 3 {
		t.Fatalf("tied rows: %+v", got)
	}
	for i := 0; i < pageSize; i++ {
		add(strconv.Itoa(i), 100003, false, true)
	}
	got := s.FirstUnread(chat, pageSize+2)
	if got.ID != "first" || got.Depth != pageSize+3 {
		t.Fatalf("after arrivals: %+v", got)
	}
	if rows := s.Messages(chat, got.Depth); len(rows) != got.Depth || rows[0].ID != got.ID {
		t.Fatal("anchor does not match loaded history")
	}
	s.TakeUnread(chat)
	if got := s.FirstUnread(chat, 0); got != (FindHit{}) {
		t.Fatalf("read chat: %+v", got)
	}
	if got := s.FirstUnread(chat, pageSize+2); got.ID != "first" || got.Depth != pageSize+3 {
		t.Fatalf("imported count: %+v", got)
	}
}

func TestReadingValue(t *testing.T) {
	for raw, want := range map[string]int{"": 15, "bad": 15, "9": 12, "21": 21, "25": 24} {
		if got := readingValue(raw, 15, 12, 24); got != want {
			t.Errorf("%q: got %d, want %d", raw, got, want)
		}
	}
}
