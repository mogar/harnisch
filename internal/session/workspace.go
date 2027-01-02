package session

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/mogar/harnisch/internal/config"
	"github.com/mogar/harnisch/internal/paths"
	"github.com/mogar/harnisch/internal/sandbox"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/tool"
)

// checkWorkspace refuses a workspace that holds the user's home directory or the harness's own files. The
// model can edit what is in the workspace, so with those in it, it could change its own settings, grants
// and audit log, or the user's shell and login files. settingsFile is the settings file in use if it isn't
// the default one, or "".
func checkWorkspace(root *tool.Root, cfg config.Config, settingsFile string) error {
	ws := root.Dir()
	// Compare real paths, as the workspace's is. One that can't be resolved is compared as it is.
	real := func(path string) string {
		if r, err := root.ResolvePath(path); err == nil {
			return r
		}
		return filepath.Clean(path)
	}
	refuse := func(why string) error {
		return fmt.Errorf("%s can't be the workspace: %s. Start in a project's directory, or name one with -root", ws, why)
	}

	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) && paths.Within(ws, real(home)) {
		return refuse("it holds your home directory, so the model could change your shell's files and the harness's own")
	}

	// The harness's own directories may be elsewhere ($XDG_CONFIG_HOME and the like). The workspace can't be
	// inside them either.
	type location struct{ what, path string }
	var dirs, files []location
	if path, err := config.DefaultPath(); err == nil {
		dirs = append(dirs, location{"settings", filepath.Dir(path)})
		files = append(files, location{"settings", path}) // which may be a symlink to somewhere else
	}
	if path, err := store.DefaultPath(); err == nil {
		dirs = append(dirs, location{"sessions and audit log", filepath.Dir(path)})
		files = append(files, location{"sessions and audit log", path})
	}
	if home, err := sandbox.HomeFor(ws); err == nil {
		dirs = append(dirs, location{"sandbox homes", filepath.Dir(filepath.Dir(home))})
	}
	db, err := cfg.DBPath()
	if err != nil {
		return err
	}
	if db != "" && db != "off" {
		files = append(files, location{"sessions and audit log", db})
	}
	if settingsFile != "" {
		abs, err := filepath.Abs(settingsFile)
		if err != nil {
			return err
		}
		files = append(files, location{"settings", abs})
	}
	for _, d := range dirs {
		if paths.Within(real(d.path), ws) {
			return refuse(fmt.Sprintf("it is in %s, where the harness keeps its %s", d.path, d.what))
		}
	}
	for _, l := range append(dirs, files...) {
		if paths.Within(ws, real(l.path)) {
			return refuse(fmt.Sprintf("it holds the harness's %s, %s, which the model could then change", l.what, l.path))
		}
	}
	return nil
}
