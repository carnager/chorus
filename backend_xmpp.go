package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

// XMPPBackend adapts *XMPP to the unified Backend interface with "xmpp:" ID scoping.
type XMPPBackend struct {
	xmpp *XMPP
}

func NewXMPPBackend(dataDir, cacheDir string, store *MsgStore, ui MultiUI, av *Avatars, links *Links) (*XMPPBackend, error) {
	xc, err := NewXMPP(dataDir, cacheDir, store.Scope(ProtoXMPP), &ScopedUI{proto: ProtoXMPP, ui: ui})
	if err != nil {
		return nil, err
	}
	xc.avatars = av.Scope(ProtoXMPP)
	xc.links = links
	return &XMPPBackend{xmpp: xc}, nil
}

func (b *XMPPBackend) raw(chat string) string { _, r := splitChatID(chat); return r }
func (b *XMPPBackend) pre(raw string) string  { return joinChatID(ProtoXMPP, raw) }

func (b *XMPPBackend) ID() string    { return ProtoXMPP }
func (b *XMPPBackend) Label() string { return protoLabel(ProtoXMPP) }
func (b *XMPPBackend) Color() string { return protoColor(ProtoXMPP) }
func (b *XMPPBackend) Caps() BackendCaps {
	return BackendCaps{PassLogin: true, OMEMO: true, GajimImport: true}
}

func (b *XMPPBackend) Start() {
	// Only auto-connect if credentials are already saved (don't block other accounts with a login popup).
	if ac, err := LoadCredentials(b.xmpp.dataDir); err == nil && ac.JID != "" && ac.Password != "" {
		b.xmpp.Start()
	}
}
func (b *XMPPBackend) Stop()         { b.xmpp.Stop() }
func (b *XMPPBackend) StartPairing() { b.xmpp.ui.ShowLogin(b.xmpp.ownJID(), "") }
func (b *XMPPBackend) LoginPassword(jidStr, password string) error {
	return b.xmpp.Login(jidStr, password)
}
func (b *XMPPBackend) Logout()           { b.xmpp.Logout() }
func (b *XMPPBackend) IsConnected() bool { return b.xmpp.IsConnected() }
func (b *XMPPBackend) IsLoggedIn() bool {
	if b.xmpp.IsConnected() {
		return true
	}
	ac, err := LoadCredentials(b.xmpp.dataDir)
	return err == nil && ac.JID != "" && ac.Password != ""
}
func (b *XMPPBackend) AccountLabel() string { return b.xmpp.ownJID() }

func (b *XMPPBackend) SendText(chat, text, replyToID string, withPreview bool) error {
	return b.xmpp.SendText(b.raw(chat), text, replyToID, withPreview)
}
func (b *XMPPBackend) SendFile(ctx context.Context, chat, path, caption, replyToID string, asFile bool) error {
	return b.xmpp.SendFile(ctx, b.raw(chat), path, caption, replyToID, asFile)
}
func (b *XMPPBackend) Edit(chat, id, newText string) error {
	return b.xmpp.Edit(b.raw(chat), id, newText)
}
func (b *XMPPBackend) Revoke(chat, id string) error { return b.xmpp.Revoke(b.raw(chat), id) }
func (b *XMPPBackend) React(chat, id, emoji string) error {
	return b.xmpp.React(b.raw(chat), id, emoji)
}
func (b *XMPPBackend) MarkRead(chat string) { b.xmpp.MarkRead(b.raw(chat)) }
func (b *XMPPBackend) Typing(chat string)   { b.xmpp.Typing(b.raw(chat)) }
func (b *XMPPBackend) Forward(srcChat, id string, dsts []string) error {
	rawDsts := make([]string, len(dsts))
	for i, d := range dsts {
		rawDsts[i] = b.raw(d)
	}
	return b.xmpp.Forward(b.raw(srcChat), id, rawDsts)
}

func (b *XMPPBackend) DownloadMedia(ctx context.Context, chat, id string) (string, error) {
	return b.xmpp.DownloadMedia(ctx, b.raw(chat), id)
}
func (b *XMPPBackend) AutoDownload(chat, id string) { b.xmpp.AutoDownload(b.raw(chat), id) }
func (b *XMPPBackend) MediaInfo(chat, id string) (MediaInfo, bool) {
	return b.xmpp.MediaInfo(b.raw(chat), id)
}
func (b *XMPPBackend) FetchAvatarBytes(ctx context.Context, chatID string) ([]byte, bool, error) {
	return b.xmpp.FetchAvatarBytes(ctx, b.raw(chatID))
}
func (b *XMPPBackend) QuoteThumb(chat string, m Msg, videoFrame func(local string) string) (string, bool) {
	m.Chat = b.raw(m.Chat)
	return b.xmpp.QuoteThumb(b.raw(chat), m, videoFrame)
}

func (b *XMPPBackend) DisplayName(chat string) string { return b.xmpp.DisplayName(b.raw(chat)) }
func (b *XMPPBackend) Subtitle(chat string) string    { return b.xmpp.Subtitle(b.raw(chat)) }
func (b *XMPPBackend) PresenceText(chat string) (string, bool) {
	return b.xmpp.PresenceText(b.raw(chat))
}
func (b *XMPPBackend) OwnChatID() string {
	j := b.xmpp.ownJID()
	if j == "" {
		return ""
	}
	return b.pre(j)
}
func (b *XMPPBackend) OwnName() string         { return b.xmpp.ownName() }
func (b *XMPPBackend) OwnPhone() string        { return "" }
func (b *XMPPBackend) IsNoteToSelf(string) bool { return false }

func (b *XMPPBackend) Contacts() []Contact {
	raws := b.xmpp.Contacts()
	out := make([]Contact, 0, len(raws))
	for _, c := range raws {
		c.JID = b.pre(c.JID)
		c.Proto = ProtoXMPP
		out = append(out, c)
	}
	return out
}

func (b *XMPPBackend) CheckContact(query string) (string, error) {
	j := bareJID(query)
	if !isValidJID(j) {
		return "", errors.New("not a valid Jabber ID")
	}
	if err := b.xmpp.AddContact(j); err != nil {
		return "", err
	}
	return b.pre(j), nil
}

func (b *XMPPBackend) Info(string) (ChatInfo, error)          { return ChatInfo{}, nil }
func (b *XMPPBackend) GroupsInCommon(string) ([]CommonGroup, error) { return nil, nil }

func (b *XMPPBackend) ContactDetails(chat string) []infoDetail {
	raw := b.raw(chat)
	var out []infoDetail
	out = append(out, infoDetail{"Jabber ID", raw})
	if ct, ok := b.xmpp.store.Contact(raw); ok && ct.Subscription != "" {
		out = append(out, infoDetail{"Subscription", ct.Subscription})
	}
	encLabel := "OMEMO"
	if !b.xmpp.store.Encrypted(raw) {
		encLabel = "Plaintext (unencrypted)"
	}
	out = append(out, infoDetail{"Encryption", encLabel})
	if fps := b.xmpp.Fingerprints(raw); len(fps) > 0 {
		out = append(out, infoDetail{"OMEMO devices", strings.Join(fps, "\n")})
	}
	return out
}

func (b *XMPPBackend) SetPinned(chat string, v bool) error { return b.xmpp.SetPinned(b.raw(chat), v) }
func (b *XMPPBackend) SetArchived(chat string, v bool) error {
	return b.xmpp.SetArchived(b.raw(chat), v)
}
func (b *XMPPBackend) SetMuted(chat string, d time.Duration) error {
	return b.xmpp.SetMuted(b.raw(chat), d)
}
func (b *XMPPBackend) DeleteChat(chat string) error      { return b.xmpp.DeleteChat(b.raw(chat)) }
func (b *XMPPBackend) SetExpireTimer(string, uint32) error { return nil }
func (b *XMPPBackend) SetEncrypted(chat string, enc bool) error {
	b.xmpp.store.SetEncrypted(b.raw(chat), enc)
	b.xmpp.ui.Changed(b.raw(chat))
	return nil
}
func (b *XMPPBackend) RequestOlder(string) {}
