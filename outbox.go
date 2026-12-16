package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/mappu/miqt/qt6/mainthread"
)

// The UI thread owns the outbox. Each worker receives a snapshot. A retry is
// always explicit, since a disconnected client may have sent the message.
type outgoing struct {
	ID, Chat, Account, Text, File, Edits, Reply, Edit, Failure string
	Preview                                                    bool
}

type captionError struct{ error }

func (o outgoing) send(b Backend, cache string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("Send interrupted (%v)", r)
		}
	}()
	if b == nil || !b.IsConnected() {
		return errors.New("Offline. Retry when connected.")
	}
	if o.Account != "" && b.OwnChatID() != o.Account {
		return errors.New("Account changed. Switch back to the original account before retrying.")
	}
	if o.Edit != "" {
		return b.Edit(o.Chat, o.Edit, o.Text)
	}
	if o.File == "" {
		return b.SendText(o.Chat, o.Text, o.Reply, o.Preview)
	}
	path := o.File
	if o.Edits != "" {
		e, err := parseEdits(o.Edits)
		if err != nil {
			return err
		}
		if !e.empty() {
			path, err = renderEdits(path, e, cache)
			if err != nil {
				return err
			}
		}
	}
	return b.SendFile(o.Chat, path, o.Text, o.Reply)
}

func restoreOutbox(raw string) []outgoing {
	var items []outgoing
	if json.Unmarshal([]byte(raw), &items) != nil {
		return nil
	}
	for i := range items {
		if items[i].Failure == "" {
			items[i].Failure = "Send interrupted. Check the conversation before retrying."
		}
	}
	return items
}

func (a *App) updateOutbox() {
	data, _ := json.Marshal(a.outbox)
	a.store.SetSetting("outbox", string(data))
	a.showOutbox()
	a.markDirty("*outbox")
}

func (a *App) showOutbox() {
	type entry struct {
		ID, Label, Text, Failure string
		File                     bool
	}
	items := []entry{}
	for _, o := range a.outbox {
		if o.Chat != a.current {
			continue
		}
		label := o.Text
		if o.File != "" {
			label = filepath.Base(o.File)
		} else if o.Edit != "" {
			label = "Edit · " + label
		}
		items = append(items, entry{o.ID, label, o.Text, o.Failure, o.File != ""})
	}
	data, _ := json.Marshal(items)
	a.set("outboxJSON", string(data))
}

func (a *App) enqueue(o outgoing) {
	o.ID = uuid.NewString()
	if b := a.backendFor(o.Chat); b != nil {
		o.Account = b.OwnChatID()
	}
	a.outbox = append(a.outbox, o)
	a.startSend(o)
}

func (a *App) startSend(o outgoing) {
	a.updateOutbox()
	b := a.backendFor(o.Chat)
	go func() {
		err := o.send(b, a.cacheDir)
		mainthread.Start(func() {
			for i, item := range a.outbox {
				if item.ID != o.ID {
					continue
				}
				if err == nil {
					a.outbox = append(a.outbox[:i], a.outbox[i+1:]...)
				} else {
					a.outbox[i].Failure = err.Error()
					// WhatsApp audio captions are separate messages. Never resend the audio.
					var caption captionError
					if errors.As(err, &caption) {
						a.outbox[i].File, a.outbox[i].Edits, a.outbox[i].Reply = "", "", ""
						a.outbox[i].Failure = "Audio sent. Caption failed. " + err.Error()
					}
				}
				a.updateOutbox()
				return
			}
		})
	}()
}

func (a *App) outboxAction(id, action, text string) {
	for i := range a.outbox {
		o := &a.outbox[i]
		if o.ID != id || o.Chat != a.current || o.Failure == "" {
			continue
		}
		switch action {
		case "discard":
			a.outbox = append(a.outbox[:i], a.outbox[i+1:]...)
			a.updateOutbox()
		case "retry", "edit", "save":
			if action != "retry" {
				if text == "" && o.File == "" {
					return
				}
				o.Text = text
				if action == "save" {
					a.updateOutbox()
					return
				}
			}
			o.Failure = ""
			a.startSend(*o)
		}
		return
	}
}
