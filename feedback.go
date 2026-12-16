package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/mappu/miqt/qt6/mainthread"
)

// Only the most recent reversible action is retained, on the UI thread.
// The notice timeout, dismissal and chat removal all release the snapshot.
func (a *App) offerUndo(chat, label string, undo func()) {
	a.undoChat, a.undoAction = chat, undo
	a.set("undoText", "")
	a.set("undoText", label)
}

func (a *App) finishUndo(restore bool) {
	undo := a.undoAction
	a.undoChat, a.undoAction = "", nil
	a.set("undoText", "")
	if restore && undo != nil {
		undo()
	}
}

func (a *App) archive(chat string, archive bool) {
	b := a.backendFor(chat)
	before, ok := a.store.Chat(chat)
	if !ok || b == nil || before.Archived == archive {
		return
	}
	account := b.OwnChatID()
	a.async("Archive", func() error {
		if err := b.SetArchived(chat, archive); err != nil {
			return err
		}
		mainthread.Start(func() {
			after, ok := a.store.Chat(chat)
			if !ok || after.Archived != archive {
				return
			}
			label := "Chat unarchived"
			if archive {
				label = "Chat archived"
				if a.current == chat {
					a.closeChat()
				}
			}
			a.offerUndo(chat, label, func() {
				a.async("Undo archive", func() error {
					if err := a.restoreArchive(b, account, before, after); err != nil {
						return err
					}
					a.Status("Archive change undone")
					return nil
				})
			})
		})
		return nil
	})
}

func (a *App) restoreArchive(b Backend, account string, before, after Chat) error {
	chat := before.JID
	current, ok := a.store.Chat(chat)
	if !ok || current.Archived != after.Archived || account != b.OwnChatID() {
		return errors.New("chat or account changed")
	}
	if err := b.SetArchived(chat, before.Archived); err != nil {
		return err
	}
	// Signal and WhatsApp clear the pin on archive. XMPP keeps it.
	if before.Pinned && !after.Pinned {
		if err := b.SetPinned(chat, true); err != nil {
			return fmt.Errorf("chat restored, but the pin could not be restored: %w", err)
		}
	}
	return nil
}

// Reject the entire drop if any entry is remote, missing or a directory.
// Only local files may reach the editor and attachment preview pipeline.
func droppedFiles(raw string) ([]string, error) {
	var files []string
	if json.Unmarshal([]byte(raw), &files) != nil || len(files) == 0 {
		return nil, errors.New("Drop local files to attach them")
	}
	for i, entry := range files {
		u, err := url.Parse(entry)
		if err != nil || u.Scheme != "file" || u.User != nil || (u.Host != "" && u.Host != "localhost") || !filepath.IsAbs(u.Path) || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("Only local files can be attached")
		}
		info, err := os.Stat(u.Path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("Choose existing files, not folders")
		}
		files[i] = (&url.URL{Scheme: "file", Path: u.Path}).String()
	}
	return files, nil
}

func (a *App) handleDrop(chat, raw string) {
	go func() {
		files, err := droppedFiles(raw)
		if err != nil {
			a.statusError(err.Error())
			return
		}
		data, _ := json.Marshal(files)
		mainthread.Start(func() {
			if chat == "" || a.current != chat {
				a.statusError("Chat changed. Drop the files again.")
				return
			}
			a.set("droppedFiles", string(data))
			a.set("droppedFiles", "")
		})
	}()
}
