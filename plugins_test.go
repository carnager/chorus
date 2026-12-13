package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPluginManagerBuiltinsAndExternal(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenMsgStore(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Create an external JSON plugin + a plain-text plugin.
	plugDir := filepath.Join(dir, "plugins", "echo")
	if err := os.MkdirAll(plugDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "schema": 1,
  "name": "Echo Tool",
  "description": "Echoes input back",
  "commands": [
    {"name": "echo", "aliases": ["say"], "usage": "/echo <text>", "description": "Echo text", "run": ["./run.sh"]},
    {"name": "jres", "usage": "/jres <text>", "description": "Return JSON result", "run": ["./jres.sh"]}
  ],
  "settings": [
    {"key": "prefix", "label": "Prefix", "default": ">> "}
  ]
}`
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	script1 := "#!/bin/sh\nprintf '%s%s' \"$CHORUS_SETTING_PREFIX\" \"$CHORUS_ARGS\"\n"
	if err := os.WriteFile(filepath.Join(plugDir, "run.sh"), []byte(script1), 0o700); err != nil {
		t.Fatal(err)
	}
	script2 := "#!/bin/sh\nprintf '{\"text\":\"hello json\",\"status\":\"ok\"}'\n"
	if err := os.WriteFile(filepath.Join(plugDir, "jres.sh"), []byte(script2), 0o700); err != nil {
		t.Fatal(err)
	}

	pm := NewPluginManager(store, dir, filepath.Join(dir, "cache"))

	// Built-in /np matches and can be disabled.
	if m := pm.Match("/np"); m == nil || m.Plugin.ID != "nowplaying" {
		t.Fatalf("expected /np match, got %+v", m)
	}
	pm.SetEnabled("nowplaying", false)
	if m := pm.Match("/np"); m != nil {
		t.Fatalf("expected disabled /np not to match")
	}

	// Alias /say matches external plugin.
	m := pm.Match("/say world")
	if m == nil || m.Command.Name != "echo" || m.Args != "world" {
		t.Fatalf("unexpected alias match: %+v", m)
	}
	res, err := pm.RunExternal(context.Background(), m, "xmpp:alice@example.org", "Alice", "")
	if err != nil {
		t.Fatalf("RunExternal plain: %v", err)
	}
	if res.Text != ">> world" {
		t.Fatalf("got %q, want %q", res.Text, ">> world")
	}

	// Custom setting override persists and reaches plugin.
	pm.SetSetting("echo", "prefix", "!! ")
	res, err = pm.RunExternal(context.Background(), m, "xmpp:alice@example.org", "Alice", "")
	if err != nil || res.Text != "!! world" {
		t.Fatalf("setting override failed: res=%+v err=%v", res, err)
	}

	// JSON stdout result.
	m2 := pm.Match("/jres")
	res2, err := pm.RunExternal(context.Background(), m2, "wa:123@s.whatsapp.net", "Bob", "")
	if err != nil || res2.Text != "hello json" || res2.Status != "ok" {
		t.Fatalf("JSON plugin result mismatch: res=%+v err=%v", res2, err)
	}

	// Completions include enabled commands.
	comps := pm.Completions("ec")
	if len(comps) != 1 || comps[0].Command != "/echo" {
		t.Fatalf("unexpected completions: %+v", comps)
	}
	if !strings.Contains(pm.ListJSON(), "Echo Tool") {
		t.Fatalf("ListJSON missing external plugin")
	}
}

func TestExampleDicePluginSymlink(t *testing.T) {
	src, err := filepath.Abs("examples/plugins/dice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(src, "plugin.json")); err != nil {
		t.Skip("examples/plugins/dice not present")
	}
	dir := t.TempDir()
	store, err := OpenMsgStore(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	pluginsRoot := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(pluginsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, filepath.Join(pluginsRoot, "dice")); err != nil {
		t.Fatal(err)
	}
	pm := NewPluginManager(store, dir, filepath.Join(dir, "cache"))
	m := pm.Match("/roll 2d6+3")
	if m == nil || m.Plugin.ID != "dice" || m.Args != "2d6+3" {
		t.Fatalf("expected dice match, got %+v", m)
	}
	res, err := pm.RunExternal(context.Background(), m, "sig:alice", "Alice", "")
	if err != nil {
		t.Fatalf("RunExternal dice: %v", err)
	}
	if !strings.Contains(res.Text, "2d6+3") || !strings.Contains(res.Text, "🎲") {
		t.Fatalf("unexpected dice output: %+v", res)
	}
}
