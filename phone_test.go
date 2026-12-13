package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeNumber(t *testing.T) {
	const de = "+4915112345678"
	for _, c := range []struct{ in, own, want string }{
		{"171 234 5678", de, "491712345678"},
		{"171-234-5678", de, "491712345678"},
		{"0171 / 234 56 78", de, "491712345678"},
		{"0171.234.5678", de, "491712345678"},
		{"(0171) 2345678", de, "491712345678"},
		{"+49 (0)171 2345678", de, "491712345678"},
		{"+49 171 2345678", de, "491712345678"},
		{"0049 171 2345678", de, "491712345678"},
		{"491712345678", de, "491712345678"},
		{"30 1234567", de, "49301234567"},
		{"+1 (555) 123–4567", de, "15551234567"},
		{"tel:+43 664 1234567", de, "436641234567"},
		{"555 123 4567", "15551234567", "15551234567"},
		{"1712345678", "", "1712345678"}, // own number unknown yet
		{"0171234567", "", "0171234567"},
		{"0171 234567", "12025550100", "1171234567"},
		{"0171 234567", "351912345678", "351171234567"},
		{"12345", de, ""},
		{"call 0171 234", de, ""},
		{"+49 171 abc", de, ""},
	} {
		if got := normalizeNumber(c.in, c.own); got != c.want {
			t.Errorf("normalizeNumber(%q, %q) = %q, want %q", c.in, c.own, got, c.want)
		}
	}
}

func TestSignalUsername(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"alice.01", "alice.01", true},
		{"@alice_smith.42", "alice_smith.42", true},
		{"  bob.123456789  ", "bob.123456789", true},
		{"https://signal.me/#eu/abcdefghijk1234567890", "https://signal.me/#eu/abcdefghijk1234567890", true},
		{"ab.01", "", false},     // too short (<3)
		{"alice.1", "", false},   // discriminator <2 digits
		{"alice", "", false},     // missing discriminator
		{"alice.01 ", "alice.01", true},
		{"0171.234.5678", "", false},
	} {
		got, ok := signalUsername(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("signalUsername(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestFormatNowPlaying(t *testing.T) {
	for _, c := range []struct{ artist, title, album, want string }{
		{"Dinosaur Jr.", "Blowin’ Up", "There Near", `🎶 Listening to **Dinosaur Jr.** – *Blowin’ Up* (from album "There Near")`},
		{"Artist", "Title", "", "🎶 Listening to **Artist** – *Title*"},
		{"", "Title", "", "🎶 Listening to *Title*"},
		{"A, B", "Two\nLines ", " Al\tbum ", `🎶 Listening to **A, B** – *Two Lines* (from album "Al bum")`},
		{"**NSYNC", "Bye*Bye", "", "🎶 Listening to **NSYNC – Bye*Bye"},
		{"Artist", "", "Album", ""},
	} {
		if got := formatNowPlaying(c.artist, c.title, c.album); got != c.want {
			t.Errorf("formatNowPlaying(%q, %q, %q) = %q, want %q", c.artist, c.title, c.album, got, c.want)
		}
	}
	if !isNowPlaying("/NP") || isNowPlaying("/np now") || isNowPlaying("np") {
		t.Error("isNowPlaying")
	}
}

func TestPhoneQuery(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"0171-234", "171234", true},
		{"+49 171", "49171", true},
		{"(0171) 23", "17123", true},
		{"12", "", false},
		{"anna", "", false},
		{"171 abc", "", false},
	} {
		got, ok := phoneQuery(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("phoneQuery(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestLocalCover(t *testing.T) {
	f := filepath.Join(t.TempDir(), "cover 1.png")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := localCover("file://" + strings.ReplaceAll(f, " ", "%20")); got != f {
		t.Errorf("localCover = %q, want %q", got, f)
	}
	for _, u := range []string{"", "https://example.com/cover.png", "file:///nonexistent/cover.png", "file://" + filepath.Dir(f)} {
		if got := localCover(u); got != "" {
			t.Errorf("localCover(%q) = %q, want empty", u, got)
		}
	}
}
