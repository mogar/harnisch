package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/config"
)

// settingsFor loads the settings for a command line, with the given config file contents ("" for no
// file).
func settingsFor(t *testing.T, file string, args ...string) (config.Config, error) {
	t.Helper()
	path := "off"
	if file != "" {
		path = filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := defineSettingFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := loadSettings(path, fs, f)
	return cfg, err
}

func TestNoFileNoFlagsGivesDefaults(t *testing.T) {
	cfg, err := settingsFor(t, "")
	if err != nil || !reflect.DeepEqual(cfg, config.Default()) {
		t.Errorf("cfg = %+v, err = %v", cfg, err)
	}
}

// Flag defaults must not override the file: only flags actually given do.
func TestFileHoldsWithoutFlags(t *testing.T) {
	cfg, err := settingsFor(t, "[bash]\nnetwork = true\nenabled = false\n[ollama]\nnum_ctx = 65536\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Bash.Network || cfg.Bash.Enabled || cfg.Ollama.NumCtx != 65536 {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestFlagsOverrideFile(t *testing.T) {
	file := "auto_approve = true\n[bash]\nnetwork = true\n[anthropic]\nfallbacks = true\neffort = \"low\"\n"
	cfg, err := settingsFor(t, file, "-sandbox-net=false", "-no-fallbacks", "-effort", "max", "-no-bash", "-auto-approve=false", "-no-agents-md", "-no-mcp", "-db", "off")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bash.Network || cfg.AutoApprove || cfg.Anthropic.Fallbacks || cfg.Anthropic.Effort != "max" ||
		cfg.Bash.Enabled || cfg.MCP.Enabled || cfg.Instructions.AgentsMD || cfg.Sessions.DB != "off" {
		t.Errorf("cfg = %+v", cfg)
	}
}

// -model sets the model of the provider in use, whichever order the flags come in.
func TestModelFlagFollowsProvider(t *testing.T) {
	for _, args := range [][]string{
		{"-model", "claude-sonnet-5-5", "-provider", "anthropic"},
		{"-provider", "anthropic", "-model", "claude-sonnet-5-5"},
	} {
		cfg, err := settingsFor(t, "", args...)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Anthropic.Model != "claude-sonnet-5-5" || cfg.Ollama.Model != config.Default().Ollama.Model {
			t.Errorf("%v: cfg = %+v", args, cfg)
		}
	}
	// The file chooses the provider; the flag still lands on it.
	cfg, err := settingsFor(t, "provider = \"anthropic\"\n", "-model", "claude-haiku-5-5")
	if err != nil || cfg.Anthropic.Model != "claude-haiku-5-5" {
		t.Errorf("cfg = %+v, err = %v", cfg, err)
	}
}

// -host, like -model, goes to the provider in use.
func TestHostFlagFollowsProvider(t *testing.T) {
	d := config.Default()
	cfg, err := settingsFor(t, "", "-host", "http://box:1", "-model", "m", "-provider", "openai")
	if err != nil || cfg.OpenAI.Host != "http://box:1" || cfg.OpenAI.Model != "m" || cfg.Ollama != d.Ollama {
		t.Errorf("cfg = %+v, err = %v", cfg, err)
	}
	cfg, err = settingsFor(t, "", "-host", "http://box:1")
	if err != nil || cfg.Ollama.Host != "http://box:1" || cfg.OpenAI != d.OpenAI {
		t.Errorf("cfg = %+v, err = %v", cfg, err)
	}
}

func TestInvalidSettingsAreReported(t *testing.T) {
	_, err := settingsFor(t, "[ollama]\nnum_ctx = 4096\n", "-num-predict", "8192")
	if err == nil || !strings.Contains(err.Error(), "num_predict") {
		t.Errorf("err = %v", err)
	}
	_, err = settingsFor(t, "[ollama]\nbogus = 1\n")
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Errorf("err = %v", err)
	}
}
