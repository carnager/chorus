package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waE2E"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"google.golang.org/protobuf/proto"
)

// MediaInfo describes the attachment of a stored message.
type MediaInfo struct {
	Mime, Name string
	Size       uint64
	Pages      uint32
	Local      string // downloaded file, "" if not (yet) cached
}

func (w *WA) mediaPath(id, mt, fname string) string {
	if fname == "" {
		fname = id + extFor(mt)
	} else {
		fname = id + "_" + fname
	}
	return filepath.Join(w.mediaDir, safeName(fname))
}

func (w *WA) MediaInfo(chat, id string) (MediaInfo, bool) {
	raw := w.store.Raw(chat, id)
	if raw == nil {
		return MediaInfo{}, false
	}
	var m waE2E.Message
	if proto.Unmarshal(raw, &m) != nil {
		return MediaInfo{}, false
	}
	var mi MediaInfo
	switch {
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		mi = MediaInfo{Mime: d.GetMimetype(), Name: d.GetFileName(), Size: d.GetFileLength(), Pages: d.GetPageCount()}
		mi.Local = w.mediaPath(id, mi.Mime, mi.Name)
	case m.GetVideoMessage() != nil:
		v := m.GetVideoMessage()
		mi = MediaInfo{Mime: v.GetMimetype(), Size: v.GetFileLength()}
		mi.Local = w.mediaPath(id, mi.Mime, "")
	case m.GetImageMessage() != nil:
		v := m.GetImageMessage()
		mi = MediaInfo{Mime: v.GetMimetype(), Size: v.GetFileLength()}
		mi.Local = w.mediaPath(id, mi.Mime, "")
	default:
		return MediaInfo{}, false
	}
	if _, err := os.Stat(mi.Local); err != nil {
		mi.Local = ""
	}
	mi.Mime, _, _ = strings.Cut(mi.Mime, ";")
	return mi, true
}

func (s *Signal) mediaPath(id, mt, fname string) string {
	if fname == "" {
		fname = id + extFor(mt)
	} else {
		fname = id + "_" + fname
	}
	return filepath.Join(s.mediaDir, safeName(fname))
}

func (s *Signal) MediaInfo(chat, id string) (MediaInfo, bool) {
	m, ok := s.store.Message(chat, id)
	if !ok || m.Meta.Attachment == nil {
		return MediaInfo{}, false
	}
	att := m.Meta.Attachment
	mi := MediaInfo{Mime: att.Mime, Name: att.FileName, Size: att.Size}
	if m.Media != "" && !strings.HasSuffix(m.Media, "_thumb.jpg") {
		if _, err := os.Stat(m.Media); err == nil {
			mi.Local = m.Media
		}
	}
	if mi.Local == "" {
		p := s.mediaPath(id, mi.Mime, mi.Name)
		if _, err := os.Stat(p); err == nil {
			mi.Local = p
		}
	}
	mi.Mime, _, _ = strings.Cut(mi.Mime, ";")
	return mi, true
}

func (x *XMPP) mediaPath(id, mt, fname string) string {
	if fname == "" {
		fname = id + extFor(mt)
	} else {
		fname = id + "_" + fname
	}
	return filepath.Join(x.mediaDir, safeName(fname))
}

func (x *XMPP) MediaInfo(chat, id string) (MediaInfo, bool) {
	m, ok := x.store.Message(chat, id)
	if !ok || m.Meta.Attachment == nil {
		return MediaInfo{}, false
	}
	att := m.Meta.Attachment
	mi := MediaInfo{Mime: att.Mime, Name: att.FileName, Size: att.Size}
	if m.Media != "" && !strings.HasSuffix(m.Media, "_thumb.jpg") {
		if _, err := os.Stat(m.Media); err == nil {
			mi.Local = m.Media
		}
	}
	if mi.Local == "" {
		p := x.mediaPath(id, mi.Mime, mi.Name)
		if _, err := os.Stat(p); err == nil {
			mi.Local = p
		}
	}
	mi.Mime, _, _ = strings.Cut(mi.Mime, ";")
	return mi, true
}

// ---- shared media & preview helpers ----

func withPrefix(prefix, caption string) string {
	if caption == "" {
		return prefix
	}
	return prefix + "\n" + caption
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == 0 || r < 32 {
			return '_'
		}
		return r
	}, s)
}

func extFor(mt string) string {
	base, _, _ := strings.Cut(strings.ToLower(mt), ";")
	switch base {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "audio/ogg":
		return ".ogg"
	case "audio/aac", "audio/mp4", "audio/x-m4a":
		return ".m4a"
	case "audio/mpeg":
		return ".mp3"
	case "video/mp4":
		return ".mp4"
	case "application/pdf":
		return ".pdf"
	}
	if exts, _ := mime.ExtensionsByType(base); len(exts) > 0 {
		return exts[len(exts)-1]
	}
	return ".bin"
}

// Use the same MIME and routing rules for the composer and the senders.
// With no extension, only the first 512 bytes are needed to identify a file.
func attachmentMIME(path string, data []byte) string {
	if mt := mime.TypeByExtension(strings.ToLower(filepath.Ext(path))); mt != "" {
		return mt
	}
	if data == nil {
		if f, err := os.Open(path); err == nil {
			defer f.Close()
			var head [512]byte
			n, _ := f.Read(head[:])
			data = head[:n]
		}
	}
	return http.DetectContentType(data)
}

func attachmentKind(protocol, base string) string {
	switch base {
	case "image/jpeg", "image/png", "image/webp":
		return "image"
	case "image/gif":
		if protocol == ProtoSig {
			return "image"
		}
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		if protocol == ProtoWA {
			return "document"
		}
	}
	if strings.HasPrefix(base, "video/") {
		return "video"
	}
	if strings.HasPrefix(base, "audio/") {
		return "audio"
	}
	return "document"
}

func kindLabel(kind string) string {
	switch kind {
	case "image":
		return "📷 Photo"
	case "video":
		return "🎬 Video"
	case "audio":
		return "🎵 Audio"
	case "voice":
		return "🎤 Voice message"
	case "document":
		return "📄 File"
	case "sticker":
		return "Sticker"
	case "viewonce":
		return "👁 View-once media"
	}
	return ""
}

func copyToCache(dir string, data []byte, ext string) string {
	p := filepath.Join(dir, fmt.Sprintf("sent_%d%s", time.Now().UnixNano(), ext))
	if os.WriteFile(p, data, 0o600) != nil {
		return ""
	}
	return p
}

func videoThumb(dir, path string) (string, []byte, int, int) {
	out := filepath.Join(dir, fmt.Sprintf("sent_%d_thumb.jpg", time.Now().UnixNano()))
	if !makePreview(path, "video", out) {
		return "", nil, 0, 0
	}
	os.Chmod(out, 0o600)
	data, err := os.ReadFile(out)
	if err != nil {
		os.Remove(out)
		return "", nil, 0, 0
	}
	thumb, wd, ht := makeThumb(data)
	if len(thumb) == 0 {
		os.Remove(out)
		return "", nil, 0, 0
	}
	return out, thumb, wd, ht
}

func makeThumb(data []byte) ([]byte, int, int) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0
	}
	b := img.Bounds()
	tw, th := 72, 72
	if b.Dx() > b.Dy() {
		th = max(1, 72*b.Dy()/b.Dx())
	} else {
		tw = max(1, 72*b.Dx()/b.Dy())
	}
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
	var buf bytes.Buffer
	jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 70})
	return buf.Bytes(), b.Dx(), b.Dy()
}

func previewType(mime, name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "image"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	case mime == "application/pdf" || ext == ".pdf":
		return "pdf"
	case strings.HasPrefix(mime, "text/"), mime == "application/json", mime == "application/xml",
		mime == "application/x-yaml", mime == "application/yaml", mime == "application/x-sh",
		mime == "application/javascript", mime == "application/toml":
		return "text"
	}
	switch ext {
	case ".txt", ".md", ".log", ".csv", ".json", ".xml", ".yaml", ".yml", ".toml", ".ini", ".conf",
		".go", ".py", ".js", ".ts", ".c", ".h", ".cpp", ".rs", ".java", ".sh", ".lua", ".sql", ".html", ".css":
		return "text"
	}
	return ""
}

func fileLabel(mi MediaInfo) string {
	var parts []string
	ext := strings.TrimPrefix(strings.ToUpper(filepath.Ext(mi.Name)), ".")
	if ext == "" {
		_, sub, _ := strings.Cut(mi.Mime, "/")
		ext = strings.ToUpper(sub)
	}
	if ext != "" && len(ext) <= 6 {
		parts = append(parts, ext)
	}
	if mi.Pages > 0 {
		parts = append(parts, plural(int(mi.Pages), "page"))
	}
	if mi.Size > 0 {
		parts = append(parts, humanSize(mi.Size))
	}
	return strings.Join(parts, " · ")
}

func humanSize(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func textSnippet(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 1200)
	n, _ := f.Read(buf)
	buf = buf[:n]
	if bytes.IndexByte(buf, 0) >= 0 {
		return ""
	}
	for !utf8.Valid(buf) && len(buf) > 0 {
		buf = buf[:len(buf)-1]
	}
	lines := strings.Split(strings.ReplaceAll(string(buf), "\r\n", "\n"), "\n")
	if len(lines) > 10 {
		lines = lines[:10]
	}
	for i, l := range lines {
		if r := []rune(l); len(r) > 90 {
			lines[i] = string(r[:90]) + "…"
		}
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n ")
}

type Previews struct {
	mu   sync.Mutex
	busy map[string]bool
	sem  chan struct{}
}

func NewPreviews() *Previews {
	return &Previews{busy: map[string]bool{}, sem: make(chan struct{}, 2)}
}

func previewPath(local string) string { return local + ".preview.jpg" }

func (pv *Previews) Get(local, typ string, done func()) string {
	switch typ {
	case "pdf", "video", "waveform":
	default:
		return ""
	}
	out := previewPath(local)
	if typ == "waveform" {
		out = local + ".waveform.png"
	}
	if st, err := os.Stat(out); err == nil {
		if st.Size() == 0 {
			return ""
		}
		return out
	}
	pv.mu.Lock()
	defer pv.mu.Unlock()
	if pv.busy[out] {
		return ""
	}
	pv.busy[out] = true
	go func() {
		pv.sem <- struct{}{}
		defer func() { <-pv.sem }()
		ok := makePreview(local, typ, out)
		if !ok {
			os.WriteFile(out, nil, 0o600)
		}
		pv.mu.Lock()
		delete(pv.busy, out)
		pv.mu.Unlock()
		if ok {
			done()
		}
	}()
	return ""
}

func (pv *Previews) AttachmentFrame(cacheDir, in string) string {
	st, err := os.Stat(in)
	if err != nil {
		return ""
	}
	dir := filepath.Join(cacheDir, "attachments")
	if os.MkdirAll(dir, 0o700) != nil {
		return ""
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d", in, st.Size(), st.ModTime().UnixNano()))
	out := filepath.Join(dir, hex.EncodeToString(sum[:16])+".jpg")
	if !fileEmpty(out) {
		return out
	}
	pv.sem <- struct{}{}
	defer func() { <-pv.sem }()
	if !makePreview(in, "video", out) {
		return ""
	}
	return out
}

func makePreview(in, typ, out string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tmp := out + ".tmp"
	var cmd *exec.Cmd
	switch typ {
	case "pdf":
		if _, err := exec.LookPath("pdftoppm"); err != nil {
			return false
		}
		cmd = exec.CommandContext(ctx, "pdftoppm", "-jpeg", "-f", "1", "-l", "1", "-singlefile", "-scale-to", "720", in, tmp)
		tmp += ".jpg"
	case "waveform":
		tmp += ".png"
		cmd = exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-y", "-protocol_whitelist", "file,pipe", "-i", in,
			"-filter_complex", "[0:a:0]aformat=channel_layouts=mono,aresample=8000,showwavespic=s=400x48:colors=0x8977f5:scale=sqrt:draw=full",
			"-frames:v", "1", tmp)
	case "video":
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			return false
		}
		tmp += ".jpg"
		cmd = exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-ss", "0.5", "-i", in,
			"-frames:v", "1", "-vf", "scale='min(720,iw)':-2", tmp)
	}
	err := cmd.Run()
	if typ == "video" && (err != nil || fileEmpty(tmp)) {
		err = exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-i", in,
			"-frames:v", "1", "-vf", "scale='min(720,iw)':-2", tmp).Run()
	}
	if err != nil || fileEmpty(tmp) {
		os.Remove(tmp)
		return false
	}
	return os.Rename(tmp, out) == nil
}

func fileEmpty(p string) bool {
	st, err := os.Stat(p)
	return err != nil || st.Size() == 0
}
