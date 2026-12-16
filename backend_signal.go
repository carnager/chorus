package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

// SignalBackend adapts *Signal to the unified Backend interface with "sig:" ID scoping.
type SignalBackend struct {
	sig *Signal
}

func NewSignalBackend(dataDir, cacheDir string, store *MsgStore, ui MultiUI, av *Avatars, links *Links) (*SignalBackend, error) {
	sig, err := NewSignal(dataDir, cacheDir, store.Scope(ProtoSig), &ScopedUI{proto: ProtoSig, ui: ui})
	if err != nil {
		return nil, err
	}
	sig.avatars = av.Scope(ProtoSig)
	sig.links = links
	return &SignalBackend{sig: sig}, nil
}

func (b *SignalBackend) raw(chat string) string { _, r := splitChatID(chat); return r }
func (b *SignalBackend) pre(raw string) string  { return joinChatID(ProtoSig, raw) }

func (b *SignalBackend) ID() string    { return ProtoSig }
func (b *SignalBackend) Label() string { return protoLabel(ProtoSig) }
func (b *SignalBackend) Color() string { return protoColor(ProtoSig) }
func (b *SignalBackend) Caps() BackendCaps {
	return BackendCaps{QRLogin: true, ExpireTimer: true, Groups: true}
}

func (b *SignalBackend) Start()                             { b.sig.Start() }
func (b *SignalBackend) Stop()                              { b.sig.Stop() }
func (b *SignalBackend) StartPairing()                      { b.sig.StartPairing() }
func (b *SignalBackend) LoginPassword(string, string) error { return errors.New("Signal uses QR linking") }
func (b *SignalBackend) Logout() {
	b.sig.Stop()
	b.sig.ui.LoggedOut()
}
func (b *SignalBackend) IsConnected() bool { return b.sig.IsConnected() }
func (b *SignalBackend) IsLoggedIn() bool  { return b.sig.client() != nil }
func (b *SignalBackend) AccountLabel() string {
	if b.sig.client() == nil {
		return ""
	}
	if p := b.sig.ownPhone(); p != "" {
		return p
	}
	return b.sig.ownName()
}

func (b *SignalBackend) SendText(chat, text, replyToID string, withPreview bool) error {
	return b.sig.SendText(b.raw(chat), text, replyToID, withPreview)
}
func (b *SignalBackend) SendFile(ctx context.Context, chat, path, caption, replyToID string, asFile bool) error {
	return b.sig.SendFile(ctx, b.raw(chat), path, caption, replyToID, asFile)
}
func (b *SignalBackend) Edit(chat, id, newText string) error { return b.sig.Edit(b.raw(chat), id, newText) }
func (b *SignalBackend) Revoke(chat, id string) error        { return b.sig.Revoke(b.raw(chat), id) }
func (b *SignalBackend) React(chat, id, emoji string) error  { return b.sig.React(b.raw(chat), id, emoji) }
func (b *SignalBackend) MarkRead(chat string)                { b.sig.MarkRead(b.raw(chat)) }
func (b *SignalBackend) Typing(chat string)                  { b.sig.Typing(b.raw(chat)) }
func (b *SignalBackend) Forward(srcChat, id string, dsts []string) error {
	rawDsts := make([]string, len(dsts))
	for i, d := range dsts {
		rawDsts[i] = b.raw(d)
	}
	return b.sig.Forward(b.raw(srcChat), id, rawDsts)
}

func (b *SignalBackend) DownloadMedia(ctx context.Context, chat, id string) (string, error) {
	return b.sig.DownloadMedia(ctx, b.raw(chat), id)
}
func (b *SignalBackend) AutoDownload(chat, id string) { b.sig.AutoDownload(b.raw(chat), id) }
func (b *SignalBackend) MediaInfo(chat, id string) (MediaInfo, bool) {
	return b.sig.MediaInfo(b.raw(chat), id)
}
func (b *SignalBackend) FetchAvatarBytes(ctx context.Context, chatID string) ([]byte, bool, error) {
	return b.sig.FetchAvatarBytes(ctx, b.raw(chatID))
}
func (b *SignalBackend) QuoteThumb(chat string, m Msg, videoFrame func(local string) string) (string, bool) {
	m.Chat = b.raw(m.Chat)
	return b.sig.QuoteThumb(b.raw(chat), m, videoFrame)
}

func (b *SignalBackend) DisplayName(chat string) string { return b.sig.DisplayName(b.raw(chat)) }
func (b *SignalBackend) Subtitle(chat string) string    { return b.sig.Subtitle(b.raw(chat)) }
func (b *SignalBackend) PresenceText(chat string) (string, bool) {
	return b.sig.PresenceText(b.raw(chat))
}
func (b *SignalBackend) OwnChatID() string {
	id := b.sig.ownChatID()
	if id == "" {
		return ""
	}
	return b.pre(id)
}
func (b *SignalBackend) OwnName() string             { return b.sig.ownName() }
func (b *SignalBackend) OwnPhone() string            { return b.sig.ownPhone() }
func (b *SignalBackend) IsNoteToSelf(chat string) bool { return b.sig.IsNoteToSelf(b.raw(chat)) }

func (b *SignalBackend) Contacts() []Contact {
	raws := b.sig.Contacts()
	out := make([]Contact, 0, len(raws))
	for _, c := range raws {
		c.JID = b.pre(c.JID)
		c.Proto = ProtoSig
		out = append(out, c)
	}
	return out
}

func (b *SignalBackend) CheckContact(query string) (string, error) {
	jid, err := b.sig.CheckContact(query)
	if err != nil {
		return "", err
	}
	return b.pre(jid), nil
}

func (b *SignalBackend) Info(chat string) (ChatInfo, error) {
	info, err := b.sig.Info(b.raw(chat))
	for i := range info.Participants {
		info.Participants[i].JID = b.pre(info.Participants[i].JID)
	}
	return info, err
}

func (b *SignalBackend) GroupsInCommon(chat string) ([]CommonGroup, error) {
	gs, err := b.sig.GroupsInCommon(b.raw(chat))
	for i := range gs {
		gs[i].JID = b.pre(gs[i].JID)
	}
	return gs, err
}

func (b *SignalBackend) ContactDetails(chat string) []infoDetail {
	raw := b.raw(chat)
	var out []infoDetail
	if b.sig.IsNoteToSelf(raw) {
		return out
	}
	saved, profName, phone, username := b.sig.ContactDetails(raw)
	if profName != "" && profName != b.sig.DisplayName(raw) {
		out = append(out, infoDetail{"Profile name", profName})
	}
	if username != "" {
		out = append(out, infoDetail{"Username", "@" + strings.TrimPrefix(username, "@")})
	}
	if phone != "" {
		out = append(out, infoDetail{"Phone", phone})
	}
	inBook := "No"
	if saved {
		inBook = "Yes"
	}
	out = append(out, infoDetail{"In your contacts", inBook})
	return out
}

func (b *SignalBackend) SetPinned(chat string, v bool) error { return b.sig.SetPinned(b.raw(chat), v) }
func (b *SignalBackend) SetArchived(chat string, v bool) error {
	return b.sig.SetArchived(b.raw(chat), v)
}
func (b *SignalBackend) SetMuted(chat string, d time.Duration) error {
	return b.sig.SetMuted(b.raw(chat), d)
}
func (b *SignalBackend) DeleteChat(chat string) error { return b.sig.DeleteChat(b.raw(chat)) }
func (b *SignalBackend) SetExpireTimer(chat string, seconds uint32) error {
	return b.sig.SetExpireTimer(b.raw(chat), seconds)
}
func (b *SignalBackend) SetEncrypted(string, bool) error { return nil }
func (b *SignalBackend) RequestOlder(string)             {}
