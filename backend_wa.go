package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// WABackend adapts *WA to the unified Backend interface with "wa:" ID scoping.
type WABackend struct {
	wa *WA
}

func NewWABackend(dataDir, cacheDir string, store *MsgStore, ui MultiUI, av *Avatars, links *Links) (*WABackend, error) {
	wa, err := NewWA(dataDir, cacheDir, store.Scope(ProtoWA), &ScopedUI{proto: ProtoWA, ui: ui})
	if err != nil {
		return nil, err
	}
	wa.avatars = av.Scope(ProtoWA)
	wa.links = links
	return &WABackend{wa: wa}, nil
}

func (b *WABackend) raw(chat string) string { _, r := splitChatID(chat); return r }
func (b *WABackend) pre(raw string) string  { return joinChatID(ProtoWA, raw) }

func (b *WABackend) ID() string    { return ProtoWA }
func (b *WABackend) Label() string { return protoLabel(ProtoWA) }
func (b *WABackend) Color() string { return protoColor(ProtoWA) }
func (b *WABackend) Caps() BackendCaps {
	return BackendCaps{QRLogin: true, LoadOlder: true, Groups: true}
}

func (b *WABackend) Start()                              { b.wa.Start() }
func (b *WABackend) Stop()                               { b.wa.Stop() }
func (b *WABackend) StartPairing()                       { b.wa.StartPairing() }
func (b *WABackend) LoginPassword(string, string) error  { return errors.New("WhatsApp uses QR linking") }
func (b *WABackend) Logout() {
	if b.wa.cli != nil && b.wa.cli.Store.ID != nil {
		_ = b.wa.cli.Logout(context.Background())
		b.wa.ui.LoggedOut()
	}
}
func (b *WABackend) IsConnected() bool { return b.wa.cli != nil && b.wa.cli.IsConnected() }
func (b *WABackend) IsLoggedIn() bool  { return b.wa.cli != nil && b.wa.cli.Store.ID != nil }
func (b *WABackend) AccountLabel() string {
	if b.wa.cli == nil || b.wa.cli.Store.ID == nil {
		return ""
	}
	if b.wa.cli.Store.PushName != "" {
		return b.wa.cli.Store.PushName + " (+" + b.wa.cli.Store.ID.User + ")"
	}
	return "+" + b.wa.cli.Store.ID.User
}

func (b *WABackend) SendText(chat, text, replyToID string, withPreview bool) error {
	return b.wa.SendText(b.raw(chat), text, replyToID, withPreview)
}
func (b *WABackend) SendFile(ctx context.Context, chat, path, caption, replyToID string, asFile bool) error {
	return b.wa.SendFile(ctx, b.raw(chat), path, caption, replyToID, asFile)
}
func (b *WABackend) Edit(chat, id, newText string) error { return b.wa.Edit(b.raw(chat), id, newText) }
func (b *WABackend) Revoke(chat, id string) error        { return b.wa.Revoke(b.raw(chat), id) }
func (b *WABackend) React(chat, id, emoji string) error  { return b.wa.React(b.raw(chat), id, emoji) }
func (b *WABackend) MarkRead(chat string)                { b.wa.MarkRead(b.raw(chat)) }
func (b *WABackend) Typing(chat string)                  { b.wa.Typing(b.raw(chat)) }
func (b *WABackend) Forward(srcChat, id string, dsts []string) error {
	rawDsts := make([]string, len(dsts))
	for i, d := range dsts {
		rawDsts[i] = b.raw(d)
	}
	return b.wa.Forward(b.raw(srcChat), id, rawDsts)
}

func (b *WABackend) DownloadMedia(ctx context.Context, chat, id string) (string, error) {
	return b.wa.DownloadMedia(ctx, b.raw(chat), id)
}
func (b *WABackend) AutoDownload(chat, id string) { b.wa.AutoDownload(b.raw(chat), id) }
func (b *WABackend) MediaInfo(chat, id string) (MediaInfo, bool) {
	return b.wa.MediaInfo(b.raw(chat), id)
}
func (b *WABackend) FetchAvatarBytes(ctx context.Context, chatID string) ([]byte, bool, error) {
	if !b.IsConnected() {
		return nil, false, errors.New("not connected")
	}
	j, err := types.ParseJID(b.raw(chatID))
	if err != nil {
		return nil, true, nil
	}
	info, err := b.wa.cli.GetProfilePictureInfo(ctx, j, &whatsmeow.GetProfilePictureParams{Preview: false})
	if err != nil && !errors.Is(err, whatsmeow.ErrProfilePictureNotSet) && !errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized) {
		if fb, ferr := b.wa.cli.GetProfilePictureInfo(ctx, j, &whatsmeow.GetProfilePictureParams{Preview: true}); ferr == nil && fb != nil && fb.URL != "" {
			info, err = fb, nil
		}
	}
	if errors.Is(err, whatsmeow.ErrProfilePictureNotSet) || errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized) || info == nil || info.URL == "" {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, errors.New(resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return data, false, err
}

func (b *WABackend) QuoteThumb(chat string, m Msg, videoFrame func(local string) string) (string, bool) {
	m.Chat = b.raw(m.Chat)
	return b.wa.QuoteThumb(b.raw(chat), m, videoFrame)
}

func (b *WABackend) DisplayName(chat string) string { return b.wa.DisplayName(b.raw(chat)) }
func (b *WABackend) Subtitle(chat string) string {
	raw := b.raw(chat)
	if strings.HasSuffix(raw, "@g.us") {
		return "Group"
	}
	user, _, _ := strings.Cut(raw, "@")
	if user != "" {
		return "+" + user
	}
	return raw
}
func (b *WABackend) PresenceText(chat string) (string, bool) {
	return b.wa.PresenceText(b.raw(chat))
}
func (b *WABackend) OwnChatID() string {
	if b.wa.cli == nil || b.wa.cli.Store.ID == nil {
		return ""
	}
	return b.pre(b.wa.cli.Store.ID.ToNonAD().String())
}
func (b *WABackend) OwnName() string { return b.wa.ownName() }
func (b *WABackend) OwnPhone() string {
	if b.wa.cli == nil || b.wa.cli.Store.ID == nil {
		return ""
	}
	return b.wa.cli.Store.ID.User
}
func (b *WABackend) IsNoteToSelf(string) bool { return false }

func (b *WABackend) Contacts() []Contact {
	raws := b.wa.Contacts()
	out := make([]Contact, 0, len(raws))
	for _, c := range raws {
		user, _, _ := strings.Cut(c.JID, "@")
		out = append(out, Contact{JID: b.pre(c.JID), Name: c.Name, Phone: user, Proto: ProtoWA})
	}
	return out
}

func (b *WABackend) CheckContact(query string) (string, error) {
	num := normalizeNumber(query, b.OwnPhone())
	if num == "" {
		return "", errors.New("not a valid phone number")
	}
	jid, err := b.wa.CheckNumber(num)
	if err != nil {
		return "", err
	}
	return b.pre(jid), nil
}

func (b *WABackend) Info(chat string) (ChatInfo, error) {
	info, err := b.wa.Info(b.raw(chat))
	for i := range info.Participants {
		info.Participants[i].JID = b.pre(info.Participants[i].JID)
	}
	return info, err
}

func (b *WABackend) GroupsInCommon(chat string) ([]CommonGroup, error) {
	gs, err := b.wa.GroupsInCommon(b.raw(chat))
	for i := range gs {
		gs[i].JID = b.pre(gs[i].JID)
	}
	return gs, err
}

func (b *WABackend) ContactDetails(chat string) []infoDetail {
	raw := b.raw(chat)
	var out []infoDetail
	saved, pushName := b.wa.ContactDetails(raw)
	if pushName != "" && pushName != b.wa.DisplayName(raw) {
		out = append(out, infoDetail{"Profile name", pushName})
	}
	if user, srv, ok := strings.Cut(raw, "@"); ok && srv == types.DefaultUserServer && user != "" {
		out = append(out, infoDetail{"Phone", "+" + user})
	}
	inBook := "No"
	if saved {
		inBook = "Yes"
	}
	out = append(out, infoDetail{"In your contacts", inBook})
	return out
}

func (b *WABackend) SetPinned(chat string, v bool) error     { return b.wa.SetPinned(b.raw(chat), v) }
func (b *WABackend) SetArchived(chat string, v bool) error   { return b.wa.SetArchived(b.raw(chat), v) }
func (b *WABackend) SetMuted(chat string, d time.Duration) error { return b.wa.SetMuted(b.raw(chat), d) }
func (b *WABackend) DeleteChat(chat string) error            { return b.wa.DeleteChat(b.raw(chat)) }
func (b *WABackend) SetExpireTimer(string, uint32) error     { return nil }
func (b *WABackend) SetEncrypted(string, bool) error         { return nil }
func (b *WABackend) RequestOlder(chat string)                { b.wa.RequestOlder(b.raw(chat)) }
