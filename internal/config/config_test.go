package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeConfig writes a config file with the given contents and returns its path.
func writeConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func load(t *testing.T, contents string) Config {
	t.Helper()
	cfg, found, err := Load(writeConfig(t, contents), true)
	if err != nil || !found {
		t.Fatalf("Load: found=%v err=%v", found, err)
	}
	return cfg
}

func loadErr(t *testing.T, contents string) string {
	t.Helper()
	_, _, err := Load(writeConfig(t, contents), true)
	if err == nil {
		t.Fatalf("Load accepted:\n%s", contents)
	}
	return err.Error()
}

func TestDefaultsAreValid(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), FileName)
	cfg, found, err := Load(missing, false)
	if err != nil || found || !reflect.DeepEqual(cfg, Default()) {
		t.Errorf("optional missing file: cfg=%+v found=%v err=%v; want the defaults", cfg, found, err)
	}
	if _, _, err := Load(missing, true); err == nil {
		t.Error("a missing file that was asked for should be an error")
	}
}

func TestFileOverridesOnlyWhatItSets(t *testing.T) {
	cfg := load(t, `
provider = "anthropic"

[anthropic]
effort = "medium"

[bash]
network = true
`)
	want := Default()
	want.Provider = "anthropic"
	want.Anthropic.Effort = "medium"
	want.Bash.Network = true
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got  %+v\nwant %+v", cfg, want)
	}
	if err := cfg.Validate(); err != nil {
		t.Error(err)
	}
}

// A misspelt setting would otherwise be ignored without a word.
func TestUnknownSettingIsAnError(t *testing.T) {
	msg := loadErr(t, "provider = \"ollama\"\n\n[ollama]\nhots = \"http://x:1\"\n")
	if !strings.Contains(msg, `unknown setting "ollama.hots"`) || !strings.Contains(msg, "line 4") {
		t.Errorf("error = %q", msg)
	}
}

func TestWrongTypeIsAnError(t *testing.T) {
	msg := loadErr(t, "[ollama]\nnum_ctx = \"big\"\n")
	if !strings.HasSuffix(msg, "line 2: this setting needs a whole number, but the value is a TOML string") {
		t.Errorf("error = %q", msg)
	}
}

func TestFileWritableByOthersIsRefused(t *testing.T) {
	path := writeConfig(t, "provider = \"ollama\"\n")
	if err := os.Chmod(path, 0o620); err != nil {
		t.Fatal(err)
	}
	_, _, err := Load(path, true)
	if err == nil || !strings.Contains(err.Error(), "chmod go-w") {
		t.Errorf("err = %v, want a refusal naming the fix", err)
	}
}

func TestDirectoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := Load(dir, false); err == nil {
		t.Error("a directory was accepted as the config file")
	}
}

func TestValidate(t *testing.T) {
	cases := map[string]func(*Config){
		"provider":           func(c *Config) { c.Provider = "bogus" },
		"openai.host":        func(c *Config) { c.OpenAI.Host = "box:8080" },
		"openai.model":       func(c *Config) { c.Provider = "openai" },
		"openai.max_tokens":  func(c *Config) { c.OpenAI.MaxTokens = 0 },
		"context_window":     func(c *Config) { c.OpenAI.ContextWindow = -1 },
		"api_key_env":        func(c *Config) { c.OpenAI.APIKeyEnv = "sk-secret" },
		"ollama.host":        func(c *Config) { c.Ollama.Host = "localhost:11434" },
		"ollama.num_predict": func(c *Config) { c.Ollama.NumPredict = c.Ollama.NumCtx },
		"can't be negative":  func(c *Config) { c.Ollama.NumCtx = -1 },
		"anthropic.effort":   func(c *Config) { c.Anthropic.Effort = "huge" },
		"sessions.db":        func(c *Config) { c.Sessions.DB = "relative/sessions.db" },
		"max_turns (0)":      func(c *Config) { c.Subagents.MaxTurns = 0 },
		"max_turns (201)":    func(c *Config) { c.Subagents.MaxTurns = MaxSubagentTurns + 1 },
	}
	for want, change := range cases {
		cfg := Default()
		change(&cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "sk-secret") {
			t.Errorf("%s: err = %v", want, err)
		}
	}
	ok := Default()
	ok.Ollama.NumCtx, ok.Ollama.NumPredict = 0, 100_000 // no window: no limit to check against
	ok.Anthropic.Effort = ""
	ok.Sessions.DB = "~/sessions.db"
	if err := ok.Validate(); err != nil {
		t.Errorf("valid settings rejected: %v", err)
	}
}

func TestModelFollowsProvider(t *testing.T) {
	cfg := Default()
	cfg.SetModel("small")
	if cfg.Ollama.Model != "small" || cfg.Model() != "small" {
		t.Errorf("ollama: %+v", cfg)
	}
	cfg.Provider = "anthropic"
	cfg.SetModel("claude-sonnet-5-5")
	if cfg.Anthropic.Model != "claude-sonnet-5-5" || cfg.Ollama.Model != "small" {
		t.Errorf("anthropic: %+v", cfg)
	}
	cfg.Provider = "openai"
	cfg.SetModel("local")
	cfg.SetHost("http://box:1")
	if cfg.Model() != "local" || cfg.OpenAI.Host != "http://box:1" || cfg.Ollama != (Ollama{
		Host: Default().Ollama.Host, Model: "small", NumCtx: Default().Ollama.NumCtx, NumPredict: Default().Ollama.NumPredict,
	}) {
		t.Errorf("openai: %+v", cfg)
	}
}

func TestDBPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	for db, want := range map[string]string{
		"":            "",
		"off":         "off",
		"/var/s.db":   "/var/s.db",
		"~/data/s.db": filepath.Join(home, "data", "s.db"),
	} {
		cfg := Config{Sessions: Sessions{DB: db}}
		if got, err := cfg.DBPath(); err != nil || got != want {
			t.Errorf("DBPath(%q) = %q, %v; want %q", db, got, err, want)
		}
	}
}

// What -show-config prints must load back to the same settings, so it can start a config file.
func TestTOMLRoundTrips(t *testing.T) {
	cfg := Default()
	cfg.Provider = "anthropic"
	cfg.Bash.Network = true
	cfg.Sessions.DB = "~/s.db"
	text, err := cfg.TOML()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "# Give sandboxed commands network access.") {
		t.Errorf("the settings aren't explained:\n%s", text)
	}
	if got := load(t, text); !reflect.DeepEqual(got, cfg) {
		t.Errorf("round trip:\ngot  %+v\nwant %+v", got, cfg)
	}
}
