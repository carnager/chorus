package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
	"github.com/mappu/miqt/qt6/qml"
	"github.com/skip2/go-qrcode"
)

//go:embed qml/main.qml
var mainQML []byte

const pageSize = 200

type App struct {
	backends     map[string]Backend
	backendOrder []string
	protoStatus  map[string]string
	protoMu      sync.RWMutex

	store    *MsgStore
	avatars  *Avatars
	notify   *Notifier
	emoji    *EmojiDB
	plugins  *PluginManager
	dataDir  string
	cacheDir string
	gajimDir string
	iconPath string
	tray     *Tray
	portal   *Portal
	previews *Previews
	links    *Links
	trayN    int

	engine      *qml.QQmlApplicationEngine
	root        *qt.QObject
	chats       *ListModel
	msgs        *ListModel
	emojis      *ListModel
	completions *ListModel
	slashModel  *ListModel // "/" slash-command plugin completions
	pickModel   *ListModel
	members     *ListModel
	mediaModel  *ListModel
	fileModel   *ListModel
	linkModel   *ListModel
	common      *ListModel
	bridge      *qt.QAbstractListModel

	// main-thread state
	outbox           []outgoing
	undoChat         string
	undoAction       func()
	transfers        map[string]*transfer
	failedDownloads  map[string]downloadFailure
	current          string
	limit            int
	active           bool
	qrN              int
	qrProto          string
	raiseN           int
	showArchived     bool
	unreadAnchor     string
	unreadCount      int
	contacts         []Contact
	contactsAt       time.Time
	infoChat         string
	infoLimits       map[string]int
	muteAll          bool
	edits            map[string]string
	revealedSpoilers map[string]bool
	genCancel        func()
	mdCancel         func()
	mdSeq            int
	soundN           int
	soundAt          time.Time
	pluginDialogN    int

	dirtyMu  sync.Mutex
	dirty    bool
	dirtyCur map[string]bool
}

func NewApp(qapp *qt.QApplication, ms *MsgStore, av *Avatars, em *EmojiDB, pm *PluginManager, dataDir, cacheDir, gajimDir string) *App {
	a := &App{
		backends:         map[string]Backend{},
		protoStatus:      map[string]string{},
		store:            ms,
		avatars:          av,
		notify:           NewNotifier(),
		emoji:            em,
		plugins:          pm,
		dataDir:          dataDir,
		cacheDir:         cacheDir,
		gajimDir:         gajimDir,
		dirtyCur:         map[string]bool{},
		limit:            pageSize,
		active:           true,
		previews:         NewPreviews(),
		revealedSpoilers: map[string]bool{},
	}
	a.chats = NewListModel("jid", "name", "preview", "time", "unread", "avatar", "initials", "tint",
		"pinned", "muted", "archived", "rowKind", "typing", "draft", "proto", "protoLabel", "protoColor")
	a.msgs = NewListModel("msgId", "fromMe", "body", "plain", "time", "status", "kind", "media", "duration",
		"senderName", "senderColor", "showSender", "avatar", "initials", "dayHeader", "unreadMarker",
		"quoteId", "quoteName", "quoteText", "quoteColor", "quoteThumb", "quoteVideo", "reactions", "edited", "deleted", "first", "forwarded",
		"fileInfo", "preview", "snippet", "viewKind", "local",
		"linkUrl", "linkTitle", "linkDesc", "linkSite", "linkImage", "linkVideo", "messageDay")
	a.emojis = NewListModel("e", "name")
	a.completions = NewListModel("e", "code")
	a.slashModel = NewListModel("cmd", "usage", "desc", "plugin", "builtin")
	a.pickModel = NewListModel("jid", "name", "sub", "avatar", "initials", "tint")
	a.members = NewListModel("jid", "name", "sub", "avatar", "initials", "tint", "role")
	a.mediaModel = NewListModel("msgId", "media", "kind")
	a.fileModel = NewListModel("msgId", "name", "info", "time")
	a.linkModel = NewListModel("url", "title", "site", "image", "time")
	a.common = NewListModel("jid", "name", "sub", "avatar", "initials", "tint")

	a.bridge = qt.NewQAbstractListModel()
	a.bridge.OnRowCount(func(*qt.QModelIndex) int { return 1 })
	a.bridge.OnData(func(*qt.QModelIndex, int) *qt.QVariant { return qt.NewQVariant() })
	a.bridge.OnSetData(func(_ func(*qt.QModelIndex, *qt.QVariant, int) bool, _ *qt.QModelIndex, v *qt.QVariant, _ int) bool {
		var c struct{ Cmd, A, B, C string }
		if json.Unmarshal([]byte(v.ToString()), &c) == nil {
			a.command(c.Cmd, c.A, c.B, c.C)
		}
		return true
	})

	qapp.OnApplicationStateChanged(func(s qt.ApplicationState) {
		a.active = s == qt.ApplicationActive
		for _, b := range a.backends {
			if wb, ok := b.(*WABackend); ok {
				wb.wa.SetActive(a.active)
			}
		}
		if a.readingLatest(a.current) {
			if b := a.backendFor(a.current); b != nil {
				b.MarkRead(a.current)
			}
			a.notify.Clear(a.current)
			a.markDirty("")
		}
	})
	a.notify.OnReply = func(chat, text string) {
		mainthread.Start(func() {
			if b := a.backendFor(chat); b != nil {
				b.MarkRead(chat)
			}
			a.notify.Clear(chat)
			a.markDirty(chat)
		})
		a.async("Reply", func() error {
			b := a.backendFor(chat)
			if b == nil {
				return errors.New("unknown protocol")
			}
			return b.SendText(chat, text, "", true)
		})
	}
	a.notify.OnActivate = func(chat string) {
		mainthread.Start(func() {
			a.showArchived = false
			a.openChat(chat)
			a.raiseN++
			a.set("raiseRequest", a.raiseN)
		})
	}

	a.engine = qml.NewQQmlApplicationEngine()
	ctx := a.engine.RootContext()
	ctx.SetContextProperty("chatModel", a.chats.M.QObject)
	ctx.SetContextProperty("messageModel", a.msgs.M.QObject)
	ctx.SetContextProperty("emojiModel", a.emojis.M.QObject)
	ctx.SetContextProperty("completionModel", a.completions.M.QObject)
	ctx.SetContextProperty("slashModel", a.slashModel.M.QObject)
	ctx.SetContextProperty("pickModel", a.pickModel.M.QObject)
	ctx.SetContextProperty("memberModel", a.members.M.QObject)
	ctx.SetContextProperty("mediaModel", a.mediaModel.M.QObject)
	ctx.SetContextProperty("fileModel", a.fileModel.M.QObject)
	ctx.SetContextProperty("linkModel", a.linkModel.M.QObject)
	ctx.SetContextProperty("commonModel", a.common.M.QObject)
	ctx.SetContextProperty("bridge", a.bridge.QObject)
	if p := os.Getenv("CHORUS_QML"); p != "" {
		a.engine.Load(qt.QUrl_FromLocalFile(p))
	} else {
		a.engine.LoadData2(mainQML, qt.NewQUrl3("qrc:/chorus/main.qml"))
	}
	roots := a.engine.RootObjects()
	if len(roots) == 0 {
		fatal(fmt.Errorf("failed to load QML UI (run with QT_FORCE_STDERR_LOGGING=1 for details)"))
	}
	a.root = roots[0]
	a.outbox = restoreOutbox(ms.Setting("outbox"))
	groups := append([]string{"Recent"}, em.Groups...)
	a.root.SetProperty("emojiGroups", qt.NewQVariant15(groups))
	a.setEmojis(em.Recent())
	a.muteAll = ms.Setting("muteAll") == "1"
	a.set("reducedMotion", ms.Setting("reducedMotion") == "1")
	a.set("muteAll", a.muteAll)
	a.set("pageLayout", ms.Setting("layout") != "bubbles")
	a.set("messageSize", readingValue(ms.Setting("messageSize"), 15, 12, 24))
	a.set("columnWidth", readingValue(ms.Setting("columnWidth"), 680, 420, 1080))
	a.set("themeMode", ms.Setting("theme"))
	_, draftData := ms.Drafts()
	b, _ := json.Marshal(draftData)
	a.set("savedDrafts", string(b))

	if _, err := os.Stat(filepath.Join(gajimDir, "logs.db")); err == nil {
		a.set("gajimAvailable", true)
		if jid := detectGajimAccountJID(gajimDir); jid != "" {
			a.set("xmppLoginJid", jid)
		}
	}
	a.refreshPluginsJSON()

	av.onLoaded = func() { a.markDirty("*avatars") }
	go a.flusher()
	return a
}

func (a *App) RegisterBackend(b Backend) {
	a.backends[b.ID()] = b
	a.backendOrder = append(a.backendOrder, b.ID())
}

func (a *App) backendFor(chat string) Backend {
	p, _ := splitChatID(chat)
	return a.backends[p]
}

func (a *App) isLoggedIn(proto string) bool {
	if b := a.backends[proto]; b != nil {
		return b.IsLoggedIn()
	}
	return false
}

func (a *App) anyOwnPhone() string {
	for _, id := range a.backendOrder {
		if b := a.backends[id]; b != nil {
			if p := b.OwnPhone(); p != "" {
				return p
			}
		}
	}
	return ""
}

func (a *App) displayName(chat string) string {
	if b := a.backendFor(chat); b != nil {
		return b.DisplayName(chat)
	}
	return chat
}

func (a *App) chatTitle(c Chat) string {
	if b := a.backendFor(c.JID); b != nil && b.IsNoteToSelf(c.JID) {
		return "Note to Self"
	}
	if c.Name != "" {
		return c.Name
	}
	return a.displayName(c.JID)
}

func (a *App) StartBackends() {
	anyLoggedIn := false
	for _, id := range a.backendOrder {
		b := a.backends[id]
		if b.IsLoggedIn() {
			anyLoggedIn = true
		}
		go func(b Backend) {
			defer func() {
				if r := recover(); r != nil {
					a.ProtoStatus(b.ID(), fmt.Sprintf("crashed: %v", r))
				}
			}()
			b.Start()
		}(b)
	}
	a.refreshAccountsJSON()
	if !anyLoggedIn && len(a.store.Chats()) == 0 {
		mainthread.Start(func() {
			a.set("settingsTab", "accounts")
			a.set("settingsOpen", true)
		})
	}
}

func (a *App) StopBackends() {
	for _, id := range a.backendOrder {
		if b := a.backends[id]; b != nil {
			b.Stop()
		}
	}
}

func (a *App) set(name string, v any) {
	var qv *qt.QVariant
	switch v := v.(type) {
	case string:
		qv = qt.NewQVariant14(v)
	case bool:
		qv = qt.NewQVariant8(v)
	case int:
		qv = qt.NewQVariant4(v)
	}
	a.root.SetProperty(name, qv)
}

func (a *App) withMedia(chat, id, cmd string, f func(path string)) {
	a.download(chat, id, cmd, "", func(path string) {
		if path != "" {
			f(path)
		}
	})
}

func (a *App) async(what string, f func() error) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				a.statusError(fmt.Sprintf("%s crashed: %v", what, r))
			}
		}()
		if err := f(); err != nil {
			a.statusError(what + " failed: " + err.Error())
		}
	}()
}

func localPath(u string) string {
	if strings.HasPrefix(u, "file://") {
		if p, err := url.PathUnescape(strings.TrimPrefix(u, "file://")); err == nil {
			return p
		}
	}
	return u
}

func clipboardFiles(md *qt.QMimeData, imgFn func() *qt.QImage, cacheDir string) []string {
	if md == nil {
		return nil
	}
	if md.HasUrls() {
		var out []string
		urls := md.Urls()
		for i := range urls {
			if !urls[i].IsLocalFile() {
				continue
			}
			p := urls[i].ToLocalFile()
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				out = append(out, qt.QUrl_FromLocalFile(p).ToString())
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if md.HasImage() {
		img := imgFn()
		p := filepath.Join(cacheDir, fmt.Sprintf("paste_%d.png", time.Now().UnixNano()))
		if img != nil && !img.IsNull() && img.Save(p) {
			return []string{qt.QUrl_FromLocalFile(p).ToString()}
		}
	}
	return nil
}

func (a *App) refreshAccountsJSON() {
	a.protoMu.RLock()
	states := make([]AccountState, 0, len(a.backendOrder))
	anyLogged := false
	for _, id := range a.backendOrder {
		b := a.backends[id]
		li := b.IsLoggedIn()
		if li {
			anyLogged = true
		}
		states = append(states, AccountState{
			ID:        b.ID(),
			Label:     b.Label(),
			Color:     b.Color(),
			Connected: b.IsConnected(),
			LoggedIn:  li,
			Account:   b.AccountLabel(),
			Status:    a.protoStatus[id],
			Caps:      b.Caps(),
		})
	}
	a.protoMu.RUnlock()
	raw, _ := json.Marshal(states)
	mainthread.Start(func() {
		a.set("accountsJSON", string(raw))
		a.set("loggedIn", anyLogged)
	})
}

func (a *App) refreshPluginsJSON() {
	if a.plugins == nil {
		return
	}
	js := a.plugins.ListJSON()
	mainthread.Start(func() {
		a.set("pluginsJSON", "")
		a.set("pluginsJSON", js)
	})
}

func (a *App) dispatchSlash(chat, replyTo string, m *SlashMatch) {
	if m.Plugin.Builtin {
		switch m.Command.Dialog {
		case "image":
			a.pluginDialogN++
			payload, _ := json.Marshal(map[string]any{"seq": a.pluginDialogN, "dialog": "image", "args": m.Args})
			a.set("pluginDialogRequest", string(payload))
			return
		case "music":
			a.pluginDialogN++
			payload, _ := json.Marshal(map[string]any{"seq": a.pluginDialogN, "dialog": "music", "args": m.Args})
			a.set("pluginDialogRequest", string(payload))
			return
		}
		if m.Plugin.ID == "nowplaying" {
			b := a.backendFor(chat)
			if b == nil {
				return
			}
			a.async("Now playing", func() error {
				t, err := melodyNowPlaying()
				if err != nil {
					return err
				}
				if t.Cover != "" {
					if banner, err := renderBanner(t, filepath.Join(a.cacheDir, "nowplaying")); err == nil {
						defer os.Remove(banner)
						return b.SendFile(context.Background(), chat, banner, "", replyTo, false)
					}
				}
				return b.SendText(chat, t.Text(), replyTo, false)
			})
			return
		}
	}

	// External slash-command plugin.
	b := a.backendFor(chat)
	if b == nil {
		return
	}
	chatName := a.displayName(chat)
	a.Status("Running /" + m.Command.Name + "…")
	a.async("/"+m.Command.Name, func() error {
		res, err := a.plugins.RunExternal(context.Background(), m, chat, chatName, replyTo)
		if err != nil {
			return err
		}
		a.Status(res.Status)
		var files []string
		if res.File != "" {
			files = append(files, res.File)
		}
		files = append(files, res.Files...)
		if res.Attach && len(files) > 0 {
			urls := make([]string, 0, len(files))
			for _, f := range files {
				urls = append(urls, qt.QUrl_FromLocalFile(f).ToString())
			}
			mainthread.Start(func() {
				a.set("pickedFiles", "")
				a.set("pickedFiles", strings.Join(urls, "\n"))
			})
			return nil
		}
		for i, f := range files {
			cap := ""
			if i == 0 {
				cap = res.Caption
				if cap == "" && len(files) == 1 {
					cap = res.Text
				}
			}
			if err := b.SendFile(context.Background(), chat, f, cap, replyTo, false); err != nil {
				return err
			}
		}
		if res.Text != "" && (len(files) == 0 || (len(files) == 1 && res.Caption != "") || len(files) > 1) {
			return b.SendText(chat, res.Text, replyTo, true)
		}
		return nil
	})
}

func readingValue(raw string, fallback, low, high int) int {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return min(high, max(low, n))
}

func (a *App) command(cmd, x, y, z string) {
	chat := a.current
	switch cmd {
	// ---- Accounts & Migration ----
	case "accountsList":
		a.refreshAccountsJSON()
	case "accountPair":
		if b := a.backends[x]; b != nil {
			a.qrProto = x
			go b.StartPairing()
		}
	case "accountLogin": // x=proto, y=jid, z=password
		if b := a.backends[x]; b != nil {
			a.set("xmppLoginError", "")
			a.Status("Signing in to " + b.Label() + "…")
			go func() {
				if err := b.LoginPassword(y, z); err != nil {
					mainthread.Start(func() {
						a.set("xmppLoginError", err.Error())
						a.set("xmppLoginOpen", true)
					})
					a.Status("")
					return
				}
				mainthread.Start(func() { a.set("xmppLoginOpen", false) })
				a.refreshAccountsJSON()
			}()
		}
	case "accountLogout":
		if b := a.backends[x]; b != nil {
			go func() {
				b.Logout()
				a.refreshAccountsJSON()
			}()
		}
	case "closeQR":
		a.set("qrSource", "")
	case "importGajim":
		a.Status("Importing Gajim history…")
		a.async("Gajim import", func() error {
			res, err := ImportGajimHistory(a.gajimDir, a.store, a.cacheDir)
			if err != nil {
				return err
			}
			a.Status(fmt.Sprintf("Imported %d XMPP messages from Gajim (%d chats)", res.MessagesAdded, res.Chats))
			a.markDirty("*")
			a.markDirty("*contacts")
			return nil
		})
	case "migrateExisting":
		a.Status("Migrating WhatsUp / Signum / Stanza…")
		a.async("Migrate", func() error {
			res, err := MigrateExistingClients(a.store, a.dataDir, a.cacheDir)
			if err != nil {
				return err
			}
			a.Status(fmt.Sprintf("Migrated WA:%d, Signal:%d, XMPP:%d messages (restart to activate copied sessions)",
				res.WhatsAppMessages, res.SignalMessages, res.XMPPMessages))
			a.markDirty("*")
			a.markDirty("*contacts")
			return nil
		})

	// ---- Plugins ----
	case "pluginsList":
		a.refreshPluginsJSON()
	case "pluginsReload":
		a.plugins.Reload()
		a.refreshPluginsJSON()
		a.Status("Reloaded plugins")
	case "pluginToggle":
		a.plugins.SetEnabled(x, y == "1")
		a.refreshPluginsJSON()
	case "pluginSetting":
		// no refresh: it rebuilds the cards and takes the focus away from the
		// field the user just moved on to
		if err := a.plugins.SetSetting(x, y, z); err != nil {
			a.statusError("Could not save the setting: " + err.Error())
		}
	case "openPluginsDir":
		qt.QDesktopServices_OpenUrl(qt.QUrl_FromLocalFile(a.plugins.Dir()))
	case "slashComplete":
		comps := a.plugins.Completions(x)
		keys := make([]string, len(comps))
		rows := make([][]any, len(comps))
		for i, c := range comps {
			keys[i] = c.Command
			rows[i] = []any{c.Command, c.Usage, c.Description, c.PluginName, c.Builtin}
		}
		a.slashModel.Reset(keys, rows)

	// ---- Core Chat Actions ----
	case "open":
		a.openChat(x)
	case "draft":
		a.store.SetDraft(x, strings.TrimSpace(y), z)
		a.markDirty("*drafts")
	case "find":
		hits := []FindHit{}
		if q := strings.TrimSpace(x); q != "" && a.current != "" {
			hits = append(hits, a.store.Find(a.current, q, 1000)...)
		}
		b, _ := json.Marshal(hits)
		a.set("findResults", string(b))
	case "reveal":
		if n, err := strconv.Atoi(x); err == nil && n > a.msgs.Len() {
			a.limit = n + pageSize/2
			a.refreshMessages()
		}
	case "switcher":
		a.refreshSwitcher(x)
	case "send":
		text := strings.TrimSpace(x)
		if text == "" || chat == "" {
			return
		}
		if m := a.plugins.Match(text); m != nil {
			a.dispatchSlash(chat, y, m)
			return
		}
		a.enqueue(outgoing{Chat: chat, Text: text, Reply: y, Preview: z != "nopreview"})
	case "sendFile", "sendDocument":
		if chat == "" {
			return
		}
		edits := a.edits[x]
		delete(a.edits, x)
		a.enqueue(outgoing{Chat: chat, Text: strings.TrimSpace(y), File: localPath(x), AsFile: cmd == "sendDocument", Reply: z, Edits: edits})
	case "outbox":
		a.outboxAction(x, y, strings.TrimSpace(z))
	case "latest":
		if x == chat && a.readingLatest(chat) {
			a.markDirty(chat)
		}
	case "imageSkills":
		b, _ := json.Marshal(map[string]any{"skills": listImageSkills(), "dir": imageSkillsDir(), "providers": imageProviders(),
			"skill": a.store.Setting("imageSkill"), "provider": a.store.Setting("imageProvider")})
		a.set("imageSkills", string(b))
	case "generateImage":
		a.store.SetSetting("imageSkill", x)
		a.store.SetSetting("imageProvider", y)
		if a.genCancel != nil {
			a.genCancel()
		}
		ctx, cancel := context.WithCancel(context.Background())
		a.genCancel = cancel
		settings := map[string]string{
			"openai_model": a.plugins.SettingValue("imagegen", "openai_model", ""),
			"gemini_model": a.plugins.SettingValue("imagegen", "gemini_model", ""),
		}
		go func() {
			status := func(s string) {
				if ctx.Err() == nil {
					mainthread.Start(func() { a.set("genStatus", s) })
				}
			}
			p, err := generateImage(ctx, settings, x, y, strings.TrimSpace(z), filepath.Join(a.cacheDir, "generated"), status)
			if ctx.Err() != nil {
				return
			}
			r := ""
			if err != nil {
				r = "!" + err.Error()
			} else {
				r = qt.QUrl_FromLocalFile(p).ToString()
			}
			mainthread.Start(func() { a.set("imageResult", ""); a.set("imageResult", r) })
		}()
	case "cancelImage":
		if a.genCancel != nil {
			a.genCancel()
			a.genCancel = nil
		}
	case "musicDiaryOpen":
		cfg := loadMusicDiaryConfig(a.store)
		if strings.TrimSpace(x) != "" {
			cfg = parseMusicDiaryArgs(x, cfg)
			saveMusicDiaryConfig(a.store, cfg)
		}
		b, _ := json.Marshal(cfg)
		a.set("musicDiaryState", "")
		a.set("musicDiaryState", string(b))
		a.previewMusicDiary(cfg)
	case "musicDiaryProfile":
		cfg := loadMusicDiaryConfig(a.store)
		base, user, err := parseMusicDiaryProfile(x, cfg.BaseURL)
		if base != "" {
			cfg.BaseURL = base
		}
		if err != nil {
			if base != "" {
				saveMusicDiaryConfig(a.store, cfg)
				b, _ := json.Marshal(cfg)
				a.set("musicDiaryState", "")
				a.set("musicDiaryState", string(b))
			}
			a.setMusicDiaryPreview(false, "", "", err.Error())
			return
		}
		cfg.User = user
		saveMusicDiaryConfig(a.store, cfg)
		b, _ := json.Marshal(cfg)
		a.set("musicDiaryState", "")
		a.set("musicDiaryState", string(b))
		a.previewMusicDiary(cfg)
	case "musicDiaryPreview":
		cfg := loadMusicDiaryConfig(a.store)
		if x != "" {
			_ = json.Unmarshal([]byte(x), &cfg)
		}
		cfg = normalizeMusicDiaryConfig(cfg)
		saveMusicDiaryConfig(a.store, cfg)
		a.previewMusicDiary(cfg)
	case "musicDiaryCancel":
		if a.mdCancel != nil {
			a.mdCancel()
			a.mdCancel = nil
		}
	case "blurPreview":
		var r []float64
		for _, f := range strings.Split(y, ",") {
			v, _ := strconv.ParseFloat(f, 64)
			r = append(r, v)
		}
		if len(r) != 4 {
			return
		}
		go func() {
			out, err := blurPreview(localPath(x), r, filepath.Join(a.cacheDir, "blur"))
			u := ""
			if err == nil {
				u = qt.QUrl_FromLocalFile(out).ToString()
			}
			mainthread.Start(func() { a.set("blurReady", x+"\n"+y+"\n"+u) })
		}()
	case "setEdits":
		if a.edits == nil {
			a.edits = map[string]string{}
		}
		if y == "" {
			delete(a.edits, x)
		} else {
			a.edits[x] = y
		}
	case "dropFiles":
		a.handleDrop(chat, x)
	case "attachmentSizes":
		var paths []string
		if json.Unmarshal([]byte(x), &paths) != nil {
			return
		}
		go func() {
			type description struct{ Size, WA, Signal string }
			sizes := map[string]description{}
			for _, p := range paths {
				if f, err := os.Stat(localPath(p)); err == nil && f.Mode().IsRegular() {
					base, _, _ := strings.Cut(attachmentMIME(localPath(p), nil), ";")
					sizes[p] = description{humanSize(uint64(f.Size())), attachmentKind(ProtoWA, base), attachmentKind(ProtoSig, base)}
				}
			}
			data, _ := json.Marshal(sizes)
			mainthread.Start(func() {
				if a.root.Property("attachmentRequest").ToString() == x {
					a.set("attachmentSizes", string(data))
				}
			})
		}()
	case "attachFrame":
		go func() {
			frame := a.previews.AttachmentFrame(a.cacheDir, localPath(x))
			if frame != "" {
				frame = "file://" + frame
			}
			mainthread.Start(func() { a.set("attachFrame", x+"\n"+frame) })
		}()
	case "edit":
		if t := strings.TrimSpace(y); chat != "" && t != "" {
			a.enqueue(outgoing{Chat: chat, Edit: x, Text: t})
		}
	case "delete":
		if b := a.backendFor(chat); b != nil {
			a.async("Delete", func() error { return b.Revoke(chat, x) })
		}
	case "react":
		a.emoji.Use(y)
		if b := a.backendFor(chat); b != nil {
			a.async("Reaction", func() error { return b.React(chat, x, y) })
		}
	case "typing":
		if b := a.backendFor(chat); b != nil {
			go b.Typing(chat)
		}
	case "more":
		if a.msgs.Len() >= a.limit {
			a.limit += pageSize
			a.refreshMessages()
		} else if b := a.backendFor(chat); b != nil && b.Caps().LoadOlder {
			go b.RequestOlder(chat)
		}
	case "openMedia":
		a.withMedia(chat, x, cmd, func(p string) { qt.QDesktopServices_OpenUrl(qt.QUrl_FromLocalFile(p)) })
	case "openWith":
		a.withMedia(chat, x, cmd, func(p string) {
			if a.portal == nil {
				qt.QDesktopServices_OpenUrl(qt.QUrl_FromLocalFile(p))
				return
			}
			go func() {
				if err := a.portal.OpenWith(p); err != nil {
					a.statusError("Open with failed: " + err.Error())
				}
			}()
		})
	case "cancelTransfer":
		if tr := a.transfers[x]; tr != nil && tr.chat == chat {
			tr.stop()
			a.showProgress()
		}
	case "downloadAction":
		if f, ok := a.failedDownloads[x]; ok && f.chat == chat {
			delete(a.failedDownloads, x)
			a.showOutbox()
			if y == "retry" {
				a.command(f.cmd, f.id, "", "")
			}
		}
	case "view":
		id := x
		a.download(chat, id, cmd, y, func(p string) {
			if p != "" && !strings.HasPrefix(id, "avatar:") {
				if m, ok := a.store.Message(chat, id); ok && (m.Media == "" || strings.HasSuffix(m.Media, "_thumb.jpg")) && m.Kind != "viewonce" {
					a.store.SetMedia(chat, id, p)
					a.markDirty(chat)
				}
			}
			if a.current == chat {
				url := ""
				if p != "" {
					url = qt.QUrl_FromLocalFile(p).ToString()
				}
				a.set("viewerReady", "")
				a.set("viewerReady", id+"\n"+url)
			}
		})
	case "pickFiles":
		if a.portal == nil {
			return
		}
		go func() {
			u, err := a.portal.OpenFiles("Send files")
			if err != nil && err != errCancelled {
				a.statusError("File chooser failed: " + err.Error())
			}
			if len(u) > 0 {
				mainthread.Start(func() {
					a.set("pickedFiles", "")
					a.set("pickedFiles", strings.Join(u, "\n"))
				})
			}
		}()
	case "waveform":
		if m, ok := a.store.Message(chat, x); ok && (m.Kind == "voice" || m.Kind == "audio") && m.Media != "" && !m.Deleted {
			a.previews.Get(m.Media, "waveform", func() { a.markDirty(chat) })
		}
	case "loadAudio":
		a.download(chat, x, cmd, "", func(p string) {
			if p == "" {
				if a.current == chat {
					a.set("audioFailure", "")
					a.set("audioFailure", x)
				}
				return
			}
			a.store.SetMedia(chat, x, p)
			a.markDirty(chat)
		})
	case "save":
		a.withMedia(chat, x, cmd, func(p string) {
			a.async("Save", func() error {
				var err error
				name := a.saveName(x, p)
				dir := qt.QStandardPaths_WritableLocation(qt.QStandardPaths__DownloadLocation)
				var dst string
				if a.portal != nil {
					dst, err = a.portal.SaveFile("Save file", name, dir)
					if err == errCancelled {
						return nil
					}
					if err != nil {
						return err
					}
				} else {
					dst = uniquePath(filepath.Join(dir, name))
				}
				if err := copyFile(p, dst); err != nil {
					return err
				}
				a.Status("Saved to " + dst)
				return nil
			})
		})
	case "linkPreview":
		u := x
		show := func(lp *LinkPreview) {
			if lp == nil {
				lp = &LinkPreview{}
			}
			out := *lp
			out.URL = u
			if out.Image != "" {
				out.Image = "file://" + out.Image
			}
			b, _ := json.Marshal(out)
			a.set("composerLink", string(b))
		}
		if u == "" {
			a.set("composerLink", "")
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			lp := a.links.Fetch(ctx, u)
			cancel()
			mainthread.Start(func() { show(lp) })
		}()
	case "copyImage":
		a.withMedia(chat, x, cmd, func(p string) {
			img := qt.NewQImage8(p)
			if img.IsNull() {
				a.statusError("Couldn't read this image")
				return
			}
			qt.QGuiApplication_Clipboard().SetImage(img)
			a.Status("Image copied")
		})
	case "copy":
		qt.QGuiApplication_Clipboard().SetText(x)
	case "paste":
		files := clipboardFiles(
			qt.QGuiApplication_Clipboard().MimeData(),
			func() *qt.QImage { return qt.QGuiApplication_Clipboard().Image() },
			a.cacheDir,
		)
		a.set("pastedFiles", strings.Join(files, "\n"))
	case "link":
		if key, ok := strings.CutPrefix(x, "spoiler:"); ok {
			a.revealedSpoilers[key] = !a.revealedSpoilers[key]
			a.refreshMessages()
			return
		}
		qt.QDesktopServices_OpenUrl(qt.NewQUrl3(x))
	case "expireTimer":
		if b := a.backendFor(x); b != nil {
			if secs, err := strconv.ParseUint(y, 10, 32); err == nil {
				a.async("Disappearing timer", func() error { return b.SetExpireTimer(x, uint32(secs)) })
			}
		}
	case "encrypt":
		if b := a.backendFor(x); b != nil {
			a.async("Encryption", func() error { return b.SetEncrypted(x, y == "1") })
		}
	case "search":
		a.refreshChats()
	case "toggleArchived":
		a.showArchived = !a.showArchived
		a.refreshChats()
	case "pin":
		if b := a.backendFor(x); b != nil {
			a.async("Pin", func() error { return b.SetPinned(x, y == "1") })
		}
	case "archive":
		a.archive(x, y == "1")
	case "undoNotice":
		a.finishUndo(x == "restore")
	case "reducedMotion":
		a.store.SetSetting("reducedMotion", x)
		a.set("reducedMotion", x == "1")
	case "deleteChat":
		if b := a.backendFor(x); b != nil {
			a.async("Delete chat", func() error { return b.DeleteChat(x) })
		}
	case "mute":
		var d time.Duration
		switch y {
		case "-1":
			d = -1
		case "0":
		default:
			var h int
			fmt.Sscan(y, &h)
			d = time.Duration(h) * time.Hour
		}
		if b := a.backendFor(x); b != nil {
			a.async("Mute", func() error { return b.SetMuted(x, d) })
		}
	case "muteAll":
		a.muteAll = x == "1"
		a.store.SetSetting("muteAll", x)
		a.set("muteAll", a.muteAll)
	case "layout":
		a.store.SetSetting("layout", x)
		a.set("pageLayout", x != "bubbles")
	case "reading":
		size := readingValue(x, 15, 12, 24)
		width := readingValue(y, 680, 420, 1080)
		a.store.SetSetting("messageSize", strconv.Itoa(size))
		a.store.SetSetting("columnWidth", strconv.Itoa(width))
		a.set("messageSize", size)
		a.set("columnWidth", width)
	case "theme":
		a.store.SetSetting("theme", x)
		a.set("themeMode", x)
	case "markRead":
		if b := a.backendFor(x); b != nil {
			b.MarkRead(x)
			a.markDirty("")
		}
	case "newChat": // "wa:<num>", "sig:<num|uname>", "xmpp:<jid>"
		proto, raw := splitChatID(x)
		b := a.backends[proto]
		if b == nil {
			a.statusError("Account not available for " + x)
			return
		}
		a.Status("Looking up " + raw + "…")
		go func() {
			jid, err := b.CheckContact(raw)
			if err != nil {
				a.statusError(err.Error())
				return
			}
			a.Status("")
			mainthread.Start(func() {
				a.openChat(jid)
				a.set("numberResolved", "")
				a.set("numberResolved", jid)
			})
		}()
	case "emojiGroup":
		if x == "Recent" {
			a.setEmojis(a.emoji.Recent())
		} else {
			a.setEmojis(a.emoji.Group(x))
		}
	case "emojiSearch":
		if strings.TrimSpace(x) == "" {
			a.setEmojis(a.emoji.Recent())
		} else {
			a.setEmojis(a.emoji.Search(x, 400))
		}
	case "emojiUse":
		a.emoji.Use(x)
	case "complete":
		var keys []string
		var rows [][]any
		if len([]rune(x)) >= 2 {
			for _, e := range a.emoji.Search(x, 8) {
				keys = append(keys, e.Char+e.Code)
				rows = append(rows, []any{e.Char, e.Code})
			}
		}
		a.completions.Reset(keys, rows)
	case "pickSearch":
		a.refreshPick(x)
	case "forward":
		dsts := strings.Split(y, ",")
		a.Status(fmt.Sprintf("Forwarding to %s…", plural(len(dsts), "chat")))
		a.async("Forward", func() error {
			err := a.forwardCrossProtocol(chat, x, dsts)
			if err == nil {
				a.Status("Forwarded")
			}
			return err
		})
	case "info":
		a.loadInfo(chat)
	case "infoMore":
		if a.infoLimits != nil {
			a.infoLimits[x] += infoPage
			a.loadInfoMedia(chat)
		}
	case "exact":
		a.set("exactEmoji", a.emoji.Exact(x))
	}
}

func (a *App) forwardCrossProtocol(srcChat, id string, dsts []string) error {
	srcProto, _ := splitChatID(srcChat)
	var sameProto, crossProto []string
	for _, d := range dsts {
		if d == "" {
			continue
		}
		if p, _ := splitChatID(d); p == srcProto {
			sameProto = append(sameProto, d)
		} else {
			crossProto = append(crossProto, d)
		}
	}
	if len(sameProto) > 0 {
		if b := a.backendFor(srcChat); b != nil {
			if err := b.Forward(srcChat, id, sameProto); err != nil {
				return err
			}
		}
	}
	if len(crossProto) == 0 {
		return nil
	}
	m, ok := a.store.Message(srcChat, id)
	if !ok {
		return errors.New("message not found")
	}
	var mediaFile string
	if m.Kind != "" {
		if b := a.backendFor(srcChat); b != nil {
			if p, err := b.DownloadMedia(context.Background(), srcChat, id); err == nil {
				mediaFile = p
			}
		}
	}
	for _, d := range crossProto {
		dstB := a.backendFor(d)
		if dstB == nil {
			continue
		}
		if mediaFile != "" {
			if err := dstB.SendFile(context.Background(), d, mediaFile, m.Text, "", false); err != nil {
				return err
			}
		} else if m.Text != "" {
			if err := dstB.SendText(d, m.Text, "", true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) setMusicDiaryPreview(loading bool, localURL, badgeURL, errMsg string) {
	b, _ := json.Marshal(map[string]any{
		"loading":  loading,
		"localUrl": localURL,
		"badgeUrl": badgeURL,
		"error":    errMsg,
	})
	a.set("musicDiaryPreview", "")
	a.set("musicDiaryPreview", string(b))
}

func (a *App) previewMusicDiary(cfg MusicDiaryConfig) {
	if a.mdCancel != nil {
		a.mdCancel()
		a.mdCancel = nil
	}
	a.mdSeq++
	seq := a.mdSeq

	badgeURL, err := musicDiaryBadgeURL(cfg)
	if err != nil {
		msg := err.Error()
		if errors.Is(err, errMusicDiaryUserRequired) {
			msg = ""
		}
		a.setMusicDiaryPreview(false, "", "", msg)
		return
	}

	a.setMusicDiaryPreview(true, "", badgeURL, "")
	ctx, cancel := context.WithCancel(context.Background())
	a.mdCancel = cancel
	go func() {
		p, err := fetchMusicDiaryBadge(ctx, badgeURL, filepath.Join(a.cacheDir, "musicdiary"))
		if ctx.Err() != nil {
			return
		}
		localURL, errMsg := "", ""
		if err != nil {
			errMsg = err.Error()
		} else {
			localURL = qt.QUrl_FromLocalFile(p).ToString()
		}
		mainthread.Start(func() {
			if seq != a.mdSeq {
				return
			}
			a.setMusicDiaryPreview(false, localURL, badgeURL, errMsg)
		})
	}()
}

func (a *App) EnableTray() {
	a.tray = NewTray(a.iconPath, func() {
		a.trayN++
		a.set("trayToggle", a.trayN)
	})
	a.set("trayAvailable", a.tray != nil)
}

func (a *App) refreshPick(q string) {
	q = strings.ToLower(strings.TrimSpace(q))
	var keys []string
	var rows [][]any
	seen := map[string]bool{}
	add := func(jid, name, sub string) {
		if seen[jid] || (q != "" && !strings.Contains(strings.ToLower(name), q) && !strings.Contains(strings.ToLower(jid), q)) {
			return
		}
		seen[jid] = true
		keys = append(keys, jid)
		rows = append(rows, []any{jid, name, sub, a.avatars.Get(jid), initials(name), nameColor(jid)})
	}
	for _, c := range a.store.Chats() {
		p, _ := splitChatID(c.JID)
		name := a.chatTitle(c)
		sub := protoLabel(p)
		if isGroupChat(c.JID) {
			sub += " Group"
		}
		add(c.JID, name, sub)
	}
	if q != "" {
		for _, ct := range a.contactList() {
			add(ct.JID, ct.Name, protoLabel(ct.Proto)+" Contact")
		}
	}
	if len(keys) > 300 {
		keys, rows = keys[:300], rows[:300]
	}
	a.pickModel.Reset(keys, rows)
}

func (a *App) loadInfo(chat string) {
	if chat == "" {
		return
	}
	b := a.backendFor(chat)
	if b == nil {
		return
	}
	isGroup := isGroupChat(chat)
	name := b.DisplayName(chat)
	sub := b.Subtitle(chat)
	if chat != a.infoChat || a.infoLimits == nil {
		a.infoChat = chat
		a.infoLimits = map[string]int{"media": infoPage, "files": infoPage, "links": infoPage}
		a.common.Reset(nil, nil)
	}
	details := a.infoDetails(chat, isGroup)
	a.setInfoDetails(details)
	a.set("infoName", name)
	a.set("infoSub", sub)
	a.set("infoAbout", "")
	a.set("infoCreated", "")
	a.set("infoAvatar", a.avatars.Get(chat))
	a.set("infoInitials", initials(name))
	a.set("infoColor", nameColor(chat))
	a.members.Reset(nil, nil)

	a.loadInfoMedia(chat)
	if isGroup {
		a.common.Reset(nil, nil)
	} else {
		go a.loadCommonGroups(chat)
	}

	go func() {
		if p, err := a.avatars.Full(chat); err == nil && p != "" {
			mainthread.Start(func() {
				if a.current == chat {
					a.set("infoAvatar", "file://"+p)
				}
			})
		}
	}()
	go func() {
		info, err := b.Info(chat)
		if err != nil {
			return
		}
		mainthread.Start(func() {
			if a.current != chat {
				return
			}
			a.set("infoAbout", info.About)
			if len(info.Details) > 0 {
				a.setInfoDetails(append(append([]infoDetail{}, details...), info.Details...))
			}
			if !info.Created.IsZero() {
				a.set("infoCreated", "Created "+info.Created.Format("2 January 2006"))
			}
			if isGroup {
				a.set("infoSub", "Group · "+plural(len(info.Participants), "member"))
				own := b.OwnChatID()
				order := map[string]int{"Owner": 0, "Admin": 1, "": 2}
				ps := info.Participants
				sort.SliceStable(ps, func(i, j int) bool {
					if (ps[i].JID == own) != (ps[j].JID == own) {
						return ps[i].JID == own
					}
					if order[ps[i].Admin] != order[ps[j].Admin] {
						return order[ps[i].Admin] < order[ps[j].Admin]
					}
					return strings.ToLower(b.DisplayName(ps[i].JID)) < strings.ToLower(b.DisplayName(ps[j].JID))
				})
				var keys []string
				var rows [][]any
				for _, p := range ps {
					n := b.DisplayName(p.JID)
					if p.JID == own {
						n = "You"
					}
					keys = append(keys, p.JID)
					rows = append(rows, []any{p.JID, n, b.Subtitle(p.JID), a.avatars.Get(p.JID), initials(n), nameColor(p.JID), p.Admin})
				}
				a.members.Reset(keys, rows)
			}
		})
	}()
}

func uniquePath(p string) string {
	if _, err := os.Stat(p); err != nil {
		return p
	}
	ext := filepath.Ext(p)
	base := strings.TrimSuffix(p, ext)
	for i := 1; ; i++ {
		c := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if _, err := os.Stat(c); err != nil {
			return c
		}
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (a *App) setEmojis(list []Emoji) {
	keys := make([]string, len(list))
	rows := make([][]any, len(list))
	for i, e := range list {
		keys[i] = e.Char
		rows[i] = []any{e.Char, e.Name}
	}
	a.emojis.Reset(keys, rows)
}

// ---- MultiUI interface ----

func (a *App) ProtoShowQR(proto, code string) {
	png, err := qrcode.Encode(code, qrcode.Medium, 512)
	if err != nil {
		return
	}
	p := filepath.Join(a.cacheDir, "qr_"+proto+".png")
	if os.WriteFile(p, png, 0o600) != nil {
		return
	}
	title := "Link " + protoLabel(proto) + " to Chorus"
	steps := []string{"Open " + protoLabel(proto) + " on your phone", "Go to Settings → Linked devices", "Tap “Link a device” and scan this code"}
	mainthread.Start(func() {
		a.qrN++
		a.qrProto = proto
		a.set("qrTitle", title)
		a.root.SetProperty("qrSteps", qt.NewQVariant15(steps))
		a.set("qrSource", fmt.Sprintf("file://%s?%d", p, a.qrN))
	})
}

func (a *App) ProtoShowLogin(proto, jid, errMsg string) {
	if proto == ProtoXMPP {
		mainthread.Start(func() {
			if jid != "" {
				a.set("xmppLoginJid", jid)
			}
			a.set("xmppLoginError", errMsg)
			a.set("xmppLoginOpen", true)
		})
	}
}

func (a *App) ProtoLoggedIn(proto string) {
	a.protoMu.Lock()
	a.protoStatus[proto] = ""
	a.protoMu.Unlock()
	mainthread.Start(func() {
		if a.qrProto == proto {
			a.set("qrSource", "")
		}
		if proto == ProtoXMPP {
			a.set("xmppLoginOpen", false)
		}
	})
	a.refreshAccountsJSON()
	a.markDirty("*contacts")
}

func (a *App) ProtoLoggedOut(proto string) {
	a.protoMu.Lock()
	a.protoStatus[proto] = "Signed out"
	a.protoMu.Unlock()
	a.refreshAccountsJSON()
}

func (a *App) ProtoStatus(proto, text string) {
	a.protoMu.Lock()
	a.protoStatus[proto] = text
	a.protoMu.Unlock()
	a.refreshAccountsJSON()
	// The account banner tracks connection attempts. Avoid a new toast per retry.
	if text == "" || text == "Connected" || strings.HasPrefix(text, "Syncing message history") ||
		strings.HasPrefix(text, "Connecting") || strings.HasPrefix(text, "Reconnect in ") ||
		strings.HasPrefix(text, "Disconnected") {
		return
	}
	a.Status(protoLabel(proto) + ": " + text)
}

func (a *App) Status(text string)      { a.showStatus(text, false) }
func (a *App) statusError(text string) { a.showStatus(text, true) }
func (a *App) showStatus(text string, failed bool) {
	mainthread.Start(func() {
		a.set("statusText", "")
		a.set("statusError", failed)
		a.set("statusText", text)
	})
}

func (a *App) Changed(chat string)         { a.markDirty(chat) }
func (a *App) PresenceChanged(chat string) { a.markDirty("~" + chat) }

func (a *App) ChatRemoved(chat string) {
	mainthread.Start(func() {
		if a.undoChat == chat {
			a.finishUndo(false)
		}
		for key, tr := range a.transfers {
			if tr.chat == chat {
				tr.stop()
				delete(a.transfers, key)
			}
		}
		for key, f := range a.failedDownloads {
			if f.chat == chat {
				delete(a.failedDownloads, key)
			}
		}
		keep := a.outbox[:0]
		for _, o := range a.outbox {
			if o.Chat != chat {
				keep = append(keep, o)
			}
		}
		if len(keep) != len(a.outbox) {
			a.outbox = keep
			a.updateOutbox()
		}
		if _, ok := a.store.Chat(chat); !ok {
			if a.current == chat {
				a.closeChat()
			}
			a.notify.Clear(chat)
		}
		a.markDirty(chat)
	})
}

func (a *App) readingLatest(chat string) bool {
	return a.active && chat != "" && a.current == chat && a.root != nil && a.root.Property("readingLatest").ToBool()
}

func (a *App) Incoming(m Msg) {
	mainthread.Start(func() {
		if a.muteAll || a.readingLatest(m.Chat) {
			return
		}
		if c, ok := a.store.Chat(m.Chat); ok && c.Muted(time.Now().Unix()) {
			return
		}
		if now := time.Now(); now.Sub(a.soundAt) >= 1500*time.Millisecond {
			a.soundAt = now
			a.soundN++
			a.set("soundRequest", a.soundN)
		}
		p, _ := splitChatID(m.Chat)
		title := a.displayName(m.Chat) + " · " + protoLabel(p)
		body := m.Text
		if body == "" {
			body = kindLabel(m.Kind)
		}
		if isGroupChat(m.Chat) {
			name := m.SenderName
			if name == "" {
				name = a.displayName(m.Sender)
			}
			body = name + ": " + body
		}
		icon := localPath(a.avatars.Get(m.Chat))
		if i := strings.Index(icon, "?"); i > 0 {
			icon = icon[:i]
		}
		if icon == "" {
			icon = a.iconPath
		}
		go a.notify.Notify(m.Chat, title, body, icon)
	})
}

// ---- refresh coalescing ----

func (a *App) markDirty(chat string) {
	a.dirtyMu.Lock()
	a.dirty = true
	if chat == "" {
		chat = "*"
	}
	a.dirtyCur[chat] = true
	a.dirtyMu.Unlock()
}

func (a *App) flusher() {
	for range time.Tick(120 * time.Millisecond) {
		a.dirtyMu.Lock()
		if !a.dirty {
			a.dirtyMu.Unlock()
			continue
		}
		d := a.dirtyCur
		a.dirty = false
		a.dirtyCur = map[string]bool{}
		a.dirtyMu.Unlock()
		mainthread.Wait(func() {
			if d["*progress"] {
				a.showProgress()
				if len(d) == 1 {
					return
				}
			}
			if d["*contacts"] {
				a.contactsAt = time.Time{}
			}
			cur := a.current
			if (d["*"] || d[cur]) && a.readingLatest(cur) {
				if b := a.backendFor(cur); b != nil {
					b.MarkRead(cur)
				}
				a.notify.Clear(cur)
			}
			a.refreshChats()
			if cur == "" {
				return
			}
			if d["*"] || d["*avatars"] || d[cur] || d["~"+cur] {
				a.refreshHeader()
			}
			if d["*"] || d["*avatars"] || d[cur] {
				a.refreshMessages()
			}
			if d["*info"] || ((d["*"] || d[cur]) && a.infoLimits != nil && a.infoChat == cur && a.root.Property("infoOpen").ToBool()) {
				a.loadInfoMedia(cur)
			}
		})
	}
}

// ---- chats ----

func (a *App) Start() {
	a.refreshChats()
	a.refreshAccountsJSON()
}

func (a *App) contactList() []Contact {
	if time.Since(a.contactsAt) > time.Minute {
		var all []Contact
		for _, id := range a.backendOrder {
			if b := a.backends[id]; b != nil {
				all = append(all, b.Contacts()...)
			}
		}
		sort.Slice(all, func(i, j int) bool {
			return strings.ToLower(all[i].Name) < strings.ToLower(all[j].Name)
		})
		a.contacts = all
		a.contactsAt = time.Now()
	}
	return a.contacts
}

type sidebarFilter struct {
	category, protocol string
	archived           bool
}

func (f sidebarFilter) allowsProtocol(p string) bool {
	return f.protocol == "" || f.protocol == p
}

func (f sidebarFilter) allowsChat(c Chat, searching bool) bool {
	if !f.allowsProtocol(c.Proto()) {
		return false
	}
	// Global search also finds archived chats. Scoped searches stay in their list.
	if c.Archived != f.archived && !(searching && !f.archived && f.category == "") {
		return false
	}
	switch f.category {
	case "unread":
		return c.Unread > 0
	case "groups":
		return isGroupChat(c.JID)
	}
	return true
}

func (a *App) refreshChats() {
	q := strings.ToLower(strings.TrimSpace(a.root.Property("searchText").ToString()))
	rawQ := strings.TrimSpace(a.root.Property("searchText").ToString())
	filter := sidebarFilter{
		category: a.root.Property("chatFilter").ToString(),
		protocol: a.root.Property("protocolFilter").ToString(),
		archived: a.showArchived,
	}
	now := time.Now().Unix()
	unreadChats := 0
	var keys []string
	var rows [][]any
	total, archivedCount, archivedUnread := 0, 0, 0
	all := a.store.Chats()
	drafts, _ := a.store.Drafts()
	have := map[string]bool{}
	row := func(c Chat, name string) []any {
		p := c.Proto()
		preview := strings.ReplaceAll(c.LastText, "\n", " ")
		if preview == "" {
			preview = kindLabel(c.LastKind)
		}
		preview = stripMarkup(preview)
		if c.LastFromMe && preview != "" {
			preview = "You: " + preview
		}
		if r := []rune(preview); len(r) > 120 {
			preview = string(r[:120])
		}
		hasDraft := false
		if d, ok := drafts[c.JID]; ok && c.JID != a.current {
			preview, hasDraft = d, true
		}
		isTyping := false
		if b := a.backendFor(c.JID); b != nil {
			if tt, ok := b.PresenceText(c.JID); ok {
				preview, isTyping = tt, true
			}
		}
		for _, o := range a.outbox {
			if o.Chat == c.JID && o.Failure != "" {
				preview = "⚠ Send failed · Retry in chat"
				if o.Failure == "Upload cancelled" {
					preview = "Upload cancelled · Review in chat"
				}
				isTyping, hasDraft = false, false
				break
			}
		}
		return []any{c.JID, name, preview, shortTime(c.LastTS), c.Unread,
			a.avatars.Get(c.JID), initials(name), nameColor(c.JID), c.Pinned, c.Muted(now), c.Archived, "chat", isTyping, hasDraft,
			p, protoShort(p), protoColor(p)}
	}
	for _, c := range all {
		have[c.JID] = true
		if !c.Muted(now) && !c.Archived {
			total += c.Unread
		}
		if !c.Archived && c.Unread > 0 && filter.allowsProtocol(c.Proto()) {
			unreadChats++
		}
		if c.Archived {
			archivedCount++
			if c.Unread > 0 {
				archivedUnread++
			}
		}
	}
	switch {
	case q != "":
		num := normalizeNumber(q, a.anyOwnPhone())
		pq, isPhone := phoneQuery(q)
		uname, isUname := signalUsername(rawQ)
		typedJID := ""
		if isValidJID(q) {
			typedJID = bareJID(q)
		}
		matches := func(name, jid, phone, username string) bool {
			if isPhone {
				return pq != "" && strings.Contains(strings.TrimPrefix(phone, "+"), pq)
			}
			return strings.Contains(strings.ToLower(name), q) ||
				(username != "" && strings.Contains(strings.ToLower(username), strings.TrimPrefix(q, "@"))) ||
				strings.Contains(strings.ToLower(jid), q)
		}
		exact := false
		for _, c := range all {
			if !filter.allowsChat(c, true) {
				continue
			}
			name := a.chatTitle(c)
			p, raw := splitChatID(c.JID)
			var phone, username string
			if p == ProtoWA {
				phone, _, _ = strings.Cut(raw, "@")
			} else if ct, ok := a.store.Contact(c.JID); ok {
				phone, username = ct.Phone, ct.Username
			}
			if matches(name, raw, phone, username) {
				if (typedJID != "" && p == ProtoXMPP && raw == typedJID) ||
					(num != "" && strings.TrimPrefix(phone, "+") == num) ||
					(isUname && strings.EqualFold(username, uname)) {
					exact = true
				}
				keys = append(keys, c.JID)
				rows = append(rows, row(c, name))
			}
		}
		// Categories and the archive only contain existing conversations.
		if filter.archived || filter.category != "" {
			break
		}
		n := 0
		for _, ct := range a.contactList() {
			if n >= 50 {
				break
			}
			if have[ct.JID] {
				continue
			}
			p, raw := splitChatID(ct.JID)
			if filter.allowsProtocol(p) && matches(ct.Name, raw, ct.Phone, ct.Username) {
				sub := protoLabel(p)
				if ct.Username != "" {
					sub += " · @" + ct.Username
				} else if ct.Phone != "" {
					sub += " · +" + strings.TrimPrefix(ct.Phone, "+")
				} else if p == ProtoXMPP {
					sub += " · " + raw
				}
				keys = append(keys, "contact:"+ct.JID)
				rows = append(rows, []any{ct.JID, ct.Name, sub, "", 0,
					a.avatars.Get(ct.JID), initials(ct.Name), nameColor(ct.JID), false, false, false, "contact", false, false,
					p, protoShort(p), protoColor(p)})
				n++
			}
		}
		if !exact {
			if typedJID != "" && filter.allowsProtocol(ProtoXMPP) {
				keys = append([]string{"number:xmpp:" + typedJID}, keys...)
				rows = append([][]any{{ProtoXMPP + ":" + typedJID, "XMPP: " + typedJID, "Start a new XMPP chat", "", 0,
					"", "@", protoColor(ProtoXMPP), false, false, false, "number", false, false, ProtoXMPP, protoShort(ProtoXMPP), protoColor(ProtoXMPP)}}, rows...)
			} else if isUname && filter.allowsProtocol(ProtoSig) {
				keys = append([]string{"number:sig:" + uname}, keys...)
				rows = append([][]any{{ProtoSig + ":" + uname, "Signal: @" + uname, "Find Signal username", "", 0,
					"", "@", protoColor(ProtoSig), false, false, false, "number", false, false, ProtoSig, protoShort(ProtoSig), protoColor(ProtoSig)}}, rows...)
			} else if num != "" {
				if filter.allowsProtocol(ProtoSig) && a.isLoggedIn(ProtoSig) {
					keys = append([]string{"number:sig:" + num}, keys...)
					rows = append([][]any{{ProtoSig + ":" + num, "Signal: +" + num, "Start Signal chat", "", 0,
						"", "+", protoColor(ProtoSig), false, false, false, "number", false, false, ProtoSig, protoShort(ProtoSig), protoColor(ProtoSig)}}, rows...)
				}
				if filter.allowsProtocol(ProtoWA) && a.isLoggedIn(ProtoWA) {
					keys = append([]string{"number:wa:" + num}, keys...)
					rows = append([][]any{{ProtoWA + ":" + num, "WhatsApp: +" + num, "Start WhatsApp chat", "", 0,
						"", "+", protoColor(ProtoWA), false, false, false, "number", false, false, ProtoWA, protoShort(ProtoWA), protoColor(ProtoWA)}}, rows...)
				}
			}
		}
	default:
		if archivedCount > 0 && filter == (sidebarFilter{}) {
			keys = append(keys, "archive")
			rows = append(rows, []any{"", "Archived", plural(archivedCount, "chat"), "", archivedUnread,
				"", "", "", false, false, false, "archive", false, false, "", "", ""})
		}
		for _, c := range all {
			if filter.allowsChat(c, false) {
				keys = append(keys, c.JID)
				rows = append(rows, row(c, a.chatTitle(c)))
			}
		}
	}
	a.chats.Update(keys, rows)
	a.set("unreadChats", unreadChats)
	a.set("totalUnread", total)
	a.tray.SetUnread(total)
	a.set("showArchived", a.showArchived)
}

func (a *App) refreshHeader() {
	if a.current == "" {
		return
	}
	b := a.backendFor(a.current)
	p, _ := splitChatID(a.current)
	name := a.displayName(a.current)
	sub := ""
	typing := false
	var caps BackendCaps
	if b != nil {
		caps = b.Caps()
		sub, typing = b.PresenceText(a.current)
		if sub == "" {
			sub = b.Subtitle(a.current)
		}
	}
	c, _ := a.store.Chat(a.current)
	a.set("currentName", name)
	a.set("currentSubtitle", sub)
	a.set("currentTyping", typing)
	a.set("currentAvatar", a.avatars.Get(a.current))
	a.set("currentInitials", initials(name))
	a.set("currentColor", nameColor(a.current))
	a.set("currentPinned", c.Pinned)
	// Keep the visible history in the model as new messages arrive.
	if c.Unread > a.unreadCount && !a.readingLatest(a.current) {
		a.limit += c.Unread - a.unreadCount
	}
	if c.Unread > 0 && a.unreadCount == 0 {
		a.unreadAnchor = a.store.FirstUnread(a.current, c.Unread).ID
	}
	a.unreadCount = c.Unread
	a.set("currentUnread", c.Unread)
	a.set("currentArchived", c.Archived)
	a.set("currentMuted", c.Muted(time.Now().Unix()))
	a.set("currentProto", p)
	a.set("currentProtoLabel", protoLabel(p))
	a.set("currentProtoColor", protoColor(p))
	a.set("currentHasExpireTimer", caps.ExpireTimer)
	a.set("currentExpireTimer", formatExpireTimer(c.ExpireTimer))
	a.set("currentHasOMEMO", caps.OMEMO)
	a.set("currentEncrypted", c.Encrypted)
	a.set("currentHasLoadOlder", caps.LoadOlder)
}

func (a *App) openChat(jid string) {
	if jid == "" {
		return
	}
	if jid == a.current {
		a.set("currentJid", jid)
		return
	}
	a.current = jid
	c, _ := a.store.Chat(jid)
	first := a.store.FirstUnread(jid, c.Unread)
	a.unreadAnchor = first.ID
	a.unreadCount = c.Unread
	a.limit = max(pageSize, first.Depth+20)
	a.set("openUnread", "")
	a.set("currentJid", jid)
	a.showOutbox()
	a.refreshHeader()
	a.msgs.Reset(nil, nil)
	a.refreshMessages()
	// Let Qt position the list before considering the conversation read.
	a.set("openUnread", first.ID)
	a.markDirty("")
}

func (a *App) closeChat() {
	a.current = ""
	a.set("currentJid", "")
	a.msgs.Reset(nil, nil)
}

// ---- messages ----

var durRe = regexp.MustCompile(`\((\d+)s\)`)

func (a *App) refreshMessages() {
	msgs := a.store.Messages(a.current, a.limit)
	b := a.backendFor(a.current)
	isGroup := isGroupChat(a.current)
	own, ownName := "", "You"
	if b != nil {
		own = b.OwnChatID()
		ownName = b.OwnName()
	}
	n := len(msgs)

	markerID := a.unreadAnchor

	keys := make([]string, 0, n)
	rows := make([][]any, 0, n)
	for i := n - 1; i >= 0; i-- {
		m := msgs[i]
		t := time.Unix(m.TS, 0)
		var prev *Msg
		if i > 0 {
			prev = &msgs[i-1]
		}
		day := ""
		if prev == nil || !sameDay(t, time.Unix(prev.TS, 0)) {
			day = dayLabel(t)
		}
		first := prev == nil || day != "" || prev.FromMe != m.FromMe || prev.Sender != m.Sender ||
			m.TS-prev.TS > 600 || m.ID == markerID
		showSender := isGroup && !m.FromMe && first
		senderName, avatar, ini := "", "", ""
		if first {
			if m.FromMe {
				senderName, avatar, ini = "You", a.avatars.Get(own), initials(ownName)
			} else {
				senderName = m.SenderName
				if senderName == "" {
					senderName = a.displayName(m.Sender)
				}
				avatar, ini = a.avatars.Get(m.Sender), initials(senderName)
			}
		}
		kind := m.Kind
		media := ""
		if m.Media != "" {
			media = "file://" + m.Media
		}
		if b != nil && (kind == "image" || kind == "sticker") && !m.Deleted &&
			(m.Media == "" || strings.HasSuffix(m.Media, "_thumb.jpg")) {
			b.AutoDownload(a.current, m.ID)
		}
		fileInfo, preview, snippet, viewKind, local := "", "", "", "", ""
		switch kind {
		case "image", "sticker":
			viewKind = "image"
		case "viewonce":
			if att := m.Meta.Attachment; att != nil && !att.Consumed && (att.CDNKey != "" || att.CDNID != 0) {
				if strings.HasPrefix(att.Mime, "video/") {
					viewKind = "video"
					fileInfo = "View-once video"
				} else {
					viewKind = "image"
					fileInfo = "View-once photo"
				}
			} else {
				fileInfo = "Viewed"
			}
		case "video":
			viewKind = "video"
			if b != nil && !m.Deleted {
				isThumb := strings.HasSuffix(m.Media, "_thumb.jpg")
				isSentThumb := isThumb && strings.HasPrefix(filepath.Base(m.Media), "sent_")
				if !isThumb {
					media = ""
				}
				if !isSentThumb {
					if mi, ok := b.MediaInfo(a.current, m.ID); ok {
						fileInfo = fileLabel(MediaInfo{Size: mi.Size})
						if mi.Local != "" {
							chat := a.current
							if p := a.previews.Get(mi.Local, "video", func() { a.markDirty(chat) }); p != "" {
								media = "file://" + p
							}
						} else if mi.Size <= 32<<20 && n-i <= 40 {
							b.AutoDownload(a.current, m.ID)
						}
					}
				}
			}
		}
		if b != nil && kind == "document" && !m.Deleted {
			if mi, ok := b.MediaInfo(a.current, m.ID); ok {
				name := mi.Name
				typ := previewType(mi.Mime, name)
				fileInfo = fileLabel(mi)
				if typ == "image" || typ == "video" {
					viewKind = typ
				}
				if mi.Local != "" {
					local = "file://" + mi.Local
					chat := a.current
					switch typ {
					case "image":
						preview = local
					case "text":
						snippet = textSnippet(mi.Local)
					case "pdf", "video":
						if p := a.previews.Get(mi.Local, typ, func() { a.markDirty(chat) }); p != "" {
							preview = "file://" + p
						}
					}
				} else if typ != "" && typ != "audio" && mi.Size <= 16<<20 && n-i <= 40 {
					b.AutoDownload(a.current, m.ID)
				}
				if preview == "" && strings.HasSuffix(m.Media, "_thumb.jpg") {
					preview = media
				}
			}
		}

		var lp *LinkPreview
		if !m.Deleted && (kind == "" || kind == "image" || kind == "video") {
			if u := firstURL(m.Text); u != "" {
				chat := a.current
				lp = a.links.Get(u, m.Meta.Preview, m.Raw, m.FromMe, func() { a.markDirty(chat) })
			}
		}
		if lp == nil {
			lp = &LinkPreview{}
		}
		linkImage := ""
		if lp.Image != "" {
			linkImage = "file://" + lp.Image
		}

		text := m.Text
		duration := ""
		switch kind {
		case "voice", "audio":
			if m.Media != "" && !m.Deleted && !fileEmpty(m.Media+".waveform.png") {
				preview = qt.QUrl_FromLocalFile(m.Media + ".waveform.png").ToString()
			}
			if mm := durRe.FindStringSubmatch(text); mm != nil {
				var s int
				fmt.Sscan(mm[1], &s)
				duration = fmt.Sprintf("%d:%02d", s/60, s%60)
			}
			if kind == "voice" || strings.HasPrefix(text, "🎵 Audio (") {
				text = ""
			}
		case "sticker", "viewonce":
			text = ""
		}

		quoteName, quoteColor, quoteThumb, quoteVideo := "", "", "", false
		if m.QuoteID != "" {
			chat := a.current
			if b != nil {
				var thumb string
				thumb, quoteVideo = b.QuoteThumb(chat, m, func(local string) string {
					return a.previews.Get(local, "video", func() { a.markDirty(chat) })
				})
				if thumb != "" {
					quoteThumb = "file://" + thumb
				}
			}
			if m.QuoteSender == own {
				quoteName = "You"
			} else {
				quoteName = a.displayName(m.QuoteSender)
			}
			quoteColor = nameColor(m.QuoteSender)
		}
		unreadMarker := ""
		if m.ID == markerID {
			unreadMarker = "New messages"
		}
		keys = append(keys, m.ID)
		rows = append(rows, []any{m.ID, m.FromMe, a.formatBody(a.current, text, m.Meta.BodyRanges, m.ID), text, t.Format("15:04"), m.Status, kind, media, duration,
			senderName, nameColor(m.Sender), showSender, avatar, ini, day, unreadMarker,
			m.QuoteID, quoteName, m.QuoteText, quoteColor, quoteThumb, quoteVideo, reactionSummary(m.Reactions), m.Edited, m.Deleted, first, m.Forwarded,
			fileInfo, preview, snippet, viewKind, local,
			lp.URL, lp.Title, lp.Desc, lp.Site, linkImage, lp.Video, dayLabel(t)})
	}
	a.msgs.Update(keys, rows)
	hasMore := n >= a.limit || (b != nil && b.Caps().LoadOlder && n > 0)
	a.set("hasMore", hasMore)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func reactionSummary(r map[string]string) string {
	if len(r) == 0 {
		return ""
	}
	count := map[string]int{}
	var order []string
	for _, e := range r {
		if count[e] == 0 {
			order = append(order, e)
		}
		count[e]++
	}
	sort.Slice(order, func(i, j int) bool {
		if count[order[i]] != count[order[j]] {
			return count[order[i]] > count[order[j]]
		}
		return order[i] < order[j]
	})
	var b strings.Builder
	for i, e := range order {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(e)
		if count[e] > 1 {
			fmt.Fprintf(&b, "%d", count[e])
		}
	}
	return b.String()
}

// ---- formatting helpers ----

func (a *App) formatBody(chat, s string, ranges []BodyRangeMeta, msgID string) string {
	if s == "" {
		return ""
	}
	if len(ranges) == 0 && isJumboEmoji(s) {
		return `<span style="font-size:36px">` + html.EscapeString(s) + `</span>`
	}
	st := markupStyle{codeBg: "#12101d", quoteBar: "#8e7dff", mention: "#a99bff", spoilerBg: "#3a3556"}
	if !a.root.Property("isDark").ToBool() {
		st = markupStyle{codeBg: "#ece9fb", quoteBar: "#5a49d6", mention: "#4c3bc4", spoilerBg: "#c7c0ec"}
	}
	p, _ := splitChatID(chat)
	if p == ProtoSig {
		return renderSignalMarkup(s, ranges, st, func(aci string) string {
			return a.displayName(joinChatID(ProtoSig, aciChatID(aci)))
		}, msgID, a.revealedSpoilers)
	}
	return renderMarkup(s, st, func(num string) string {
		if p == ProtoWA {
			return a.displayName(joinChatID(ProtoWA, num+"@s.whatsapp.net"))
		}
		return ""
	})
}

func isJumboEmoji(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	pictos := 0
	for _, r := range s {
		switch {
		case r == 0x200d || (r >= 0xfe00 && r <= 0xfe0f) || (r >= 0x1f3fb && r <= 0x1f3ff) || r == ' ':
		case r >= 0x1f000 || (r >= 0x2600 && r <= 0x27bf) || (r >= 0x2b00 && r <= 0x2bff) || unicode.Is(unicode.So, r):
			pictos++
		default:
			return false
		}
	}
	return pictos > 0 && pictos <= 3
}

func nameColor(s string) string {
	h := fnv.New32a()
	h.Write([]byte(s))
	palette := []string{"#e17076", "#7bc862", "#e5ca77", "#65aadd", "#a695e7", "#ee7aae", "#6ec9cb", "#faa774"}
	return palette[h.Sum32()%uint32(len(palette))]
}

func initials(name string) string {
	var out []rune
	for _, w := range strings.Fields(name) {
		for _, r := range w {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				out = append(out, unicode.ToUpper(r))
				break
			}
		}
		if len(out) == 2 {
			break
		}
	}
	if len(out) == 0 {
		return "#"
	}
	return string(out)
}

func shortTime(ts int64) string {
	if ts == 0 {
		return ""
	}
	t := time.Unix(ts, 0)
	now := time.Now()
	switch {
	case sameDay(t, now):
		return t.Format("15:04")
	case sameDay(t, now.AddDate(0, 0, -1)):
		return "Yesterday"
	case now.Sub(t) < 6*24*time.Hour:
		return t.Format("Monday")
	default:
		return t.Format("02.01.06")
	}
}

func dayLabel(t time.Time) string {
	now := time.Now()
	switch {
	case sameDay(t, now):
		return "Today"
	case sameDay(t, now.AddDate(0, 0, -1)):
		return "Yesterday"
	case t.Year() == now.Year():
		return t.Format("Monday, 2 January")
	default:
		return t.Format("2 January 2006")
	}
}

func sameDay(a, b time.Time) bool {
	y1, m1, d1 := a.Date()
	y2, m2, d2 := b.Date()
	return y1 == y2 && m1 == m2 && d1 == d2
}
