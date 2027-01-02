package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/config"
)

func TestWorkspaceCantHoldTheHarnessFiles(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := func(path string) string {
		p := filepath.Join(base, path)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	home := dir("users/me")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", dir("xdg/config"))
	t.Setenv("XDG_DATA_HOME", dir("xdg/data"))
	t.Setenv("XDG_CACHE_HOME", dir("xdg/cache"))
	project, dotfiles := dir("users/me/project"), dir("users/me/dotfiles")
	if err := os.Symlink(home, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	// The settings file is often a symlink into a repository of dotfiles.
	dir("xdg/config/harnisch")
	if err := os.WriteFile(filepath.Join(dotfiles, "config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dotfiles, "config.toml"), filepath.Join(base, "xdg/config/harnisch/config.toml")); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct{ name, ws, db, settings, want string }{
		{"project", project, "", "", ""},
		{"project, files elsewhere", project, filepath.Join(base, "x.db"), filepath.Join(base, "x.toml"), ""},
		{"home", home, "", "", "your home directory"},
		{"home by a symlink", filepath.Join(base, "link"), "", "", "your home directory"},
		{"above home", filepath.Join(base, "users"), "", "", "your home directory"},
		{"the whole disk", "/", "", "", "your home directory"},
		{"settings directory", filepath.Join(base, "xdg/config"), "", "", "settings"},
		{"inside the settings directory", dir("xdg/config/harnisch/sub"), "", "", "settings"},
		{"settings by a symlink", dotfiles, "", "", "settings"},
		{"data directory, not made yet", filepath.Join(base, "xdg/data"), "", "", "audit log"},
		{"inside a sandbox home", dir("xdg/cache/harnisch/sandbox/x"), "", "", "sandbox homes"},
		{"-db in the workspace", project, filepath.Join(project, "s.db"), "", "audit log"},
		{"-db off", project, "off", "", ""},
		{"-config in the workspace", project, "", filepath.Join(project, "c.toml"), "settings"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Bash.Enabled, cfg.Sessions.DB = false, tt.db
			s, err := New(context.Background(), Options{Config: cfg, Workspace: tt.ws, SettingsFile: tt.settings})
			if err == nil {
				s.Close()
			}
			if tt.want == "" && err != nil {
				t.Errorf("refused: %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "-root")) {
				t.Errorf("err = %v, want it to mention %q and -root", err, tt.want)
			}
		})
	}
}

// Scanned on its own, .github/workflows would be a directory called workflows, which isn't protected.
func TestMCPServerCantWriteDotGitHub(t *testing.T) {
	ws := t.TempDir()
	for _, dir := range []string{".github", "models"} {
		if err := os.Mkdir(filepath.Join(ws, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := launchFor("x", config.MCPServer{Command: "/usr/bin/true", WriteDir: ".github"}, real); err == nil || !strings.Contains(err.Error(), "workflows") {
		t.Errorf("err = %v", err)
	}
	if _, err := launchFor("x", config.MCPServer{Command: "/usr/bin/true", WriteDir: "models"}, real); err != nil {
		t.Error(err)
	}
}
