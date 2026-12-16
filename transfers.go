package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/mappu/miqt/qt6/mainthread"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"
)

// Keep the library's own TLS configuration. Only requests with a transfer
// context are instrumented. The Signal clients are shared across accounts.
func init() {
	for _, c := range []*http.Client{web.SignalHTTPClient, web.SignalUploadHTTPClient} {
		c.Transport = mediaTransport{c.Transport}
	}
}

type transferKey struct{}
type transfer struct {
	chat, id, command, label, kind string
	callbacks                      []func(string)
	cancel                         context.CancelFunc
	changed                        func()
	mu                             sync.Mutex
	done, total                    int64
	committed, cancelled           bool
}

func newTransfer(chat, id, command string, changed func()) (context.Context, *transfer) {
	ctx, cancel := context.WithCancel(context.Background())
	tr := &transfer{chat: chat, id: id, command: command, cancel: cancel, changed: changed}
	return context.WithValue(ctx, transferKey{}, tr), tr
}

func (tr *transfer) stop() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.committed && !tr.cancelled {
		tr.cancelled = true
		tr.cancel()
		tr.changed()
	}
}

// Serialize cancellation with the point at which a message is handed to
// the protocol, or a view-once attachment is consumed.
func commitTransfer(ctx context.Context) error {
	if tr, _ := ctx.Value(transferKey{}).(*transfer); tr != nil {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		tr.committed = true
		tr.changed()
	}
	return ctx.Err()
}

type mediaTransport struct{ base http.RoundTripper }

func (m mediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr, _ := req.Context().Value(transferKey{}).(*transfer)
	if tr == nil {
		return m.base.RoundTrip(req)
	}
	if tr.command == "" && req.Body != nil && req.Body != http.NoBody {
		req = req.Clone(req.Context())
		req.Body = &transferBody{ReadCloser: req.Body, tr: tr, total: req.ContentLength}
	}
	resp, err := m.base.RoundTrip(req)
	if err == nil && tr.command != "" && resp.StatusCode/100 == 2 && resp.Body != nil {
		resp.Body = &transferBody{ReadCloser: resp.Body, tr: tr, total: resp.ContentLength}
	}
	return resp, err
}

type transferBody struct {
	io.ReadCloser
	tr          *transfer
	done, total int64
}

func (b *transferBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.done += int64(n)
		b.tr.mu.Lock()
		b.tr.done, b.tr.total = b.done, b.total
		b.tr.mu.Unlock()
		b.tr.changed()
	}
	return n, err
}

type transferView struct {
	Stage, Size string
	Fraction    float64
	Cancel      bool
}

func (tr *transfer) view() transferView {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	v := transferView{Stage: "Preparing", Fraction: -1, Cancel: true}
	switch {
	case tr.cancelled:
		v.Stage = "Cancelling"
		v.Cancel = false
	case tr.committed:
		v.Stage = "Sending"
		if tr.command != "" {
			v.Stage = "Opening"
		}
		v.Cancel = false
	case tr.command != "":
		v.Stage = "Downloading"
	case tr.done > 0:
		v.Stage = "Uploading"
	}
	if tr.done > 0 && v.Cancel {
		v.Size = humanSize(uint64(tr.done))
		if tr.total > 0 {
			v.Fraction = min(1, float64(tr.done)/float64(tr.total))
			v.Size = fmt.Sprintf("%.0f%% · %s / %s", v.Fraction*100, v.Size, humanSize(uint64(tr.total)))
		}
	}
	return v
}

// The main thread owns the map. Progress is coalesced by the normal UI
// flusher so network reads never rebuild the chat list or the outbox.
func (a *App) beginTransfer(chat, key, id, cmd string) context.Context {
	ctx, tr := newTransfer(chat, id, cmd, func() { a.markDirty("*progress") })
	if a.transfers == nil {
		a.transfers = make(map[string]*transfer)
	}
	a.transfers[key] = tr
	return ctx
}

func (a *App) showProgress() {
	states := map[string]transferView{}
	for key, tr := range a.transfers {
		if tr.chat == a.current {
			states[key] = tr.view()
		}
	}
	raw, _ := json.Marshal(states)
	a.set("transferJSON", string(raw))
}

func downloadKey(chat, id string) string { return "download:" + chat + "\n" + id }

func (a *App) download(chat, id, cmd, kind string, ready func(string)) {
	key := downloadKey(chat, id)
	if strings.HasPrefix(id, "avatar:") {
		a.async("Profile photo", func() error {
			path, err := a.mediaFile(context.Background(), chat, id)
			mainthread.Start(func() { ready(path) })
			return err
		})
		return
	}
	if active := a.transfers[key]; active != nil {
		if cmd != active.command {
			active.callbacks = append(active.callbacks, ready)
		}
		return
	}
	ctx := a.beginTransfer(chat, key, id, cmd)
	tr := a.transfers[key]
	tr.kind = kind
	tr.callbacks = []func(string){ready}
	tr.label = "Attachment"
	if m, ok := a.store.Message(chat, id); ok {
		if m.Kind == "document" {
			tr.label = strings.TrimPrefix(strings.SplitN(m.Text, "\n", 2)[0], "📄 ")
		} else if m.Kind != "" {
			tr.label = kindLabel(m.Kind)
		}
	}
	delete(a.failedDownloads, key)
	a.showOutbox()
	go func() {
		path, err := a.fetchDownload(ctx, chat, id)
		mainthread.Start(func() {
			tr.cancel()
			if a.transfers[key] != tr {
				return
			}
			delete(a.transfers, key)
			if err != nil {
				path = ""
				if a.failedDownloads == nil {
					a.failedDownloads = make(map[string]downloadFailure)
				}
				reason := err.Error()
				if tr.cancelled {
					reason = "Download cancelled"
				}
				a.failedDownloads[key] = downloadFailure{chat, id, cmd, tr.label, reason, kind}
			}
			a.showOutbox()
			for _, f := range tr.callbacks {
				f(path)
			}
		})
	}()
}

type downloadFailure struct{ chat, id, cmd, label, reason, kind string }

func (a *App) fetchDownload(ctx context.Context, chat, id string) (path string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("Download interrupted (%v)", r)
		}
	}()
	path, err = a.mediaFile(ctx, chat, id)
	if err == nil {
		err = commitTransfer(ctx)
	}
	return
}
