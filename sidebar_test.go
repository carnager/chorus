package main

import "testing"

func TestSidebarFilters(t *testing.T) {
	group := Chat{JID: "wa:123@g.us", Unread: 2}
	direct := Chat{JID: "wa:123@s.whatsapp.net"}
	signal := Chat{JID: "sig:group:test", Unread: 1}
	archived := Chat{JID: "xmpp:demo@example.org", Unread: 1, Archived: true}
	for _, tc := range []struct {
		name             string
		filter           sidebarFilter
		chat             Chat
		listed, searched bool
	}{
		{"active", sidebarFilter{}, direct, true, true},
		{"global archive result", sidebarFilter{}, archived, false, true},
		{"archive only", sidebarFilter{archived: true}, archived, true, true},
		{"exclude active from archive", sidebarFilter{archived: true}, direct, false, false},
		{"archived unread", sidebarFilter{category: "unread"}, archived, false, false},
		{"unread from selected service", sidebarFilter{category: "unread", protocol: ProtoWA}, group, true, true},
		{"read", sidebarFilter{category: "unread", protocol: ProtoWA}, direct, false, false},
		{"other service", sidebarFilter{category: "groups", protocol: ProtoWA}, signal, false, false},
		{"signal group", sidebarFilter{category: "groups"}, signal, true, true},
		{"direct", sidebarFilter{category: "groups"}, direct, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.filter.allowsChat(tc.chat, false) != tc.listed || tc.filter.allowsChat(tc.chat, true) != tc.searched {
				t.Errorf("unexpected visibility for %s with %+v", tc.chat.JID, tc.filter)
			}
		})
	}
}
