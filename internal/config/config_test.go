package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, mode string, opts InitOptions) string {
	t.Helper()
	opts.Mode = mode
	if mode == ModeFollower {
		opts.MasterURL, opts.SyncSecret = "http://master.example:8320", strings.Repeat("s", 32)
	}
	text, _ := Render(opts)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadsWithoutManagementKey(t *testing.T) {
	for _, mode := range []string{ModeMaster, ModeFollower} {
		cfg, err := Load(writeConfig(t, mode, InitOptions{}))
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if url, key := cfg.CPAEndpoint(); url != "http://127.0.0.1:8317" || key != "" {
			t.Fatalf("%s endpoint = %q %q", mode, url, key)
		}
		if cfg.Listen != ":8320" {
			t.Fatalf("%s listen = %q", mode, cfg.Listen)
		}
	}
}

func TestApplyWritesSettingsAndKeepsComments(t *testing.T) {
	path := writeConfig(t, ModeMaster, InitOptions{AdminPassword: "first-password"})
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	url, key, password := "http://10.0.0.5:8317/", "secret: with # and \"quotes\"", "second-password"
	share := Share{SiteURL: "https://ai.example.com/", StatsURL: "https://tj.example.com/", StatsPassword: "Stats123"}
	if err := cfg.Apply(Changes{CPAURL: &url, CPAKey: &key, AdminPassword: &password, Share: &share}); err != nil {
		t.Fatal(err)
	}
	if got, gotKey := cfg.CPAEndpoint(); got != "http://10.0.0.5:8317" || gotKey != key {
		t.Fatalf("running endpoint = %q %q", got, gotKey)
	}
	if cfg.Password() != password || cfg.ShareSettings().SiteURL != "https://ai.example.com" {
		t.Fatalf("running settings = %q %+v", cfg.Password(), cfg.ShareSettings())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "# cpa-sync settings") || !strings.Contains(string(raw), "# how often the local CPA is read") {
		t.Fatalf("comments lost:\n%s", raw)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v\n%s", err, raw)
	}
	if got, gotKey := reloaded.CPAEndpoint(); got != "http://10.0.0.5:8317" || gotKey != key {
		t.Fatalf("reloaded endpoint = %q %q", got, gotKey)
	}
	if reloaded.Password() != password || reloaded.ShareSettings() != (Share{SiteURL: "https://ai.example.com", StatsURL: "https://tj.example.com/", StatsPassword: "Stats123"}) {
		t.Fatalf("reloaded = %q %+v", reloaded.Password(), reloaded.ShareSettings())
	}
}

func TestApplyRejectsBadValuesWithoutWriting(t *testing.T) {
	path := writeConfig(t, ModeMaster, InitOptions{})
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	short, badURL := "short", "ftp://x"
	if err := cfg.Apply(Changes{AdminPassword: &short}); err == nil {
		t.Fatal("short password accepted")
	}
	if err := cfg.Apply(Changes{CPAURL: &badURL}); err == nil {
		t.Fatal("bad URL accepted")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("file changed after a rejected edit")
	}
}

func TestApplyAddsShareToOldConfig(t *testing.T) {
	// Configs written by v0.1.0 have no share section.
	old := "mode: master\nadmin_password: \"old-password\"\nsync_secret: \"" + strings.Repeat("x", 32) + "\"\ncpa:\n  base_url: \"http://127.0.0.1:8317\"\n  management_key: \"k\"\n"
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Apply(Changes{Share: &Share{StatsURL: "https://tj.example.com/"}}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ShareSettings().StatsURL != "https://tj.example.com/" {
		t.Fatalf("share = %+v", reloaded.ShareSettings())
	}
}

func TestSpendInterval(t *testing.T) {
	// A generated file names the default for both modes.
	for _, mode := range []string{ModeMaster, ModeFollower} {
		path := writeConfig(t, mode, InitOptions{})
		raw, _ := os.ReadFile(path)
		if !strings.Contains(string(raw), "spend_interval: 10s") {
			t.Fatalf("%s template has no spend_interval:\n%s", mode, raw)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SpendEvery() != 10*time.Second {
			t.Fatalf("%s spend interval = %s", mode, cfg.SpendEvery())
		}
	}

	base := "mode: master\nadmin_password: \"old-password\"\nsync_secret: \"" + strings.Repeat("x", 32) + "\"\n"
	load := func(extra string) (*Config, error) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(base+extra), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	for extra, want := range map[string]time.Duration{
		"":                      DefaultSpendInterval, // configs from before spend sharing
		"spend_interval: 30s\n": 30 * time.Second,
		"spend_interval: 0\n":   0,
		"spend_interval: 0s\n":  0,
		"spend_interval: 1m\n":  time.Minute,
	} {
		cfg, err := load(extra)
		if err != nil {
			t.Fatalf("%q: %v", extra, err)
		}
		if cfg.SpendEvery() != want {
			t.Fatalf("%q: spend interval = %s, want %s", extra, cfg.SpendEvery(), want)
		}
	}
	for _, extra := range []string{"spend_interval: -5s\n", "spend_interval: soon\n"} {
		if _, err := load(extra); err == nil {
			t.Fatalf("%q accepted", extra)
		}
	}
}
