package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestImageAPISettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("CHORUS_SKILLS_DIR", filepath.Join(dir, "skills"))
	t.Setenv("CHORUS_PLUGINS_DIR", filepath.Join(dir, "plugins"))
	for _, e := range []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "CHORUS_OPENAI_IMAGE_MODEL", "CHORUS_GOOGLE_IMAGE_MODEL"} {
		t.Setenv(e, "")
	}
	store, err := OpenMsgStore(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pm := NewPluginManager(store, dir, filepath.Join(dir, "cache"))

	offered := func(id string) bool {
		for _, p := range imageProviders() {
			if p.ID == id {
				return true
			}
		}
		return false
	}
	if offered("openai") || offered("google") {
		t.Fatal("API providers offered without a key")
	}

	// a key file left behind with a loose mode must be tightened
	keyPath := filepath.Join(dir, "config", "chorus", "openai.key")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"openai_key": " sk-test ", "gemini_key": "g-test", "openai_model": "my-openai", "gemini_model": "my-gemini"} {
		if err := pm.SetSetting("imagegen", k, v); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := os.Stat(keyPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", st, err)
	}
	if v := store.Setting("plugin.imagegen.setting.openai_key"); v != "" {
		t.Fatal("API key ended up in the message database")
	}
	if !offered("openai") || !offered("google") {
		t.Fatal("API providers not offered with keys set")
	}

	skill := filepath.Join(dir, "skills", "toon")
	if err := os.MkdirAll(skill, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("Draw a toon."), 0o644)
	os.WriteFile(filepath.Join(skill, "ref.png"), []byte("reference"), 0o644)

	old := imageClient
	defer func() { imageClient = old }()
	var got *http.Request
	var body string
	reply := ""
	imageClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		got, body = r, string(b)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
	var settings map[string]string
	for _, p := range pm.plugins {
		if p.ID == "imagegen" {
			settings = pm.SettingsMap(p)
		}
	}
	generate := func(provider string) {
		t.Helper()
		p, err := generateImage(context.Background(), settings, "toon", provider, "a cat", filepath.Join(dir, "out"), func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); string(b) != "image" {
			t.Fatalf("%s: saved %q", provider, b)
		}
	}

	reply = `{"data":[{"b64_json":"aW1hZ2U="}]}`
	generate("openai")
	if got.URL.Path != "/v1/images/edits" || got.Header.Get("Authorization") != "Bearer sk-test" ||
		!strings.Contains(body, "my-openai") || !strings.Contains(body, "a cat") || !strings.Contains(body, "reference") {
		t.Fatalf("OpenAI request: %s\n%s", got.URL, body)
	}

	reply = `{"candidates":[{"content":{"parts":[{"inlineData":{"data":"aW1hZ2U="}}]}}]}`
	generate("google")
	if !strings.HasSuffix(got.URL.Path, "/models/my-gemini:generateContent") || got.Header.Get("x-goog-api-key") != "g-test" || !strings.Contains(body, "a cat") {
		t.Fatalf("Gemini request: %s\n%s", got.URL, body)
	}

	// clearing the field removes the key, twice is fine
	for range 2 {
		if err := pm.SetSetting("imagegen", "openai_key", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) || offered("openai") {
		t.Fatalf("key not removed: %v", err)
	}
}
