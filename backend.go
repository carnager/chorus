package main

import (
	"context"
	"strings"
	"time"
)

const (
	ProtoWA   = "wa"
	ProtoSig  = "sig"
	ProtoXMPP = "xmpp"
)

func splitChatID(id string) (proto, raw string) {
	p, r, ok := strings.Cut(id, ":")
	if ok && (p == ProtoWA || p == ProtoSig || p == ProtoXMPP) {
		return p, r
	}
	return "", id
}

func joinChatID(proto, raw string) string {
	if raw == "" || proto == "" {
		return raw
	}
	if p, _ := splitChatID(raw); p != "" {
		return raw
	}
	return proto + ":" + raw
}

func protoLabel(proto string) string {
	switch proto {
	case ProtoWA:
		return "WhatsApp"
	case ProtoSig:
		return "Signal"
	case ProtoXMPP:
		return "XMPP"
	default:
		return strings.ToUpper(proto)
	}
}

func protoShort(proto string) string {
	switch proto {
	case ProtoWA:
		return "WA"
	case ProtoSig:
		return "SIG"
	case ProtoXMPP:
		return "XMPP"
	default:
		return proto
	}
}

func protoColor(proto string) string {
	switch proto {
	case ProtoWA:
		return "#25d366"
	case ProtoSig:
		return "#3a76f0"
	case ProtoXMPP:
		return "#e88d2a"
	default:
		return "#6d5ce7"
	}
}

func isGroupChat(id string) bool {
	p, raw := splitChatID(id)
	switch p {
	case ProtoWA:
		return strings.HasSuffix(raw, "@g.us")
	case ProtoSig:
		return strings.HasPrefix(raw, "group:")
	default:
		return strings.HasPrefix(id, "group:") || strings.HasSuffix(id, "@g.us")
	}
}

// UI is the per-backend callback interface used by WA, Signal, and XMPP.
type UI interface {
	ShowQR(code string)
	ShowLogin(jid, errMsg string)
	LoggedIn()
	LoggedOut()
	Status(text string)
	Changed(chat string)
	PresenceChanged(chat string)
	Incoming(m Msg)
	ChatRemoved(chat string)
}

// MultiUI is implemented by App to receive protocol-tagged callbacks.
type MultiUI interface {
	ProtoShowQR(proto, code string)
	ProtoShowLogin(proto, jid, errMsg string)
	ProtoLoggedIn(proto string)
	ProtoLoggedOut(proto string)
	ProtoStatus(proto, text string)
	Changed(chat string)
	PresenceChanged(chat string)
	Incoming(m Msg)
	ChatRemoved(chat string)
}

// ScopedUI wraps MultiUI for a single protocol, automatically prefixing chat IDs.
type ScopedUI struct {
	proto string
	ui    MultiUI
}

func (s *ScopedUI) ShowQR(code string)           { s.ui.ProtoShowQR(s.proto, code) }
func (s *ScopedUI) ShowLogin(jid, errMsg string) { s.ui.ProtoShowLogin(s.proto, jid, errMsg) }
func (s *ScopedUI) LoggedIn()                    { s.ui.ProtoLoggedIn(s.proto) }
func (s *ScopedUI) LoggedOut()                   { s.ui.ProtoLoggedOut(s.proto) }
func (s *ScopedUI) Status(text string)           { s.ui.ProtoStatus(s.proto, text) }
func (s *ScopedUI) Changed(chat string) {
	if chat == "" || strings.HasPrefix(chat, "*") {
		s.ui.Changed(chat)
		return
	}
	s.ui.Changed(joinChatID(s.proto, chat))
}
func (s *ScopedUI) PresenceChanged(chat string) {
	if chat == "" {
		return
	}
	s.ui.PresenceChanged(joinChatID(s.proto, chat))
}
func (s *ScopedUI) ChatRemoved(chat string) {
	s.ui.ChatRemoved(joinChatID(s.proto, chat))
}
func (s *ScopedUI) Incoming(m Msg) {
	m.Chat = joinChatID(s.proto, m.Chat)
	if m.Sender != "" {
		m.Sender = joinChatID(s.proto, m.Sender)
	}
	s.ui.Incoming(m)
}

// BackendCaps declares which optional protocol features a backend supports.
type BackendCaps struct {
	QRLogin     bool `json:"qrLogin"`
	PassLogin   bool `json:"passLogin"`
	ExpireTimer bool `json:"expireTimer"`
	OMEMO       bool `json:"omemo"`
	LoadOlder   bool `json:"loadOlder"`
	Groups      bool `json:"groups"`
	GajimImport bool `json:"gajimImport"`
}

// AccountState summarizes a backend's connection status for the Accounts dialog.
type AccountState struct {
	ID        string      `json:"id"`
	Label     string      `json:"label"`
	Color     string      `json:"color"`
	Connected bool        `json:"connected"`
	LoggedIn  bool        `json:"loggedIn"`
	Account   string      `json:"account"`
	Status    string      `json:"status"`
	Caps      BackendCaps `json:"caps"`
}

// Contact represents a contact returned by a backend for search/switcher.
type Contact struct {
	JID      string // already protocol-prefixed when returned by Backend.Contacts()
	Name     string
	Phone    string
	Username string
	Proto    string
}

type Participant struct {
	JID   string
	Admin string
}

type ChatInfo struct {
	About        string
	Created      time.Time
	Participants []Participant
	Details      []infoDetail
}

type CommonGroup struct {
	JID     string
	Members int
}

// Backend is the unified interface implemented by WhatsApp, Signal, and XMPP.
// All chat/sender IDs passed to and returned from Backend methods are
// protocol-prefixed (e.g. "wa:...", "sig:...", "xmpp:...").
type Backend interface {
	ID() string
	Label() string
	Color() string
	Caps() BackendCaps

	Start()
	Stop()
	StartPairing()
	LoginPassword(jid, password string) error
	Logout()
	IsConnected() bool
	IsLoggedIn() bool
	AccountLabel() string

	SendText(chat, text, replyToID string, withPreview bool) error
	SendFile(ctx context.Context, chat, path, caption, replyToID string, asFile bool) error
	Edit(chat, id, newText string) error
	Revoke(chat, id string) error
	React(chat, id, emoji string) error
	MarkRead(chat string)
	Typing(chat string)
	Forward(srcChat, id string, dsts []string) error

	DownloadMedia(ctx context.Context, chat, id string) (string, error)
	AutoDownload(chat, id string)
	MediaInfo(chat, id string) (MediaInfo, bool)
	FetchAvatarBytes(ctx context.Context, chatID string) ([]byte, bool, error)
	QuoteThumb(chat string, m Msg, videoFrame func(local string) string) (string, bool)

	DisplayName(chat string) string
	Subtitle(chat string) string
	PresenceText(chat string) (string, bool)
	OwnChatID() string
	OwnName() string
	OwnPhone() string
	IsNoteToSelf(chat string) bool
	Contacts() []Contact
	CheckContact(query string) (string, error)
	Info(chat string) (ChatInfo, error)
	GroupsInCommon(chat string) ([]CommonGroup, error)
	ContactDetails(chat string) []infoDetail

	SetPinned(chat string, v bool) error
	SetArchived(chat string, v bool) error
	SetMuted(chat string, d time.Duration) error
	DeleteChat(chat string) error
	SetExpireTimer(chat string, seconds uint32) error
	SetEncrypted(chat string, enc bool) error
	RequestOlder(chat string)
}
