// Package config reads the user's settings file, $XDG_CONFIG_HOME/harnisch/config.toml.
//
// Settings are resolved in order: the defaults here, then the file, then command-line flags the user
// gave explicitly. A missing file just means the defaults.
//
// There is deliberately no per-workspace config file. A workspace may be a repository anyone could
// have written, and settings decide where the conversation is sent (the Ollama host) and what the
// sandbox allows (its network), so they come only from the user. For the same reason the file must
// belong to the user and must not be writable by anyone else.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/pelletier/go-toml/v2"
)

// FileName is the name of the settings file in the harnisch config directory.
const FileName = "config.toml"

// Providers are the model providers the harness supports.
var Providers = []string{"ollama", "anthropic"}

// Efforts are the Anthropic effort levels; "" uses the model's default.
var Efforts = []string{"", "low", "medium", "high", "xhigh", "max"}

// Config holds every setting. The comments are printed by -show-config, so they are written for users.
type Config struct {
	Provider     string       `toml:"provider" comment:"Model provider: \"ollama\" or \"anthropic\"."`
	Ollama       Ollama       `toml:"ollama"`
	Anthropic    Anthropic    `toml:"anthropic"`
	Sessions     Sessions     `toml:"sessions"`
	Bash         Bash         `toml:"bash"`
	Instructions Instructions `toml:"instructions"`
	Subagents    Subagents    `toml:"subagents"`
}

type Ollama struct {
	Host  string `toml:"host" comment:"Ollama server URL."`
	Model string `toml:"model"`
	// NumCtx and NumPredict are explained in the README's Ollama section.
	NumCtx     int `toml:"num_ctx" comment:"Context window in tokens. Lower it if the model doesn't fit in memory; 0 uses the server's\ndefault, which is small."`
	NumPredict int `toml:"num_predict" comment:"Most tokens in one response, thinking included; reserved out of num_ctx. 0 for no limit."`
}

type Anthropic struct {
	Model     string `toml:"model" comment:"Empty uses the default model."`
	Effort    string `toml:"effort" comment:"low, medium, high, xhigh or max; empty uses the model's default."`
	Fallbacks bool   `toml:"fallbacks" comment:"Server-side refusal fallbacks."`
}

type Sessions struct {
	DB string `toml:"db" comment:"Session database: a path (~/ allowed), empty for $XDG_DATA_HOME/harnisch/sessions.db, or\n\"off\" to save nothing."`
}

type Bash struct {
	Enabled bool `toml:"enabled" comment:"Offer the sandboxed bash tool."`
	Network bool `toml:"network" comment:"Give sandboxed commands network access."`
}

type Instructions struct {
	AgentsMD bool `toml:"agents_md" comment:"Load instructions from AGENTS.md files."`
}

type Subagents struct {
	Enabled  bool `toml:"enabled" comment:"Let the model hand tasks to subagents, which work in a fresh context and report back.\nTheir tool calls need the same approvals as the model's own."`
	MaxTurns int  `toml:"max_turns" comment:"Most model responses one subagent may take before it is stopped."`
}

// MaxSubagentTurns is the highest subagents.max_turns allowed.
const MaxSubagentTurns = 200

// Default returns the settings used when neither the file nor a flag sets them.
func Default() Config {
	return Config{
		Provider: "ollama",
		Ollama: Ollama{
			Host:       "http://localhost:11434",
			Model:      "qwen3.8:27b",
			NumCtx:     32768,
			NumPredict: 8192,
		},
		Anthropic:    Anthropic{Effort: "high", Fallbacks: true},
		Bash:         Bash{Enabled: true},
		Instructions: Instructions{AgentsMD: true},
		Subagents:    Subagents{Enabled: true, MaxTurns: 30},
	}
}

// DefaultPath returns where the settings file is looked for: $XDG_CONFIG_HOME/harnisch/config.toml.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "harnisch", FileName), nil
}

// Load reads the settings file at path over the defaults. If the file doesn't exist and required is
// false, it returns the defaults and found is false. The result is not yet validated, since flags may
// still change it; call Validate once they have been applied.
func Load(path string, required bool) (cfg Config, found bool, err error) {
	cfg = Default()
	data, err := readOwn(path)
	if errors.Is(err, fs.ErrNotExist) && !required {
		return cfg, false, nil
	}
	if err != nil {
		return cfg, false, err
	}
	dec := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, false, fmt.Errorf("%s: %s", path, describe(err))
	}
	return cfg, true, nil
}

// readOwn reads a file that must belong to the user and be writable only by them, since whoever can
// write it decides where conversations are sent.
func readOwn(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s belongs to another user; it must be yours", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%s can be changed by other users; run: chmod go-w %s", path, path)
	}
	return os.ReadFile(path)
}

// describe turns a decoding error into one naming the line and the setting.
func describe(err error) string {
	var strict *toml.StrictMissingError
	if errors.As(err, &strict) {
		var msgs []string
		for _, e := range strict.Errors {
			row, _ := e.Position()
			msgs = append(msgs, fmt.Sprintf("line %d: unknown setting %q", row, strings.Join(e.Key(), ".")))
		}
		return strings.Join(msgs, "; ")
	}
	var derr *toml.DecodeError
	if errors.As(err, &derr) {
		row, _ := derr.Position()
		msg := strings.TrimPrefix(derr.Error(), "toml: ")
		// The library names the Go field, which means nothing to the user; the line points at the setting.
		if m := typeMismatch.FindStringSubmatch(msg); m != nil {
			msg = fmt.Sprintf("this setting needs %s, but the value is a TOML %s", goTypeNames[m[2]], m[1])
		}
		return fmt.Sprintf("line %d: %s", row, msg)
	}
	return err.Error()
}

// typeMismatch matches go-toml's error for a value of the wrong type.
var typeMismatch = regexp.MustCompile(`^cannot decode TOML (\w+) into struct field \S+ of type (\w+)$`)

// goTypeNames describes the setting types to the user.
var goTypeNames = map[string]string{"int": "a whole number", "string": "a quoted string", "bool": "true or false"}

// Validate checks the settings, naming the setting at fault.
func (c *Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if !slices.Contains(Providers, c.Provider) {
		bad("provider %q is not one of %s", c.Provider, strings.Join(Providers, ", "))
	}
	if u, err := url.Parse(c.Ollama.Host); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		bad("ollama.host %q is not an http or https URL", c.Ollama.Host)
	}
	if c.Ollama.NumCtx < 0 || c.Ollama.NumPredict < 0 {
		bad("ollama.num_ctx and ollama.num_predict can't be negative")
	} else if c.Ollama.NumCtx > 0 && c.Ollama.NumPredict >= c.Ollama.NumCtx {
		bad("ollama.num_predict (%d) must be smaller than ollama.num_ctx (%d), to leave room for the conversation",
			c.Ollama.NumPredict, c.Ollama.NumCtx)
	}
	if !slices.Contains(Efforts, c.Anthropic.Effort) {
		bad("anthropic.effort %q is not one of %s (or empty)", c.Anthropic.Effort, strings.Join(Efforts[1:], ", "))
	}
	if db := c.Sessions.DB; db != "" && db != "off" && !filepath.IsAbs(db) && !strings.HasPrefix(db, "~/") {
		bad("sessions.db %q must be an absolute path, start with ~/, or be \"off\"", db)
	}
	if c.Subagents.MaxTurns < 1 || c.Subagents.MaxTurns > MaxSubagentTurns {
		bad("subagents.max_turns (%d) must be between 1 and %d", c.Subagents.MaxTurns, MaxSubagentTurns)
	}
	return errors.Join(errs...)
}

// Model returns the model setting of the chosen provider.
func (c *Config) Model() string {
	if c.Provider == "anthropic" {
		return c.Anthropic.Model
	}
	return c.Ollama.Model
}

// SetModel sets the model of the chosen provider.
func (c *Config) SetModel(m string) {
	if c.Provider == "anthropic" {
		c.Anthropic.Model = m
	} else {
		c.Ollama.Model = m
	}
}

// DBPath returns sessions.db with a leading ~/ expanded: "" for the default location, "off" for none.
func (c *Config) DBPath() (string, error) {
	db := c.Sessions.DB
	if !strings.HasPrefix(db, "~/") {
		return db, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("sessions.db: %w", err)
	}
	return filepath.Join(home, db[2:]), nil
}

// TOML returns the settings as a file, with comments.
func (c *Config) TOML() (string, error) {
	var b bytes.Buffer
	enc := toml.NewEncoder(&b).SetIndentTables(false)
	if err := enc.Encode(c); err != nil {
		return "", err
	}
	return b.String(), nil
}
