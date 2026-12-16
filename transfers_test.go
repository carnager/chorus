package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTransferHTTP(t *testing.T) {
	const data = "the original file"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			got, err := io.ReadAll(r.Body)
			if err != nil || string(got) != data {
				t.Errorf("upload %q, %v", got, err)
			}
			w.WriteHeader(http.StatusCreated)
			return
		}
		io.WriteString(w, data)
	}))
	defer server.Close()
	client := &http.Client{Transport: mediaTransport{http.DefaultTransport}, Timeout: 3 * time.Second}
	for _, cmd := range []string{"", "view"} {
		ctx, tr := newTransfer("chat", "id", cmd, func() {})
		defer tr.cancel()
		var req *http.Request
		if cmd == "" {
			req, _ = http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(data))
		} else {
			req, _ = http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if cmd != "" {
			part := make([]byte, 4)
			if _, err := io.ReadFull(resp.Body, part); err != nil {
				t.Fatal(err)
			}
			if got := tr.view(); got.Fraction != 4.0/float64(len(data)) || got.Stage != "Downloading" {
				t.Fatalf("partial: %+v", got)
			}
			rest, err := io.ReadAll(resp.Body)
			if err != nil || string(part)+string(rest) != data {
				t.Fatal("download changed")
			}
		}
		if got := tr.view(); got.Fraction != 1 || !got.Cancel || got.Size == "" {
			t.Fatalf("complete body: %+v", got)
		}
		if err := commitTransfer(ctx); err != nil {
			t.Fatal(err)
		}
		tr.stop()
		if ctx.Err() != nil || tr.view().Cancel {
			t.Fatal("cancelled after handoff")
		}
	}
}

func TestTransferCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, tr := newTransfer("chat", "id", "save", func() {})
	defer tr.cancel()
	client := &http.Client{Transport: mediaTransport{http.DefaultTransport}, Timeout: 3 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err = io.ReadFull(resp.Body, make([]byte, 7)); err != nil {
		t.Fatal(err)
	}
	if got := tr.view(); got.Fraction != -1 || got.Size != "7 B" {
		t.Fatalf("unknown length: %+v", got)
	}
	tr.stop()
	if _, err = io.ReadAll(resp.Body); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read: %v", err)
	}
	if !errors.Is(commitTransfer(ctx), context.Canceled) {
		t.Fatal("cancelled transfer allowed to send")
	}
}

func TestCancelUploadBeforeHandoff(t *testing.T) {
	ctx, tr := newTransfer("chat", "id", "", func() {})
	defer tr.cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer server.Close()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, server.URL, reader)
	req.ContentLength = 100
	result := make(chan error, 1)
	go func() {
		client := &http.Client{Transport: mediaTransport{http.DefaultTransport}, Timeout: 3 * time.Second}
		resp, err := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		result <- err
	}()
	if _, err := writer.Write([]byte("part")); err != nil {
		t.Fatal(err)
	}
	tr.stop()
	writer.Close()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancelled upload, got %v", err)
	}
	if err := commitTransfer(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled upload reached handoff")
	}
}

func TestAttachmentKinds(t *testing.T) {
	for _, test := range []struct{ mime, wa, sig string }{
		{"audio/wav", "document", "audio"},
		{"image/gif", "document", "image"},
		{"image/jpeg", "image", "image"},
		{"video/mp4", "video", "video"},
		{"application/octet-stream", "document", "document"},
	} {
		if attachmentKind(ProtoWA, test.mime) != test.wa || attachmentKind(ProtoSig, test.mime) != test.sig {
			t.Errorf("unexpected file routing for %s", test.mime)
		}
	}
}
