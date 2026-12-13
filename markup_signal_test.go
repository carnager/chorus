package main

import (
	"strings"
	"testing"
)

func TestUTF16OffsetsWithEmoji(t *testing.T) {
	// "A" (1), " " (1), "👋" (2), " " (1), "hi" (2) => total 7 UTF-16 units
	s := "A 👋 hi"
	if got := utf16Len(s); got != 7 {
		t.Fatalf("utf16Len(%q) = %d, want 7", s, got)
	}
	st := markupStyle{codeBg: "#111", quoteBar: "#2c6bed", mention: "#5c94ff", spoilerBg: "#333"}
	ranges := []BodyRangeMeta{{Start: 5, Length: 2, Style: "bold"}}
	got := renderSignalMarkup(s, ranges, st, nil, "m1", nil)
	want := "A 👋 <b>hi</b>"
	if got != want {
		t.Fatalf("renderSignalMarkup = %q, want %q", got, want)
	}
}

func TestParseComposerMarkup(t *testing.T) {
	plain, ranges := parseComposerMarkup("Hi 👋 **bold** and *ital* and ~~gone~~ and `code` and ||secret||")
	wantPlain := "Hi 👋 bold and ital and gone and code and secret"
	if plain != wantPlain {
		t.Fatalf("plain = %q, want %q", plain, wantPlain)
	}
	if len(ranges) != 5 {
		t.Fatalf("len(ranges) = %d, want 5: %+v", len(ranges), ranges)
	}
	// Render back and verify exact formatting around emoji surrogate pairs!
	st := markupStyle{codeBg: "#111", quoteBar: "#2c6bed", mention: "#5c94ff", spoilerBg: "#333"}
	got := renderSignalMarkup(plain, ranges, st, nil, "m2", nil)
	for _, wantSub := range []string{
		"Hi 👋 <b>bold</b>",
		"<i>ital</i>",
		"<s>gone</s>",
		"&nbsp;code&nbsp;",
		`href="spoiler:m2:0"`,
	} {
		if !strings.Contains(got, wantSub) {
			t.Errorf("rendered %q missing %q", got, wantSub)
		}
	}

	// Reveal spoiler
	revealed := map[string]bool{"m2:0": true}
	gotRev := renderSignalMarkup(plain, ranges, st, nil, "m2", revealed)
	if !strings.Contains(gotRev, `color:inherit`) {
		t.Errorf("revealed spoiler missing color:inherit: %q", gotRev)
	}
}

func TestParseComposerNestedAndCodeProtection(t *testing.T) {
	plain, ranges := parseComposerMarkup("**bold *and italic*** and `**not bold**`")
	if plain != "bold and italic and **not bold**" {
		t.Fatalf("plain = %q", plain)
	}
	st := markupStyle{codeBg: "#111", quoteBar: "#2c6bed", mention: "#5c94ff", spoilerBg: "#333"}
	got := renderSignalMarkup(plain, ranges, st, nil, "m3", nil)
	if !strings.Contains(got, "<b>bold </b><i><b>and italic</b></i>") {
		t.Errorf("nested bold+italic unexpected: %q", got)
	}
	if !strings.Contains(got, "&nbsp;**not bold**&nbsp;") {
		t.Errorf("code protection failed: %q", got)
	}
}

func TestRenderSignalMentionsAndURLs(t *testing.T) {
	text := "Hey " + mentionPlaceholder + " check https://signal.org!"
	ranges := []BodyRangeMeta{{Start: 4, Length: 1, MentionACI: "11111111-1111-1111-1111-111111111111"}}
	st := markupStyle{codeBg: "#111", quoteBar: "#2c6bed", mention: "#5c94ff", spoilerBg: "#333"}
	got := renderSignalMarkup(text, ranges, st, func(aci string) string {
		if aci == "11111111-1111-1111-1111-111111111111" {
			return "Alice"
		}
		return ""
	}, "m4", nil)
	if !strings.Contains(got, `@Alice</b>`) {
		t.Errorf("mention not rendered: %q", got)
	}
	if !strings.Contains(got, `<a href="https://signal.org">https://signal.org</a>!`) {
		t.Errorf("url not linkified cleanly: %q", got)
	}
}

func TestRenderMalformedOffsetsDoNotPanic(t *testing.T) {
	st := markupStyle{codeBg: "#111", quoteBar: "#2c6bed", mention: "#5c94ff", spoilerBg: "#333"}
	// Start inside a surrogate pair and length past end of string
	got := renderSignalMarkup("👋hi", []BodyRangeMeta{{Start: 1, Length: 99, Style: "bold"}}, st, nil, "m5", nil)
	if !strings.Contains(got, "👋hi") {
		t.Fatalf("unexpected output: %q", got)
	}
}
