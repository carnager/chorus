package main

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode"
)

type switchItem struct {
	JID      string `json:"jid"`
	Name     string `json:"name"`
	Sub      string `json:"sub"`
	Avatar   string `json:"avatar"`
	Initials string `json:"initials"`
	Tint     string `json:"tint"`
	Unread   int    `json:"unread"`
	Contact  bool   `json:"contact"`
	Number   bool   `json:"number"`
	Archived bool   `json:"archived"`
	Proto    string `json:"proto"`
}

const switcherMax = 30

func matchScore(name, q string) int {
	n := strings.ToLower(name)
	switch {
	case strings.HasPrefix(n, q):
		return 0
	case wordPrefix(n, q):
		return 1
	case strings.Contains(n, q):
		return 2
	case subsequence(n, q):
		return 3
	}
	return -1
}

func wordPrefix(n, q string) bool {
	prev := ' '
	for i, r := range n {
		if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && (unicode.IsLetter(r) || unicode.IsDigit(r)) &&
			strings.HasPrefix(n[i:], q) {
			return true
		}
		prev = r
	}
	return false
}

func subsequence(n, q string) bool {
	qr := []rune(q)
	i := 0
	for _, r := range n {
		if i < len(qr) && r == qr[i] {
			i++
		}
	}
	return i == len(qr)
}

func (a *App) switcherItems(query string) []switchItem {
	q := strings.ToLower(strings.TrimSpace(query))
	rawQ := strings.TrimSpace(query)
	pq, isPhone := phoneQuery(q)
	num := ""
	if isPhone {
		num = normalizeNumber(q, a.anyOwnPhone())
	}
	uname, isUname := signalUsername(rawQ)
	typedJID := ""
	if isValidJID(q) {
		typedJID = bareJID(q)
	}

	score := func(name, jid, phone, username string) int {
		if isPhone {
			digits := strings.TrimPrefix(phone, "+")
			if pq != "" && strings.Contains(digits, pq) {
				return 0
			}
			return -1
		}
		if s := matchScore(name, q); s >= 0 {
			return s
		}
		if username != "" && strings.Contains(strings.ToLower(username), strings.TrimPrefix(q, "@")) {
			return 1
		}
		if s := matchScore(jid, q); s >= 0 {
			return s + 1
		}
		return -1
	}

	known := false
	chats := a.store.Chats()
	sort.SliceStable(chats, func(i, j int) bool { return chats[i].LastTS > chats[j].LastTS })

	type scored struct {
		it    switchItem
		score int
		order int
	}
	var out []scored
	have := map[string]bool{}
	for i, c := range chats {
		have[c.JID] = true
		p, raw := splitChatID(c.JID)
		name := a.chatTitle(c)
		var phone, username string
		if p == ProtoWA {
			phone, _, _ = strings.Cut(raw, "@")
		} else if !isGroupChat(c.JID) {
			if ct, ok := a.store.Contact(c.JID); ok {
				phone, username = ct.Phone, ct.Username
			}
		}
		sc := 0
		if q != "" {
			if sc = score(name, raw, phone, username); sc < 0 {
				continue
			}
			if typedJID != "" && p == ProtoXMPP && raw == typedJID {
				known, sc = true, -1
			}
			if num != "" && strings.TrimPrefix(phone, "+") == num && !isGroupChat(c.JID) {
				known, sc = true, -1
			}
			if isUname && strings.EqualFold(username, uname) {
				known, sc = true, -1
			}
		} else if c.JID == a.current {
			sc = 1
		}
		sub := protoLabel(p) + " · " + shortTime(c.LastTS)
		if isGroupChat(c.JID) {
			sub = protoLabel(p) + " Group · " + shortTime(c.LastTS)
		}
		out = append(out, scored{switchItem{JID: c.JID, Name: name, Sub: sub, Avatar: a.avatars.Get(c.JID),
			Initials: initials(name), Tint: nameColor(c.JID), Unread: c.Unread, Archived: c.Archived, Proto: p}, sc, i})
	}
	if q != "" {
		for i, ct := range a.contactList() {
			if have[ct.JID] {
				continue
			}
			p, raw := splitChatID(ct.JID)
			s := score(ct.Name, raw, ct.Phone, ct.Username)
			if s < 0 {
				continue
			}
			if typedJID != "" && p == ProtoXMPP && raw == typedJID {
				known, s = true, -1
			}
			sub := protoLabel(p)
			if ct.Username != "" {
				sub += " · @" + ct.Username
			} else if ct.Phone != "" {
				sub += " · +" + strings.TrimPrefix(ct.Phone, "+")
			} else if p == ProtoXMPP {
				sub += " · " + raw
			}
			out = append(out, scored{switchItem{JID: ct.JID, Name: ct.Name, Sub: sub, Avatar: a.avatars.Get(ct.JID),
				Initials: initials(ct.Name), Tint: nameColor(ct.JID), Contact: true, Proto: p}, s, len(chats) + i})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score < out[j].score
		}
		return out[i].order < out[j].order
	})
	items := make([]switchItem, 0, switcherMax)
	if !known {
		if typedJID != "" {
			items = append(items, switchItem{JID: ProtoXMPP + ":" + typedJID, Name: "XMPP: " + typedJID, Sub: "Start a new XMPP chat",
				Initials: "@", Tint: protoColor(ProtoXMPP), Number: true, Proto: ProtoXMPP})
		} else if isUname {
			items = append(items, switchItem{JID: ProtoSig + ":" + uname, Name: "Signal: @" + uname, Sub: "Find Signal username",
				Initials: "@", Tint: protoColor(ProtoSig), Number: true, Proto: ProtoSig})
		} else if num != "" {
			if a.isLoggedIn(ProtoWA) {
				items = append(items, switchItem{JID: ProtoWA + ":" + num, Name: "WhatsApp: +" + num, Sub: "Start WhatsApp chat",
					Initials: "+", Tint: protoColor(ProtoWA), Number: true, Proto: ProtoWA})
			}
			if a.isLoggedIn(ProtoSig) {
				items = append(items, switchItem{JID: ProtoSig + ":" + num, Name: "Signal: +" + num, Sub: "Start Signal chat",
					Initials: "+", Tint: protoColor(ProtoSig), Number: true, Proto: ProtoSig})
			}
		}
	}
	for _, s := range out {
		if len(items) == switcherMax {
			break
		}
		items = append(items, s.it)
	}
	return items
}

func (a *App) refreshSwitcher(query string) {
	b, _ := json.Marshal(a.switcherItems(query))
	a.set("switcherItems", string(b))
}
