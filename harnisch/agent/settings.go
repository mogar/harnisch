package main

import (
	"flag"
	"fmt"

	"github.com/mogar/harnisch/internal/config"
)

// settingFlags are the flags that override a setting of the config file. Only flags given on the
// command line apply, so a setting in the file holds unless a flag says otherwise; -sandbox-net=false,
// for example, turns off network access that the file turns on.
type settingFlags struct {
	provider, host, model, effort, db string
	numCtx, numPredict                int
	noFallbacks, noBash, sandboxNet   bool
	noAgentsMD, autoApprove, noMCP    bool
}

// defineSettingFlags defines the setting flags on fs. Their defaults, shown by -help, are the
// built-in ones; the config file may change them.
func defineSettingFlags(fs *flag.FlagSet) *settingFlags {
	d := config.Default()
	f := &settingFlags{}
	fs.StringVar(&f.provider, "provider", d.Provider, "model provider: ollama, openai (any OpenAI-compatible server, such as Loom) or anthropic")
	fs.StringVar(&f.model, "model", "", fmt.Sprintf("model name (default %s for ollama, the provider's default for anthropic; openai needs one)", d.Ollama.Model))
	fs.StringVar(&f.host, "host", "", fmt.Sprintf("ollama, openai: server URL (default %s for ollama, %s for openai)", d.Ollama.Host, d.OpenAI.Host))
	fs.IntVar(&f.numCtx, "num-ctx", d.Ollama.NumCtx, "ollama: context window in tokens (lower it if the model doesn't fit in memory; 0 uses the server default, which is small)")
	fs.IntVar(&f.numPredict, "num-predict", d.Ollama.NumPredict, "ollama: most tokens in one response, thinking included; reserved out of -num-ctx (0 for no limit)")
	fs.StringVar(&f.effort, "effort", d.Anthropic.Effort, "anthropic: effort level (low, medium, high, xhigh, max; empty for the model default)")
	fs.BoolVar(&f.noFallbacks, "no-fallbacks", false, "anthropic: disable server-side refusal fallbacks")
	fs.StringVar(&f.db, "db", "", `session database (default ~/.local/share/harnisch/sessions.db, or under $XDG_DATA_HOME if set); "off" disables saving`)
	fs.BoolVar(&f.noBash, "no-bash", false, "don't offer the sandboxed bash tool")
	fs.BoolVar(&f.sandboxNet, "sandbox-net", false, "give sandboxed commands network access")
	fs.BoolVar(&f.autoApprove, "auto-approve", false, "edit files in the workspace and run sandboxed commands without asking, except for protected paths, likely secrets and commands with network access")
	fs.BoolVar(&f.noAgentsMD, "no-agents-md", false, "don't load instructions from AGENTS.md files")
	fs.BoolVar(&f.noMCP, "no-mcp", false, "don't start the MCP servers set up in the settings file")
	return f
}

// apply sets the settings of the flags given on fs's command line in c.
func (f *settingFlags) apply(fs *flag.FlagSet, c *config.Config) {
	modelSet, hostSet := false, false // applied below, once the provider is known
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "provider":
			c.Provider = f.provider
		case "model":
			modelSet = true
		case "host":
			hostSet = true
		case "num-ctx":
			c.Ollama.NumCtx = f.numCtx
		case "num-predict":
			c.Ollama.NumPredict = f.numPredict
		case "effort":
			c.Anthropic.Effort = f.effort
		case "no-fallbacks":
			c.Anthropic.Fallbacks = !f.noFallbacks
		case "db":
			c.Sessions.DB = f.db
		case "no-bash":
			c.Bash.Enabled = !f.noBash
		case "sandbox-net":
			c.Bash.Network = f.sandboxNet
		case "auto-approve":
			c.AutoApprove = f.autoApprove
		case "no-agents-md":
			c.Instructions.AgentsMD = !f.noAgentsMD
		case "no-mcp":
			c.MCP.Enabled = !f.noMCP
		}
	})
	if modelSet {
		c.SetModel(f.model)
	}
	if hostSet {
		c.SetHost(f.host)
	}
}

// loadSettings reads the config file named by path ("" for the default location, "off" for none),
// applies the setting flags given on fs's command line, and validates the result. found reports
// whether a file was read.
func loadSettings(path string, fs *flag.FlagSet, f *settingFlags) (cfg config.Config, found bool, err error) {
	cfg = config.Default()
	if path != "off" {
		required := path != ""
		if !required {
			if path, err = config.DefaultPath(); err != nil {
				return cfg, false, err
			}
		}
		if cfg, found, err = config.Load(path, required); err != nil {
			return cfg, false, fmt.Errorf("config file: %w", err)
		}
	}
	f.apply(fs, &cfg)
	if err := cfg.Validate(); err != nil {
		if found {
			return cfg, found, fmt.Errorf("settings (from %s and flags): %w", path, err)
		}
		return cfg, found, fmt.Errorf("settings: %w", err)
	}
	return cfg, found, nil
}
