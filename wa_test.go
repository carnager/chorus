package main

import (
	"net/http"
	"testing"

	"go.mau.fi/whatsmeow"
)

func TestWAUploadType(t *testing.T) {
	for mime, want := range map[string]whatsmeow.MediaType{
		"audio/wav":       whatsmeow.MediaDocument,
		"audio/x-wav":     whatsmeow.MediaDocument,
		"audio/wave":      whatsmeow.MediaDocument,
		"audio/vnd.wave":  whatsmeow.MediaDocument,
		"audio/mpeg":      whatsmeow.MediaAudio,
		"audio/ogg":       whatsmeow.MediaAudio,
		"image/png":       whatsmeow.MediaImage,
		"video/mp4":       whatsmeow.MediaVideo,
		"application/pdf": whatsmeow.MediaDocument,
	} {
		if got := waUploadType(mime); got != want {
			t.Errorf("%s: got %s, want %s", mime, got, want)
		}
	}
	// Files without an extension use content sniffing.
	wav := http.DetectContentType([]byte("RIFF\x24\x00\x00\x00WAVEfmt "))
	if waUploadType(wav) != whatsmeow.MediaDocument {
		t.Errorf("sniffed WAV (%s) should upload as a document", wav)
	}
}
