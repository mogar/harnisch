package tool

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/mogar/harnisch/internal/paths"
	"github.com/mogar/harnisch/internal/permissions"
)

// Root is the workspace directory. Tools use it to resolve paths; it does not restrict them. Whether a
// path inside or outside the workspace may be accessed is decided by the permissions engine.
//
// Root also records which files (and which lines of them) the model has read this session, so edits can
// refuse to touch lines the model hasn't seen or a file that changed after it was read. Use one Root per
// session.
type Root struct {
	dir         string
	seen        seenFiles
	resultLimit int // see SetResultLimit
}

func NewRoot(dir string) (*Root, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path of root directory: %w", err)
	}
	// Support symlinks in the root directory by resolving them to their real paths.
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve symlinks in root directory: %w", err)
	}
	return &Root{dir: realDir, seen: seenFiles{files: make(map[string]*seenFile)}}, nil
}

// Fork returns a Root for the same workspace and result limit that records what another model has read:
// a subagent's tools use one, so neither agent can edit lines only the other has seen. An edit through
// either changes the file, so the other must read it again before editing it.
func (r *Root) Fork() *Root {
	return &Root{dir: r.dir, seen: seenFiles{files: make(map[string]*seenFile)}, resultLimit: r.resultLimit}
}

func (r *Root) Dir() string {
	return r.dir
}

// SetResultLimit sets the most bytes the tools using this Root return in one result (see ResultLimit);
// 0 means MaxResultBytes. Set it before the tools are used.
func (r *Root) SetResultLimit(n int) {
	r.resultLimit = n
}

// ResultLimit returns the most bytes a tool result may hold.
func (r *Root) ResultLimit() int {
	if r.resultLimit <= 0 {
		return MaxResultBytes
	}
	return r.resultLimit
}

// budget is the most a tool's own output may take, leaving room for its notes within the result limit.
func (r *Root) budget() int {
	return r.ResultLimit() - 512
}

// ResolvePath returns the absolute, symlink-resolved form of path, which may be relative to the root.
// The path may lie outside the workspace.
func (r *Root) ResolvePath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("path cannot be empty")
	}
	joined := path
	if !filepath.IsAbs(path) {
		joined = filepath.Join(r.dir, path)
	}
	return resolveSymlinks(filepath.Clean(joined))
}

var _ permissions.Workspace = (*Root)(nil)

// Contains reports whether the absolute, symlink-resolved path is the root or lies beneath it.
func (r *Root) Contains(path string) bool {
	return paths.Within(r.dir, path)
}

// resolveSymlinks resolves symlinks in a clean absolute path whose tail may not exist yet (e.g. a file
// about to be created). The deepest existing ancestor is resolved and the missing components are
// appended; nothing beneath a missing directory can be a symlink, so the result is where a write lands.
func resolveSymlinks(path string) (string, error) {
	var missing []string
	for {
		realPath, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(append([]string{realPath}, missing...)...), nil
		}
		// If the entry exists but can't be resolved (a dangling symlink, a loop, or no permission),
		// we can't know where it points, so refuse rather than guess.
		if _, lerr := os.Lstat(path); lerr == nil || !os.IsNotExist(lerr) {
			return "", fmt.Errorf("failed to resolve path %q: %w", path, err)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", fmt.Errorf("failed to resolve path %q: %w", path, err)
		}
		missing = append([]string{filepath.Base(path)}, missing...)
		path = parent
	}
}
