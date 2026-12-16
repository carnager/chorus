package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestDroppedFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "one # & 100%.wav")
	if err := os.WriteFile(path, []byte("demo"), 0600); err != nil {
		t.Fatal(err)
	}
	file := (&url.URL{Scheme: "file", Path: path}).String()
	raw, _ := json.Marshal([]string{file})
	got, err := droppedFiles(string(raw))
	if err != nil || len(got) != 1 || localPath(got[0]) != path {
		t.Fatalf("drop: %v %v", got, err)
	}
	for _, bad := range []string{"", "https://example.org/song", "file://other-host" + path, "file:///missing-file", "file://" + dir, "file:///bad%xx", "relative"} {
		mixed, _ := json.Marshal([]string{file, bad})
		if files, err := droppedFiles(string(mixed)); err == nil || files != nil {
			t.Errorf("accepted mixed drop containing %q", bad)
		}
	}
}

type archiveRecorder struct {
	Backend
	owner   string
	actions []string
}

func (b *archiveRecorder) OwnChatID() string { return b.owner }
func (b *archiveRecorder) SetArchived(_ string, archive bool) error {
	action := "unarchive"
	if archive {
		action = "archive"
	}
	b.actions = append(b.actions, action)
	return nil
}
func (b *archiveRecorder) SetPinned(_ string, pin bool) error {
	if pin {
		b.actions = append(b.actions, "pin")
	}
	return nil
}

func TestUndoArchive(t *testing.T) {
	store, err := OpenMsgStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a := App{store: store}
	b := &archiveRecorder{owner: "wa:me"}
	const chat = "wa:example"
	store.UpsertChat(chat, "Test", 100, 0)
	before := Chat{JID: chat, Pinned: true}
	after := Chat{JID: chat, Archived: true}
	if a.restoreArchive(b, b.owner, before, after) == nil {
		t.Fatal("overrode a subsequent archive change")
	}
	store.SetArchived(chat, true)
	if a.restoreArchive(b, "wa:other", before, after) == nil || len(b.actions) != 0 {
		t.Fatal("acted on another account")
	}
	if err := a.restoreArchive(b, b.owner, before, after); err != nil {
		t.Fatal(err)
	}
	if len(b.actions) != 2 || b.actions[0] != "unarchive" || b.actions[1] != "pin" {
		t.Fatalf("restore pin: %v", b.actions)
	}
	b.actions = nil
	after.Pinned = true
	if err := a.restoreArchive(b, b.owner, before, after); err != nil || len(b.actions) != 1 {
		t.Fatalf("unchanged pin: %v %v", b.actions, err)
	}
	store.RemoveChat(chat, 100, false)
	if a.restoreArchive(b, b.owner, before, after) == nil {
		t.Fatal("restored a removed chat")
	}
}
