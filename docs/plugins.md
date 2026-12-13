# Chorus Slash-Command Plugins

Chorus turns `/` commands into an extensible plugin system inspired by `melody-plugins`.

Built-in features (`/np`, `/image`, `/music`) and user-installed plugins share the same registry, `/` autocomplete popup, enable/disable toggles, and settings UI (**Menu → Plugins…**).

## Plugin directory

Chorus scans every subdirectory (including symlinks) under:

```
~/.local/share/chorus/plugins/<plugin-id>/
```

You can override the directory with `CHORUS_PLUGINS_DIR`.

## `plugin.json` manifest

Every plugin folder must contain a `plugin.json` file with `"schema": 1`:

```json
{
  "schema": 1,
  "name": "Dice Roller",
  "version": "1.0.0",
  "description": "Roll RPG dice like /roll 2d20+5 or /roll d100",
  "commands": [
    {
      "name": "roll",
      "aliases": ["dice", "r"],
      "usage": "/roll [NdM+K]",
      "description": "Roll dice and post the result",
      "run": ["./roll"]
    }
  ],
  "settings": [
    {
      "key": "default_expr",
      "label": "Default roll",
      "type": "string",
      "default": "1d20",
      "placeholder": "1d20"
    }
  ]
}
```

### Fields

- **`schema`** *(required)*: must be `1`.
- **`name`** *(optional)*: display name in the Plugins UI (defaults to folder name).
- **`version`** *(optional)*: displayed as a badge.
- **`description`** *(optional)*: shown in the Plugins UI.
- **`commands`** *(required)*: list of slash commands exposed by the plugin:
  - `name`: command without leading `/` (case-insensitive).
  - `aliases`: optional list of alternative names without `/`.
  - `usage`: shown in the `/` completion popup and Plugins UI (e.g. `"/roll [NdM+K]"`).
  - `description`: short one-line summary.
  - `run`: argv array to execute (relative paths like `"./roll"` resolve inside the plugin directory).
- **`settings`** *(optional)*: user-editable settings persisted in Chorus's SQLite database:
  - `key`, `label`, `type` (`"string"` or `"secret"`), `default`, `placeholder`.

## Execution contract

When a user sends `/roll 2d20+5`, Chorus executes `command.run` with:

- **Working directory**: the plugin's folder
- **Timeout**: 60 seconds
- **stdin**: a JSON object:

```json
{
  "command": "roll",
  "args": "2d20+5",
  "chat": "sig:...",
  "proto": "sig",
  "chat_name": "Alice",
  "reply_to": "",
  "cache_dir": "/home/user/.cache/chorus/plugins/dice",
  "plugin_dir": "/home/user/.local/share/chorus/plugins/dice",
  "settings": {
    "default_expr": "1d20"
  }
}
```

- **Environment variables**:
  - `CHORUS_COMMAND`, `CHORUS_ARGS`, `CHORUS_CHAT`, `CHORUS_PROTO`, `CHORUS_CHAT_NAME`, `CHORUS_REPLY_TO`
  - `CHORUS_CACHE_DIR`, `CHORUS_PLUGIN_DIR`
  - `CHORUS_SETTING_<UPPER_KEY>` for every declared setting

### Output (stdout)

A plugin can print **either**:

1. **Plain text** — sent directly as a message in the active chat.
2. **A JSON object** (when output starts with `{`):

```json
{
  "text": "🎲 Rolled 2d20+5 → [14, 7] + 5 = 26",
  "file": "/path/to/generated.png",
  "files": ["/path/to/a.png", "/path/to/b.png"],
  "caption": "Optional caption for the first file",
  "attach": false,
  "status": "Optional status bar message",
  "error": "If non-empty, shown as an error without sending"
}
```

- Set `"attach": true` with `"file"` / `"files"` to open the generated file(s) in Chorus's attachment composer / image editor instead of sending immediately!
- Non-zero exit code surfaces stderr (or stdout) in Chorus's status bar.

## Example

See [examples/plugins/dice](../examples/plugins/dice) for a complete, working Python plugin.
