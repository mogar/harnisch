package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/safefile"
	"github.com/mogar/harnisch/internal/text"
)

const (
	maxGrepMatches   = 500     // stop searching after this many matching lines
	maxGrepLineBytes = 300     // longer matching lines are shortened (e.g. minified code)
	maxGrepFileBytes = 4 << 20 // larger files are skipped, unless the search is of that file alone
	// maxGrepNamedBytes is the largest file searched when the call names it. It is more than maxFileBytes, so
	// that a log too large to read can still be searched.
	maxGrepNamedBytes = 64 << 20
)

// grepSkipDirs are dependency and cache directories skipped unless the search starts inside them.
var grepSkipDirs = map[string]bool{"node_modules": true, "vendor": true, "__pycache__": true}

// errEnoughMatches stops the walk once maxGrepMatches lines have matched.
var errEnoughMatches = errors.New("enough matches")

// Grep is the grep tool. It leaves out what a person searching a project would not want, and likely secrets.
type Grep struct{ Root *Root }

func (Grep) Name() string {
	return "grep"
}

func (Grep) Description() string {
	return "Search for a literal string in files. Returns matching lines as path:line: text, with 1-based line " +
		"numbers. Searches the workspace by default. Skips hidden files and directories, files ignored by " +
		".gitignore, dependency directories (node_modules, vendor, __pycache__), likely secrets, binary files and " +
		"files over 4 MB, unless path names them directly (then up to " + fmt.Sprint(maxGrepNamedBytes>>20) + " MB). " +
		"Stops after " + fmt.Sprint(maxGrepMatches) + " matches."
}

func (Grep) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"pattern": {
				"type": "string",
				"description": "The exact text to search for."
			},
			"path": {
				"type": "string",
				"description": "The directory or file to search, relative to the workspace root. Defaults to the root."
			}
		},
		"required": ["pattern"]
	}`)
}

func (g Grep) Prepare(input json.RawMessage) (Call, error) {
	var params struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("failed to unmarshal input: %w", err)
	}
	if params.Pattern == "" {
		return nil, errors.New("pattern must not be empty")
	}
	if params.Path == "" {
		params.Path = "."
	}
	resolvedPath, err := g.Root.ResolvePath(params.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}
	return NewCall(func(ctx context.Context) (string, error) {
		// Ignore files and secret names are judged relative to the workspace, or to the search's own
		// starting point when it lies outside the workspace.
		top := g.Root.Dir()
		if !g.Root.Contains(resolvedPath) {
			top = resolvedPath
		}
		ignore := newGitignore(top)

		var matches []string
		err := filepath.WalkDir(resolvedPath, func(path string, d os.DirEntry, err error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
				if path == resolvedPath {
					return err // the starting path itself is unusable
				}
				// Skip unreadable entries rather than abandoning the whole search.
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			// What the search started at is searched whatever it is; beneath it, skip what a person
			// searching a project would not want: hidden entries (.git, .venv, .env), dependencies,
			// ignored files and likely secrets.
			if path != resolvedPath {
				name := d.Name()
				rel, _ := filepath.Rel(top, path)
				skip := strings.HasPrefix(name, ".") ||
					(d.IsDir() && grepSkipDirs[name]) ||
					ignore.ignored(path, d.IsDir()) ||
					(!d.IsDir() && permissions.IsSecret(rel))
				if skip {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			if d.IsDir() {
				return nil
			}
			// WalkDir doesn't descend into symlinked directories, but reading a symlink follows it.
			// Only search symlinks that resolve to regular files inside the workspace.
			file := path
			if d.Type()&os.ModeSymlink != 0 {
				target, err := g.Root.ResolvePath(path)
				if err != nil || !g.Root.Contains(target) {
					return nil
				}
				// The link's own name was checked above, but what it points to is what gets read.
				if rel, err := filepath.Rel(g.Root.Dir(), target); err != nil || permissions.IsSecret(rel) {
					return nil
				}
				if info, err := os.Stat(target); err != nil || !info.Mode().IsRegular() {
					return nil
				}
				file = target
			} else if !d.Type().IsRegular() && path != resolvedPath {
				return nil // devices, sockets, pipes
			}
			limit := int64(maxGrepFileBytes)
			if path == resolvedPath {
				limit = maxGrepNamedBytes
			}
			data, err := safefile.Read(file, limit)
			if err != nil {
				// "No matches" would be wrong about a file that the call names.
				if path == resolvedPath {
					return fmt.Errorf("can't read %s: %w", path, err)
				}
				return nil
			}
			if isBinary(data) {
				return nil
			}
			relPath, _ := filepath.Rel(g.Root.Dir(), path)
			n := 0
			for line := range strings.SplitSeq(string(data), "\n") {
				n++
				if !strings.Contains(line, params.Pattern) {
					continue
				}
				matches = append(matches, fmt.Sprintf("%s:%d: %s", relPath, n, shorten(strings.TrimSuffix(line, "\r"))))
				if len(matches) >= maxGrepMatches {
					return errEnoughMatches
				}
			}
			return nil
		})
		var note string
		switch {
		case errors.Is(err, errEnoughMatches):
			note = fmt.Sprintf("\n\n[stopped after %d matches; use a more specific pattern or path]", maxGrepMatches)
		case err != nil:
			return "", fmt.Errorf("failed to search files: %w", err)
		}
		if len(matches) == 0 {
			return "(no matches found)", nil
		}
		return Truncate(strings.Join(matches, "\n"), g.Root.budget()) + note, nil
	}, permissions.Access{Op: permissions.OpRead, Path: resolvedPath}), nil
}

// shorten clips a matching line to maxGrepLineBytes, on a character boundary.
func shorten(line string) string {
	if len(line) <= maxGrepLineBytes {
		return line
	}
	return text.Head(line, maxGrepLineBytes) + " [...]"
}

// isBinary reports whether data looks like a binary file: a NUL byte in the first 8 KB, as git and grep
// use.
func isBinary(data []byte) bool {
	if len(data) > 8000 {
		data = data[:8000]
	}
	return bytes.IndexByte(data, 0) >= 0
}
