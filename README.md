# Chorus

A unified native Linux desktop messenger combining **WhatsApp**, **Signal**, and **XMPP (with OMEMO)** in a single Go + Qt 6 / QtQuick app — no Electron, one inbox, and an extensible slash-command plugin system.

## Features

- **Unified inbox**: WhatsApp (`whatsmeow`), Signal (`mautrix-signal` / `libsignal`), and XMPP (`mellium.im/xmpp` + OMEMO 0.3) side-by-side with protocol badges, filter chips (`All`, `Unread`, `WA`, `Signal`, `XMPP`, `Groups`), and `Ctrl+K` quick switcher.
- **Cross-protocol forwarding**: Forward messages and media seamlessly across WhatsApp, Signal, and XMPP chats.
- **Protocol-aware controls**:
  - Signal disappearing message timers
  - XMPP per-chat OMEMO encryption toggle + Gajim history/OMEMO import
  - Independent account pairing & sign-out in **Menu → Accounts…**
- **Extensible `/` slash-command plugins**:
  - Built-in plugins: `/np` (Melody now playing), `/image` (AI image generator), `/music` (MusicDiary badges) — each toggleable in **Menu → Plugins…**
  - `/image` works with your ChatGPT or Google plan (Codex / Antigravity CLI) or directly with the OpenAI and Gemini APIs; add API keys and pick models under **Menu → Plugins… → Image Generator**
  - Drop custom plugins (scripts or binaries in any language) into `~/.local/share/chorus/plugins/<id>/` with a `plugin.json` manifest (modeled after `melody-plugins`). See [docs/plugins.md](docs/plugins.md).
- **Rich messaging UI**: Page & bubble layouts, inline media viewer & image editor (crop, draw, arrow, text, blur), emoji picker & `:shortcode:` completion, link previews, desktop notifications with inline reply, system tray, and XDG portal file dialogs.

## Building

Requires Go, Qt 6 (`qt6-base`, `qt6-declarative`, `qt6-multimedia`), SQLite, and `libsignal_ffi.a` (`v0.106.1`).

If you already built `Signum` in `../Signum`, the `Makefile` automatically reuses `../Signum/.build/lib/libsignal_ffi.a`:

```sh
make
make test
```

Otherwise, `make libsignal` clones and compiles `libsignal-ffi` once into `.build/lib/`.

## Migrating existing WhatsUp / Signum / Stanza data

You can import existing chats, messages, avatars, media, and sessions from WhatsUp, Signum, and Stanza into Chorus:

```sh
./chorus --migrate-existing
```

Or click **Import WhatsUp / Signum / Stanza** in **Menu → Accounts…** (restart Chorus afterwards to activate copied session databases).

To import XMPP history (and optionally OMEMO keys/sessions) from Gajim:

```sh
./chorus --import-gajim
# Close Gajim first before importing its OMEMO device identity:
./chorus --import-gajim-omemo
```

## Trying the example plugin

```sh
mkdir -p ~/.local/share/chorus/plugins
ln -s "$PWD/examples/plugins/dice" ~/.local/share/chorus/plugins/dice
```

Then click **Reload** in **Menu → Plugins…** and type `/roll 2d20+5` in any chat.

## License

AGPL-3.0-or-later. See [LICENSE](LICENSE).
