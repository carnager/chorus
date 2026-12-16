package main

import (
	"context"
	"encoding/json"
	"testing"
)

type sendRecorder struct {
	Backend
	online bool
	calls  []outgoing
}

func (b *sendRecorder) IsConnected() bool { return b.online }
func (b *sendRecorder) OwnChatID() string { return "wa:me" }
func (b *sendRecorder) SendText(chat, text, reply string, preview bool) error {
	b.calls = append(b.calls, outgoing{Chat: chat, Text: text, Reply: reply, Preview: preview})
	return nil
}
func (b *sendRecorder) SendFile(ctx context.Context, chat, path, text, reply string, asFile bool) error {
	b.calls = append(b.calls, outgoing{Chat: chat, File: path, AsFile: asFile, Text: text, Reply: reply})
	return nil
}
func (b *sendRecorder) Edit(chat, id, text string) error {
	b.calls = append(b.calls, outgoing{Chat: chat, Edit: id, Text: text})
	return nil
}
func TestOutboxRecovery(t *testing.T) {
	jobs := []outgoing{
		{ID: "1", Chat: "wa:a", Text: "hello", Reply: "r1", Preview: true, Account: "wa:me"},
		{ID: "2", Chat: "wa:b", AsFile: true, File: "/tmp/file.wav", Text: "caption", Reply: "r2", Failure: "upload failed"},
		{ID: "3", Chat: "wa:a", Edit: "m1", Text: "updated"},
	}
	data, _ := json.Marshal(jobs)
	restored := restoreOutbox(string(data))
	if len(restored) != 3 || restored[0].Failure == "" || restored[1].Failure != "upload failed" || restored[2].Failure == "" {
		t.Fatalf("incorrect failure state: %+v", restored)
	}
	b := &sendRecorder{}
	if restored[0].send(context.Background(), b, "") == nil || len(b.calls) != 0 {
		t.Fatal("offline send attempted")
	}
	b.online = true
	other := jobs[0]
	other.Account = "wa:someoneElse"
	if other.send(context.Background(), b, "") == nil || len(b.calls) != 0 {
		t.Fatal("send from a different account")
	}
	for i, o := range restored {
		if err := o.send(context.Background(), b, ""); err != nil {
			t.Fatal(err)
		}
		want := jobs[i]
		want.ID, want.Failure, want.Account = "", "", ""
		if b.calls[i] != want {
			t.Errorf("retry %d: got %+v, want %+v", i, b.calls[i], want)
		}
	}
}
