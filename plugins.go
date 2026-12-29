package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// PluginManifest is the plugin.json schema (schema: 1) for external Chorus
// slash-command plugins stored in ~/.local/share/chorus/plugins/<id>/.
type PluginManifest struct {
	Schema      int                 `json:"schema"`
	Name        string              `json:"name"`
	Version     string              `json:"version,omitempty"`
	Description string              `json:"description"`
	Commands    []PluginCommandSpec `json:"commands"`
	Settings    []PluginSettingSpec `json:"settings,omitempty"`
}

type PluginCommandSpec struct {
	Name        string   `json:"name"`                  // slash command without leading "/"
	Aliases     []string `json:"aliases,omitempty"`     // optional extra trigger names
	Usage       string   `json:"usage,omitempty"`       // e.g. "/weather <city>"
	Description string   `json:"description,omitempty"` // shown in "/" autocomplete & Plugins dialog
	Run         []string `json:"run,omitempty"`         // executable + fixed args (external plugins)
	Timeout     int      `json:"timeout,omitempty"`     // seconds; default 30
	Dialog      string   `json:"dialog,omitempty"`      // built-in native UI dialog key ("image", "music")
}

type PluginSettingSpec struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Type        string `json:"type,omitempty"`
	Default     string `json:"default,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	Help        string `json:"help,omitempty"`
	Secret      bool   `json:"secret,omitempty"`

	keyFile string // built-ins only: kept in this key file instead of the database
}

// PluginRequest is delivered as JSON on stdin to external plugin commands.
type PluginRequest struct {
	Schema    int               `json:"schema"`
	Command   string            `json:"command"`
	Args      string            `json:"args"`
	Chat      string            `json:"chat"`
	Protocol  string            `json:"protocol"`
	ChatName  string            `json:"chat_name"`
	ReplyTo   string            `json:"reply_to"`
	Settings  map[string]string `json:"settings"`
	CacheDir  string            `json:"cache_dir"`
	PluginDir string            `json:"plugin_dir"`
}

// PluginResult is parsed from external plugin stdout (JSON object) or synthesized
// from plain-text stdout.
type PluginResult struct {
	Text    string   `json:"text,omitempty"`
	File    string   `json:"file,omitempty"`
	Files   []string `json:"files,omitempty"`
	Caption string   `json:"caption,omitempty"`
	Attach  bool     `json:"attach,omitempty"` // add files to composer instead of sending immediately
	Status  string   `json:"status,omitempty"` // optional status bar feedback
	Error   string   `json:"error,omitempty"`
}

type Plugin struct {
	ID       string
	Dir      string // empty for built-in plugins
	Builtin  bool
	Manifest PluginManifest
	Enabled  bool
	LoadErr  string
}

type SlashMatch struct {
	Plugin  *Plugin
	Command PluginCommandSpec
	Args    string
}

type SlashCompletion struct {
	Command     string `json:"command"`     // e.g. "/np"
	Usage       string `json:"usage"`       // e.g. "/np"
	Description string `json:"description"` // e.g. "Share Melody now playing"
	PluginName  string `json:"pluginName"`
	Builtin     bool   `json:"builtin"`
}

type PluginManager struct {
	store      *MsgStore
	pluginsDir string
	cacheDir   string

	mu      sync.RWMutex
	plugins []*Plugin
}

func defaultPluginsDir(dataDir string) string {
	if d := os.Getenv("CHORUS_PLUGINS_DIR"); d != "" {
		return d
	}
	return filepath.Join(dataDir, "plugins")
}

func NewPluginManager(store *MsgStore, dataDir, cacheDir string) *PluginManager {
	dir := defaultPluginsDir(dataDir)
	_ = os.MkdirAll(dir, 0o700)
	pm := &PluginManager{
		store:      store,
		pluginsDir: dir,
		cacheDir:   filepath.Join(cacheDir, "plugins"),
	}
	pm.Reload()
	return pm
}

func (pm *PluginManager) Dir() string { return pm.pluginsDir }

func builtinPlugins() []*Plugin {
	return []*Plugin{
		{
			ID:      "nowplaying",
			Builtin: true,
			Manifest: PluginManifest{
				Schema:      1,
				Name:        "Now Playing",
				Description: "Share the current Melody track as a cover banner or text line",
				Commands: []PluginCommandSpec{
					{Name: "np", Aliases: []string{"nowplaying"}, Usage: "/np", Description: "Send what is currently playing in Melody"},
				},
			},
		},
		{
			ID:      "imagegen",
			Builtin: true,
			Manifest: PluginManifest{
				Schema:      1,
				Name:        "Image Generator",
				Description: "Generate images using your ~/Skills styles with your ChatGPT or Google plan (Codex, Antigravity) or an API key",
				Commands: []PluginCommandSpec{
					{Name: "image", Usage: "/image [prompt]", Description: "Open the image generator dialog", Dialog: "image"},
				},
				Settings: imageSettings(),
			},
		},
		{
			ID:      "musicdiary",
			Builtin: true,
			Manifest: PluginManifest{
				Schema:      1,
				Name:        "MusicDiary",
				Description: "Share listening stats, top albums, and cover collages from MusicDiary",
				Commands: []PluginCommandSpec{
					{Name: "music", Aliases: []string{"musicdiary", "md"}, Usage: "/music [args]", Description: "Open the MusicDiary badge & collage dialog", Dialog: "music"},
				},
			},
		},
	}
}

func (pm *PluginManager) isEnabled(id string) bool {
	if pm.store == nil {
		return true
	}
	v := pm.store.Setting("plugin." + id + ".enabled")
	return v != "0" // enabled by default
}

func (pm *PluginManager) SetEnabled(id string, on bool) {
	v := "0"
	if on {
		v = "1"
	}
	if pm.store != nil {
		pm.store.SetSetting("plugin."+id+".enabled", v)
	}
	pm.mu.Lock()
	for _, p := range pm.plugins {
		if p.ID == id {
			p.Enabled = on
			break
		}
	}
	pm.mu.Unlock()
}

func (pm *PluginManager) SettingValue(pluginID, key, def string) string {
	if pm.store != nil {
		if v := pm.store.Setting("plugin." + pluginID + ".setting." + key); v != "" {
			return v
		}
	}
	return def
}

func (pm *PluginManager) SetSetting(pluginID, key, value string) error {
	if f := pm.keyFile(pluginID, key); f != "" {
		return writeImageKey(f, value)
	}
	if pm.store != nil {
		pm.store.SetSetting("plugin."+pluginID+".setting."+key, value)
	}
	return nil
}

func (pm *PluginManager) keyFile(pluginID, key string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, p := range pm.plugins {
		if p.ID != pluginID || !p.Builtin {
			continue
		}
		for _, s := range p.Manifest.Settings {
			if s.Key == key {
				return s.keyFile
			}
		}
	}
	return ""
}

func (pm *PluginManager) specValue(pluginID string, s PluginSettingSpec) string {
	if s.keyFile != "" {
		return readImageKey(s.keyFile)
	}
	return pm.SettingValue(pluginID, s.Key, s.Default)
}

func (pm *PluginManager) SettingsMap(p *Plugin) map[string]string {
	out := make(map[string]string, len(p.Manifest.Settings))
	for _, s := range p.Manifest.Settings {
		out[s.Key] = pm.specValue(p.ID, s)
	}
	return out
}

func (pm *PluginManager) Reload() {
	var list []*Plugin
	for _, p := range builtinPlugins() {
		p.Enabled = pm.isEnabled(p.ID)
		list = append(list, p)
	}

	entries, err := os.ReadDir(pm.pluginsDir)
	if err == nil {
		var ext []*Plugin
		for _, e := range entries {
			full := filepath.Join(pm.pluginsDir, e.Name())
			st, serr := os.Stat(full) // follows symlinks like melody-plugins
			if serr != nil || !st.IsDir() {
				continue
			}
			mpath := filepath.Join(full, "plugin.json")
			raw, rerr := os.ReadFile(mpath)
			if rerr != nil {
				continue
			}
			p := &Plugin{
				ID:      e.Name(),
				Dir:     full,
				Enabled: pm.isEnabled(e.Name()),
			}
			if uerr := json.Unmarshal(raw, &p.Manifest); uerr != nil {
				p.Manifest.Name = e.Name()
				p.LoadErr = "invalid plugin.json: " + uerr.Error()
			} else {
				if p.Manifest.Name == "" {
					p.Manifest.Name = e.Name()
				}
				if p.Manifest.Schema != 0 && p.Manifest.Schema != 1 {
					p.LoadErr = fmt.Sprintf("unsupported plugin schema %d", p.Manifest.Schema)
				}
			}
			ext = append(ext, p)
		}
		sort.Slice(ext, func(i, j int) bool {
			return strings.ToLower(ext[i].Manifest.Name) < strings.ToLower(ext[j].Manifest.Name)
		})
		list = append(list, ext...)
	}

	pm.mu.Lock()
	pm.plugins = list
	pm.mu.Unlock()
}

// Match parses a composer string like "/roll 2d20" and returns the matching
// enabled plugin command, or nil if it does not match any enabled command.
func (pm *PluginManager) Match(input string) *SlashMatch {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") || len(trimmed) < 2 {
		return nil
	}
	rest := trimmed[1:]
	cmdName := rest
	args := ""
	if i := strings.IndexAny(rest, " \t\n"); i >= 0 {
		cmdName = rest[:i]
		args = strings.TrimSpace(rest[i+1:])
	}
	cmdName = strings.ToLower(cmdName)

	pm.mu.RLock()
	defer pm.mu.RUnlock()
	// Check external plugins after built-ins, or let external override if same name.
	var matched *SlashMatch
	for _, p := range pm.plugins {
		if !p.Enabled || p.LoadErr != "" {
			continue
		}
		for _, c := range p.Manifest.Commands {
			if strings.EqualFold(c.Name, cmdName) {
				matched = &SlashMatch{Plugin: p, Command: c, Args: args}
			}
			for _, a := range c.Aliases {
				if strings.EqualFold(a, cmdName) {
					matched = &SlashMatch{Plugin: p, Command: c, Args: args}
				}
			}
		}
	}
	return matched
}

// Completions returns enabled slash commands matching query (without leading "/").
func (pm *PluginManager) Completions(query string) []SlashCompletion {
	q := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(query, "/")))
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	var out []SlashCompletion
	seen := map[string]bool{}
	for _, p := range pm.plugins {
		if !p.Enabled || p.LoadErr != "" {
			continue
		}
		for _, c := range p.Manifest.Commands {
			name := strings.ToLower(strings.TrimPrefix(c.Name, "/"))
			if name == "" || seen[name] {
				continue
			}
			if q != "" && !strings.HasPrefix(name, q) && !strings.Contains(strings.ToLower(c.Description), q) {
				continue
			}
			seen[name] = true
			usage := c.Usage
			if usage == "" {
				usage = "/" + name
			}
			out = append(out, SlashCompletion{
				Command:     "/" + name,
				Usage:       usage,
				Description: c.Description,
				PluginName:  p.Manifest.Name,
				Builtin:     p.Builtin,
			})
		}
	}
	return out
}

// ListJSON serializes the full plugin registry and settings for the Settings → Plugins view.
func (pm *PluginManager) ListJSON() string {
	type settingView struct {
		Key         string `json:"key"`
		Label       string `json:"label"`
		Placeholder string `json:"placeholder"`
		Help        string `json:"help"`
		Value       string `json:"value"`
		Secret      bool   `json:"secret"`
	}
	type cmdView struct {
		Name        string   `json:"name"`
		Aliases     []string `json:"aliases,omitempty"`
		Usage       string   `json:"usage"`
		Description string   `json:"description"`
	}
	type pluginView struct {
		ID          string        `json:"id"`
		Name        string        `json:"name"`
		Version     string        `json:"version"`
		Description string        `json:"description"`
		Builtin     bool          `json:"builtin"`
		Enabled     bool          `json:"enabled"`
		Dir         string        `json:"dir"`
		Error       string        `json:"error"`
		Commands    []cmdView     `json:"commands"`
		Settings    []settingView `json:"settings"`
	}

	pm.mu.RLock()
	plugins := make([]pluginView, 0, len(pm.plugins))
	for _, p := range pm.plugins {
		pv := pluginView{
			ID:          p.ID,
			Name:        p.Manifest.Name,
			Version:     p.Manifest.Version,
			Description: p.Manifest.Description,
			Builtin:     p.Builtin,
			Enabled:     p.Enabled,
			Dir:         p.Dir,
			Error:       p.LoadErr,
		}
		for _, c := range p.Manifest.Commands {
			u := c.Usage
			if u == "" {
				u = "/" + c.Name
			}
			pv.Commands = append(pv.Commands, cmdView{Name: "/" + c.Name, Aliases: c.Aliases, Usage: u, Description: c.Description})
		}
		for _, s := range p.Manifest.Settings {
			pv.Settings = append(pv.Settings, settingView{
				Key:         s.Key,
				Label:       firstNonEmpty(s.Label, s.Key),
				Placeholder: firstNonEmpty(s.Placeholder, s.Default),
				Help:        s.Help,
				Value:       pm.specValue(p.ID, s),
				Secret:      s.Secret || s.Type == "secret",
			})
		}
		plugins = append(plugins, pv)
	}
	pm.mu.RUnlock()

	b, _ := json.Marshal(map[string]any{
		"dir":     pm.pluginsDir,
		"plugins": plugins,
	})
	return string(b)
}

// RunExternal executes an external plugin command with JSON stdin and parses JSON or text stdout.
func (pm *PluginManager) RunExternal(ctx context.Context, m *SlashMatch, chat, chatName, replyTo string) (PluginResult, error) {
	if m == nil || m.Plugin == nil || len(m.Command.Run) == 0 {
		return PluginResult{}, errors.New("plugin command has no executable")
	}
	timeout := time.Duration(m.Command.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pCache := filepath.Join(pm.cacheDir, safeName(m.Plugin.ID))
	_ = os.MkdirAll(pCache, 0o700)

	proto, _ := splitChatID(chat)
	settings := pm.SettingsMap(m.Plugin)
	req := PluginRequest{
		Schema:    1,
		Command:   m.Command.Name,
		Args:      m.Args,
		Chat:      chat,
		Protocol:  proto,
		ChatName:  chatName,
		ReplyTo:   replyTo,
		Settings:  settings,
		CacheDir:  pCache,
		PluginDir: m.Plugin.Dir,
	}
	inBytes, _ := json.Marshal(req)

	exe := m.Command.Run[0]
	if strings.HasPrefix(exe, "./") || strings.HasPrefix(exe, "../") {
		exe = filepath.Join(m.Plugin.Dir, exe)
	}
	cmd := exec.CommandContext(rctx, exe, m.Command.Run[1:]...)
	cmd.Dir = m.Plugin.Dir
	cmd.Stdin = bytes.NewReader(inBytes)

	env := append(os.Environ(),
		"CHORUS_PLUGIN_DIR="+m.Plugin.Dir,
		"CHORUS_CACHE_DIR="+pCache,
		"CHORUS_CHAT="+chat,
		"CHORUS_PROTOCOL="+proto,
		"CHORUS_CHAT_NAME="+chatName,
		"CHORUS_COMMAND="+m.Command.Name,
		"CHORUS_ARGS="+m.Args,
	)
	for k, v := range settings {
		env = append(env, "CHORUS_SETTING_"+strings.ToUpper(safeName(k))+"="+v)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return PluginResult{}, fmt.Errorf("%s: %s", m.Plugin.Manifest.Name, msg)
	}

	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 {
		return PluginResult{}, nil
	}
	var res PluginResult
	if raw[0] == '{' && json.Unmarshal(raw, &res) == nil {
		if res.Error != "" {
			return PluginResult{}, errors.New(res.Error)
		}
		if res.File != "" && !filepath.IsAbs(res.File) {
			res.File = filepath.Join(m.Plugin.Dir, res.File)
		}
		for i, f := range res.Files {
			if f != "" && !filepath.IsAbs(f) {
				res.Files[i] = filepath.Join(m.Plugin.Dir, f)
			}
		}
		return res, nil
	}
	return PluginResult{Text: string(raw)}, nil
}
