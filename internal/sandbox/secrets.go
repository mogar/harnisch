package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/mogar/harnisch/internal/permissions"
)

// Hidden is a path that Config.HideSecrets covers up in the sandbox.
type Hidden struct {
	Path string
	Dir  bool // covered by an empty directory rather than an unreadable file
}

// secrets finds what HideSecrets hides, at any depth: the files permissions.IsSecret names, whole
// directories whose contents it treats as secret, and what a symlink with such a name points to if that
// is inside the workspace. A directory that can't be read is hidden too: it can't be searched for
// secrets, and if the user owns it, a command could make it readable.
//
// Unlike Scan it doesn't pass over node_modules: a secret there is as readable as one anywhere else.
func (c Config) secrets() ([]Hidden, error) {
	var found []Hidden
	err := filepath.WalkDir(c.Workspace, func(path string, d fs.DirEntry, err error) error {
		if path == c.Workspace {
			return err
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // deleted since its parent was listed
			}
			found = append(found, Hidden{Path: path, Dir: d.IsDir()})
			return nil
		}
		rel, err := filepath.Rel(c.Workspace, path)
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if secretDir(rel) {
				found = append(found, Hidden{Path: path, Dir: true})
				return fs.SkipDir
			}
		case d.Type()&fs.ModeSymlink != 0:
			// A symlink can't be mounted over, so hide what it points to.
			if !permissions.IsSecret(rel) && !secretDir(rel) {
				return nil
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil || !c.inside(target) {
				return nil // dangling, or not in the sandbox at all
			}
			info, err := os.Stat(target)
			if err != nil {
				return nil
			}
			if permissions.IsSecret(rel) || info.IsDir() {
				found = append(found, Hidden{Path: target, Dir: info.IsDir()})
			}
		case permissions.IsSecret(rel):
			found = append(found, Hidden{Path: path})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("looking for secrets to hide from the command: %w", err)
	}
	return outermost(found), nil
}

// secretDir reports whether everything in the directory rel is treated as secret, as in .ssh.
func secretDir(rel string) bool {
	return permissions.IsSecret(filepath.Join(rel, "x"))
}

// outermost drops duplicates and paths inside a hidden directory. Those are covered already, and bwrap
// would fail to mount over them, since the empty directory doesn't have them.
func outermost(all []Hidden) []Hidden {
	dirs := make(map[string]bool)
	for _, h := range all {
		if h.Dir {
			dirs[h.Path] = true
		}
	}
	covered := func(path string) bool {
		for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if dirs[dir] {
				return true
			}
		}
		return false
	}
	var out []Hidden
	seen := make(map[string]bool)
	for _, h := range all {
		if !seen[h.Path] && !covered(h.Path) {
			seen[h.Path] = true
			out = append(out, h)
		}
	}
	return out
}
