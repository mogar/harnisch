// Package instructions loads standing instructions for the model from AGENTS.md files and formats them
// for the system prompt.
//
// Two files are read, if they exist:
//
//	<config dir>/harnisch/AGENTS.md   the user's own instructions, for every workspace
//	<workspace>/AGENTS.md             the workspace's instructions (the cross-tool convention)
//
// The workspace's file comes with the project, so it may have been written by anyone. It gets the same
// checks as a read by the model: it must resolve (following symlinks) to a regular file inside the
// workspace that isn't likely to hold secrets, since its contents go to the model provider unasked.
// It is still untrusted text: it can steer the model, but it can't change what the permission engine
// allows.
package instructions

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mogar/harnisch/internal/paths"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/safefile"
	"github.com/mogar/harnisch/internal/text"
	"github.com/mogar/harnisch/internal/tuning"
)

// FileName is the name of an instructions file.
const FileName = "AGENTS.md"

// Source is one instructions file that was loaded.
type Source struct {
	Path      string // as shown to the user and the model: relative to the workspace, or ~-abbreviated
	Text      string // the contents, possibly truncated
	Lines     int
	Truncated bool // cut to the size limit
	Workspace bool // the workspace's file, as opposed to the user's own
}

// Instructions are the files loaded, in the order the prompt presents them: the user's, then the
// workspace's, so the more specific one comes last.
type Instructions struct {
	Sources []Source
}

// Options say where to look.
type Options struct {
	Workspace permissions.Workspace // nil skips the workspace's file
	UserFile  string                // the user's own file; "" skips it (see UserFile)
	Limit     int                   // most bytes kept from each file; see Limit
}

// UserFile returns the default path of the user's own instructions: $XDG_CONFIG_HOME/harnisch/AGENTS.md.
func UserFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "harnisch", FileName), nil
}

// Limit returns the most bytes kept from each instructions file for a model whose requests may hold
// maxInputTokens tokens (0 if unknown): 1/tuning.InstructionsShare of the window, between
// tuning.MinInstructionBytes and tuning.MaxInstructionBytes.
func Limit(maxInputTokens int) int {
	if maxInputTokens <= 0 {
		return tuning.MaxInstructionBytes
	}
	n := maxInputTokens / tuning.InstructionsShare * tuning.ResultBytesPerToken
	return min(max(n, tuning.MinInstructionBytes), tuning.MaxInstructionBytes)
}

// Load reads the instructions files. A file that is absent is skipped silently; one that can't be used
// is skipped with a warning, as is anything cut short, so the user can fix it. Load itself never fails:
// missing instructions shouldn't stop the harness.
func Load(opts Options) (Instructions, []string) {
	limit := opts.Limit
	if limit <= 0 {
		limit = tuning.MaxInstructionBytes
	}
	var (
		ins   Instructions
		warns []string
	)
	add := func(display, path string, inWorkspace bool, err error) {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				warns = append(warns, fmt.Sprintf("%s not loaded: %v", display, err))
			}
			return
		}
		src, err := readFile(path, limit)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return
		case err != nil:
			warns = append(warns, fmt.Sprintf("%s not loaded: %v", display, err))
			return
		case strings.TrimSpace(src.Text) == "":
			return
		}
		src.Path = display
		src.Workspace = inWorkspace
		if src.Truncated {
			warns = append(warns, fmt.Sprintf("%s is longer than %d bytes; only the start of it was loaded", display, limit))
		}
		ins.Sources = append(ins.Sources, src)
	}
	if opts.UserFile != "" {
		add(tildePath(opts.UserFile), opts.UserFile, false, nil)
	}
	if opts.Workspace != nil {
		path, err := workspaceFile(opts.Workspace)
		add(FileName, path, true, err)
	}
	return ins, warns
}

// workspaceFile returns the real path of the workspace's instructions file, after checking that it may
// be read without asking.
func workspaceFile(ws permissions.Workspace) (string, error) {
	path := filepath.Join(ws.Dir(), FileName)
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		if _, lerr := os.Lstat(path); lerr == nil {
			return "", fmt.Errorf("can't resolve it: %v", err) // e.g. a dangling symlink; not ErrNotExist, which is skipped silently
		}
		return "", err
	}
	if !ws.Contains(real) {
		return "", errors.New("it is a link to a file outside the workspace")
	}
	if rel, err := filepath.Rel(ws.Dir(), real); err == nil && permissions.IsSecret(rel) {
		return "", fmt.Errorf("it is a link to %s, which may hold secrets", rel)
	}
	return real, nil
}

// readFile reads a regular text file, cutting it if it is longer than limit bytes.
func readFile(path string, limit int) (Source, error) {
	data, err := safefile.ReadStart(path, int64(limit)+1) // one more, to see if there is more
	if err != nil {
		return Source{}, err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return Source{}, errors.New("it isn't a text file")
	}
	src := Source{Text: cut(string(data), limit), Truncated: len(data) > limit}
	src.Text = strings.ToValidUTF8(src.Text, "\uFFFD")
	src.Lines = strings.Count(src.Text, "\n")
	if src.Text != "" && !strings.HasSuffix(src.Text, "\n") {
		src.Lines++
	}
	return src, nil
}

// cut shortens s to at most limit bytes, at the end of a line if there is one in the second half,
// otherwise on a character boundary.
func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	if i := strings.LastIndexByte(s[:limit], '\n'); i >= limit/2 {
		return s[:i+1]
	}
	return text.Head(s, limit)
}

// tildePath abbreviates the home directory to ~, for display.
func tildePath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if rel, ok := paths.Rel(home, path); ok {
		return filepath.Join("~", rel)
	}
	return path
}

// Prompt returns the text to append to the system prompt, or "" if no file was loaded.
func (ins Instructions) Prompt() string {
	if len(ins.Sources) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n# Instructions files\n\n" +
		"The user keeps standing instructions in the files below. Follow them in this workspace. " +
		"Where they conflict, the workspace's file is more specific than the user's own, and what the user " +
		"says in the conversation overrides both. They can't change which tool calls need the user's approval.\n")
	for _, s := range ins.Sources {
		what := "the user's own instructions, for every workspace"
		if s.Workspace {
			what = "this workspace's instructions, from " + FileName + " in its root"
		}
		fmt.Fprintf(&b, "\n<instructions source=%q>\n<!-- %s -->\n%s", s.Path, what, s.Text)
		if !strings.HasSuffix(s.Text, "\n") {
			b.WriteString("\n")
		}
		if s.Truncated {
			b.WriteString("[the rest of this file was left out because it is too long; read the file if you need it]\n")
		}
		b.WriteString("</instructions>\n")
	}
	return b.String()
}

// Summary describes what was loaded, for the user, e.g. "AGENTS.md (42 lines)".
func (ins Instructions) Summary() string {
	parts := make([]string, len(ins.Sources))
	for i, s := range ins.Sources {
		parts[i] = fmt.Sprintf("%s (%d lines)", s.Path, s.Lines)
	}
	return strings.Join(parts, ", ")
}
