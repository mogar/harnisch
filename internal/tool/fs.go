package tool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/mogar/harnisch/internal/permissions"
)

// Root is the workspace directory. Tools use it to resolve paths; it does not restrict them. Whether a
// path inside or outside the workspace may be accessed is decided by the permissions engine.
//
// Root also records which files the model has read this session, so edits can refuse to touch a file the
// model hasn't seen or that changed after it was read. Use one Root per session.
type Root struct {
	dir  string
	seen seenFiles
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
	return &Root{dir: realDir, seen: seenFiles{hashes: make(map[string][sha256.Size]byte)}}, nil
}

func (r *Root) Dir() string {
	return r.dir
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
	rel, err := filepath.Rel(r.dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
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

// seenFiles maps a resolved path to the hash of its contents as the model last saw them.
type seenFiles struct {
	mu     sync.Mutex
	hashes map[string][sha256.Size]byte
}

// markSeen records that the model has seen path with the given contents.
func (r *Root) markSeen(path string, data []byte) {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	r.seen.hashes[path] = sha256.Sum256(data)
}

// checkFresh returns an error unless the model has read path this session and its current contents are
// what it saw. This stops edits based on a stale or imagined view of the file.
func (r *Root) checkFresh(path string, current []byte) error {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	h, ok := r.seen.hashes[path]
	if !ok {
		return fmt.Errorf("%s has not been read this session; call read_file on it before modifying it", path)
	}
	if h != sha256.Sum256(current) {
		return fmt.Errorf("%s changed since it was last read; call read_file again before modifying it", path)
	}
	return nil
}

// numberLines prefixes each line with its 1-based line number.
func numberLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = fmt.Sprintf("%d: %s", i+1, line)
	}
	return strings.Join(lines, "\n")
}

// Read File Tool

type ReadFile struct{ Root *Root }

func (ReadFile) Name() string {
	return "read_file"
}

func (ReadFile) Description() string {
	return "Read the contents of a text file within the workspace. Returns the file with 1-based line numbers prefixed."
}

func (ReadFile) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "The path to the file to read, relative to the workspace root."
			}
		},
		"required": ["path"]
	}`)
}

func (rf ReadFile) Prepare(input json.RawMessage) (Call, error) {
	var params struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("failed to unmarshal input: %w", err)
	}
	resolvedPath, err := rf.Root.ResolvePath(params.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}
	return NewCall(func(ctx context.Context) (string, error) {
		data, err := os.ReadFile(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("failed to read file: %w", err)
		}
		rf.Root.markSeen(resolvedPath, data)
		return Truncate(numberLines(string(data))), nil
	}, permissions.Access{Op: permissions.OpRead, Path: resolvedPath}), nil
}

// List Directory Tool

type ListDir struct{ Root *Root }

func (ListDir) Name() string {
	return "list_dir"
}

func (ListDir) Description() string {
	return "List the contents of a directory within the workspace. Returns a JSON array of file and directory names."
}

func (ListDir) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "The path to the directory to list, relative to the workspace root."
			}
		},
		"required": ["path"]
	}`)
}

func (ld ListDir) Prepare(input json.RawMessage) (Call, error) {
	var params struct {
		Path string `json:"path"`
	}
	// Models may send null or omit the path, which we treat as the root directory.
	if len(input) > 0 {
		_ = json.Unmarshal(input, &params)
	}
	if params.Path == "" {
		params.Path = "."
	}
	resolvedPath, err := ld.Root.ResolvePath(params.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}
	return NewCall(func(ctx context.Context) (string, error) {
		entries, err := os.ReadDir(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("failed to read directory: %w", err)
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue // Skip hidden files and directories.
			}
			if entry.IsDir() {
				names = append(names, entry.Name()+"/")
			} else {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			return "(empty directory)", nil
		}
		return Truncate(strings.Join(names, "\n")), nil
	}, permissions.Access{Op: permissions.OpRead, Path: resolvedPath}), nil
}

// Find and Replace in File tool

type FindReplaceInFile struct{ Root *Root }

func (FindReplaceInFile) Name() string {
	return "find_replace_in_file"
}

func (FindReplaceInFile) Description() string {
	return "Replace an exact snippet of text in a file within the workspace. The file must have been read with " +
		"read_file first. old_text must match the file exactly, including whitespace and indentation (do not " +
		"include the line-number prefixes from read_file), and must occur exactly once unless replace_all is " +
		"true. Include enough surrounding lines to make the match unique. Returns the new contents of the file " +
		"with 1-based line numbers prefixed."
}

func (FindReplaceInFile) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "The path to the file to modify, relative to the workspace root."
			},
			"old_text": {
				"type": "string",
				"description": "The exact text to replace. Must occur exactly once unless replace_all is true."
			},
			"new_text": {
				"type": "string",
				"description": "The text to replace it with."
			},
			"replace_all": {
				"type": "boolean",
				"description": "Replace every occurrence of old_text instead of requiring a unique match. Defaults to false."
			}
		},
		"required": ["path", "old_text", "new_text"]
	}`)
}

func (fr FindReplaceInFile) Prepare(input json.RawMessage) (Call, error) {
	var params struct {
		Path       string `json:"path"`
		OldText    string `json:"old_text"`
		NewText    string `json:"new_text"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("failed to unmarshal input: %w", err)
	}
	if params.OldText == "" {
		return nil, fmt.Errorf("old_text must not be empty; use create_file to write a whole file")
	}
	if params.OldText == params.NewText {
		return nil, fmt.Errorf("old_text and new_text are identical; nothing to change")
	}
	resolvedPath, err := fr.Root.ResolvePath(params.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}
	return NewCall(func(ctx context.Context) (string, error) {
		data, err := os.ReadFile(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("failed to read file: %w", err)
		}
		if err := fr.Root.checkFresh(resolvedPath, data); err != nil {
			return "", err
		}
		newData, err := replaceText(string(data), params.OldText, params.NewText, params.ReplaceAll)
		if err != nil {
			return "", err
		}
		if err := writePreservingMode(resolvedPath, []byte(newData)); err != nil {
			return "", fmt.Errorf("failed to write file: %w", err)
		}
		fr.Root.markSeen(resolvedPath, []byte(newData))
		return Truncate(numberLines(newData)), nil
	}, permissions.Access{Op: permissions.OpWrite, Path: resolvedPath}), nil
}

// replaceText replaces oldText in content. Unless replaceAll is set, oldText must occur exactly once.
// It never guesses: a missing or ambiguous match is an error that tells the model how to correct it.
func replaceText(content, oldText, newText string, replaceAll bool) (string, error) {
	// Models emit "\n" line endings; adapt to a file that uses CRLF. This changes no meaning.
	if strings.Contains(content, "\r\n") && !strings.Contains(oldText, "\r\n") {
		oldText = strings.ReplaceAll(oldText, "\n", "\r\n")
		newText = strings.ReplaceAll(newText, "\n", "\r\n")
	}

	switch n := strings.Count(content, oldText); {
	case n == 0:
		return "", fmt.Errorf("old_text was not found in the file; no changes were made. %s", nearMatch(content, oldText))
	case n > 1 && !replaceAll:
		return "", fmt.Errorf("old_text occurs %d times (starting at lines %s); no changes were made. "+
			"Include more surrounding context to make it unique, or set replace_all to true",
			n, joinInts(matchLines(content, oldText)))
	}
	return strings.ReplaceAll(content, oldText, newText), nil
}

// nearMatch describes lines that match the first line of oldText once whitespace is ignored, quoting
// them exactly so the model can see the whitespace it got wrong.
func nearMatch(content, oldText string) string {
	var first string
	for _, line := range strings.Split(oldText, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			first = t
			break
		}
	}
	if first == "" {
		return "old_text contains only whitespace."
	}

	const maxHints = 3
	var hints []string
	for i, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(line) == first {
			hints = append(hints, fmt.Sprintf("line %d: %q", i+1, strings.TrimSuffix(line, "\r")))
			if len(hints) == maxHints {
				break
			}
		}
	}
	if len(hints) == 0 {
		return "No line matches the first line of old_text either, even ignoring whitespace; re-read the file."
	}
	return "The first line of old_text matches these lines apart from whitespace (exact text quoted): " +
		strings.Join(hints, "; ") + ". Copy the whitespace exactly."
}

// matchLines returns the 1-based line numbers where non-overlapping occurrences of sub begin.
func matchLines(content, sub string) []int {
	var lines []int
	offset := 0
	for {
		i := strings.Index(content[offset:], sub)
		if i < 0 {
			return lines
		}
		pos := offset + i
		lines = append(lines, strings.Count(content[:pos], "\n")+1)
		offset = pos + len(sub)
	}
}

func joinInts(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, ", ")
}

// writePreservingMode overwrites an existing file without changing its permission bits.
func writePreservingMode(path string, data []byte) error {
	mode := os.FileMode(0644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return os.WriteFile(path, data, mode)
}

// grep

type Grep struct{ Root *Root }

func (Grep) Name() string {
	return "grep"
}

func (Grep) Description() string {
	return "Search for a pattern in files within the workspace. Returns matching lines with 1-based line numbers prefixed."
}

func (Grep) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"pattern": {
				"type": "string",
				"description": "The pattern to search for."
			},
			"path": {
				"type": "string",
				"description": "The path to the directory to search, relative to the workspace root."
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
	if params.Path == "" {
		params.Path = "."
	}
	resolvedPath, err := g.Root.ResolvePath(params.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}
	return NewCall(func(ctx context.Context) (string, error) {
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
			// Skip hidden files and directories (.git, .venv, ...), unless the search started there.
			if path != resolvedPath && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			// WalkDir doesn't descend into symlinked directories, but reading a symlink follows it.
			// Only search symlinks that resolve to regular files inside the workspace.
			if d.Type()&os.ModeSymlink != 0 {
				target, err := g.Root.ResolvePath(path)
				if err != nil || !g.Root.Contains(target) {
					return nil
				}
				if info, err := os.Stat(target); err != nil || !info.Mode().IsRegular() {
					return nil
				}
			} else if !d.Type().IsRegular() {
				return nil // devices, sockets, pipes
			}
			data, err := os.ReadFile(path)
			if err != nil {
				if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if isBinary(data) {
				return nil
			}
			relPath, _ := filepath.Rel(g.Root.Dir(), path)
			for i, line := range strings.Split(string(data), "\n") {
				if strings.Contains(line, params.Pattern) {
					matches = append(matches, fmt.Sprintf("%s:%d: %s", relPath, i+1, strings.TrimSuffix(line, "\r")))
				}
			}
			return nil
		})
		if err != nil {
			return "", fmt.Errorf("failed to search files: %w", err)
		}
		if len(matches) == 0 {
			return "(no matches found)", nil
		}
		return Truncate(strings.Join(matches, "\n")), nil
	}, permissions.Access{Op: permissions.OpRead, Path: resolvedPath}), nil
}

// isBinary reports whether data looks like a binary file: a NUL byte in the first 8 KB, as git and grep
// use.
func isBinary(data []byte) bool {
	if len(data) > 8000 {
		data = data[:8000]
	}
	return bytes.IndexByte(data, 0) >= 0
}

// Create File Tool

type CreateFile struct{ Root *Root }

func (CreateFile) Name() string {
	return "create_file"
}

func (CreateFile) Description() string {
	return "Create a file at the given path, optionally with provided string contents. To overwrite an " +
		"existing file it must have been read with read_file first; prefer find_replace_in_file for edits."
}

func (CreateFile) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "The path to the file to create, relative to the workspace root."
			},
			"contents": {
				"type": "string",
				"description": "Optional string contents to write to the file."
			}
		},
		"required": ["path"]
	}`)
}

func (cf CreateFile) Prepare(input json.RawMessage) (Call, error) {
	var params struct {
		Path     string `json:"path"`
		Contents string `json:"contents"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("failed to unmarshal input: %w", err)
	}
	resolvedPath, err := cf.Root.ResolvePath(params.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}
	return NewCall(func(ctx context.Context) (string, error) {
		// Ensure parent directories exist.
		dir := filepath.Dir(resolvedPath)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", fmt.Errorf("failed to create parent directories: %w", err)
		}
		// Overwriting is an edit, so it gets the same freshness check.
		existing, err := os.ReadFile(resolvedPath)
		switch {
		case err == nil:
			if err := cf.Root.checkFresh(resolvedPath, existing); err != nil {
				return "", fmt.Errorf("file already exists: %w", err)
			}
		case !errors.Is(err, fs.ErrNotExist):
			return "", fmt.Errorf("failed to check existing file: %w", err)
		}
		if err := writePreservingMode(resolvedPath, []byte(params.Contents)); err != nil {
			return "", fmt.Errorf("failed to write file: %w", err)
		}
		cf.Root.markSeen(resolvedPath, []byte(params.Contents))
		// Format with line numbers for consistency with other file tools.
		return Truncate(numberLines(params.Contents)), nil
	}, permissions.Access{Op: permissions.OpWrite, Path: resolvedPath}), nil
}
