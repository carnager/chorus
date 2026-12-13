package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"testing"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 120, G: 180, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAvatarsUpgradeLegacyLowResWA(t *testing.T) {
	dir := t.TempDir()
	av := NewAvatars(dir)
	chatID := "wa:12345@s.whatsapp.net"

	// Seed a legacy 96x96 preview avatar on disk alongside a 640x640 _full.png.
	if err := os.WriteFile(av.path(chatID), makeTestPNG(t, 96, 96), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(av.fullPath(chatID), makeTestPNG(t, 640, 640), 0o600); err != nil {
		t.Fatal(err)
	}

	if u := av.Get(chatID); u == "" {
		t.Fatal("expected cached avatar URL")
	}
	if w, h := avatarDim(av.path(chatID)); w != 640 || h != 640 {
		t.Fatalf("expected promoted 640x640 avatar, got %dx%d", w, h)
	}

	// Seed another chat with only a 96x96 preview and verify Full() refetches and upgrades both files.
	chatID2 := "wa:67890@s.whatsapp.net"
	small := makeTestPNG(t, 96, 96)
	large := makeTestPNG(t, 640, 640)
	_ = os.WriteFile(av.path(chatID2), small, 0o600)
	_ = os.WriteFile(av.fullPath(chatID2), small, 0o600)
	_ = os.WriteFile(av.originalPath(chatID2), small, 0o600)

	called := 0
	av.fetchFn = func(_ context.Context, id string) ([]byte, bool, error) {
		called++
		return large, false, nil
	}

	p, err := av.Full(chatID2)
	if err != nil || p == "" {
		t.Fatalf("Full() failed: p=%q err=%v", p, err)
	}
	if called != 1 {
		t.Fatalf("expected 1 refetch, got %d", called)
	}
	if w, h := avatarDim(av.fullPath(chatID2)); w != 640 || h != 640 {
		t.Fatalf("expected 640x640 full avatar, got %dx%d", w, h)
	}
	if w, h := avatarDim(av.path(chatID2)); w != 640 || h != 640 {
		t.Fatalf("expected 640x640 base avatar, got %dx%d", w, h)
	}
}
