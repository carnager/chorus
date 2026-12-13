// Chorus — a native Qt6 unified WhatsApp, Signal, and XMPP desktop client with slash-command plugins.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	qt "github.com/mappu/miqt/qt6"
	_ "github.com/mattn/go-sqlite3"
)

func xdgDir(env, fallback string) string {
	if d := os.Getenv(env); d != "" {
		return filepath.Join(d, "chorus")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, fallback, "chorus")
}

func defaultGajimDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "gajim")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/share/gajim")
}

func main() {
	migrateFlag := flag.Bool("migrate-existing", false, "import existing chats, media, and sessions from WhatsUp, Signum, and Stanza")
	importGajim := flag.Bool("import-gajim", false, "import decrypted XMPP history and downloads from Gajim (read-only)")
	importOMEMO := flag.Bool("import-gajim-omemo", false, "migrate Gajim OMEMO identity, trust, prekeys, and sessions (stop Gajim permanently first!)")
	gajimDir := flag.String("gajim-dir", defaultGajimDir(), "path to Gajim data directory")
	flag.Parse()

	dataDir := xdgDir("XDG_DATA_HOME", ".local/share")
	cacheDir := xdgDir("XDG_CACHE_HOME", ".cache")
	for _, d := range []string{dataDir, cacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			fatal(err)
		}
	}

	ms, err := OpenMsgStore(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		fatal(err)
	}

	if *migrateFlag || *importGajim || *importOMEMO {
		if *migrateFlag {
			res, err := MigrateExistingClients(ms, dataDir, cacheDir)
			if err != nil {
				fatal(err)
			}
			fmt.Printf("Migrated into Chorus: WhatsApp (%d chats, %d msgs), Signal (%d chats, %d msgs), XMPP (%d chats, %d msgs); sessions: %v\n",
				res.WhatsAppChats, res.WhatsAppMessages, res.SignalChats, res.SignalMessages, res.XMPPChats, res.XMPPMessages, res.SessionsCopied)
		}
		if *importGajim {
			res, err := ImportGajimHistory(*gajimDir, ms, cacheDir)
			if err != nil {
				fatal(err)
			}
			fmt.Printf("Imported Gajim history for %s: %d chats, %d messages (%d new), %d edits, %d reactions, %d media files\n",
				res.AccountJID, res.Chats, res.MessagesTotal, res.MessagesAdded, res.Edits, res.Reactions, res.MediaCopied)
		}
		if *importOMEMO {
			res, err := ImportGajimOMEMO(*gajimDir, dataDir)
			if err != nil {
				fatal(err)
			}
			fmt.Printf("Migrated Gajim OMEMO for %s (device %d): %d identities, %d prekeys, %d signed prekeys, %d sessions\n",
				res.AccountJID, res.DeviceID, res.Identities, res.PreKeys, res.SignedPreKeys, res.Sessions)
		}
		ms.Close()
		return
	}

	if os.Getenv("QT_QUICK_CONTROLS_STYLE") == "" {
		os.Setenv("QT_QUICK_CONTROLS_STYLE", "Basic")
	}
	qapp := qt.NewQApplication(os.Args)
	qt.QCoreApplication_SetApplicationName("Chorus")
	qt.QGuiApplication_SetDesktopFileName("chorus")
	iconPath := installIcon(cacheDir)
	qt.QGuiApplication_SetWindowIcon(qt.NewQIcon4(iconPath))

	av := NewAvatars(cacheDir)
	links := NewLinks(ms, cacheDir)
	plugins := NewPluginManager(ms, dataDir, cacheDir)
	app := NewApp(qapp, ms, av, NewEmojiDB(dataDir), plugins, dataDir, cacheDir, *gajimDir)
	app.links = links
	app.iconPath = iconPath
	app.set("messageSound", qt.QUrl_FromLocalFile(messageSoundPath(dataDir, cacheDir)).ToString())

	wa, err := NewWABackend(dataDir, cacheDir, ms, app, av, links)
	if err != nil {
		fmt.Fprintln(os.Stderr, "chorus: WhatsApp init warning:", err)
	} else {
		app.RegisterBackend(wa)
	}
	sig, err := NewSignalBackend(dataDir, cacheDir, ms, app, av, links)
	if err != nil {
		fmt.Fprintln(os.Stderr, "chorus: Signal init warning:", err)
	} else {
		app.RegisterBackend(sig)
	}
	xc, err := NewXMPPBackend(dataDir, cacheDir, ms, app, av, links)
	if err != nil {
		fmt.Fprintln(os.Stderr, "chorus: XMPP init warning:", err)
	} else {
		app.RegisterBackend(xc)
	}

	av.fetchFn = func(ctx context.Context, chatID string) ([]byte, bool, error) {
		b := app.backendFor(chatID)
		if b == nil || !b.IsConnected() {
			return nil, false, fmt.Errorf("not connected")
		}
		return b.FetchAvatarBytes(ctx, chatID)
	}

	app.EnableTray()
	app.portal = NewPortal()
	app.set("portalOK", app.portal != nil)
	go av.Run()
	app.Start()
	if j := os.Getenv("CHORUS_OPEN"); j != "" {
		app.openChat(j)
	}
	if os.Getenv("CHORUS_OFFLINE") == "" {
		app.StartBackends()
	}

	code := qt.QApplication_Exec()
	app.StopBackends()
	ms.Close()
	os.Exit(code)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "chorus:", err)
	os.Exit(1)
}
