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
	"unicode/utf8"

	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/tuning"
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

// lineRange is a span of 1-based line numbers, both ends included.
type lineRange struct{ from, to int }

// seenView is what one tool call showed the model of a file, in the line numbers of the file's current
// contents.
type seenView struct {
	call  string // the tool call's ID (see WithCallID); empty if unknown
	lines []lineRange
}

// seenFile is what the model has seen of a file: the hash of the contents it read, and which lines of
// those contents each tool call showed it. Views are kept apart so the lines a call showed can be
// forgotten when its output is removed from the conversation (see ForgetCalls).
type seenFile struct {
	hash  [sha256.Size]byte
	views []seenView
}

// lines returns every line any view shows.
func (f *seenFile) lines() []lineRange {
	var out []lineRange
	for _, v := range f.views {
		for _, l := range v.lines {
			out = addRange(out, l.from, l.to)
		}
	}
	return out
}

// seenFiles maps a resolved path to what the model has seen of it.
type seenFiles struct {
	mu    sync.Mutex
	files map[string]*seenFile
}

// callIDKey is the context key for the ID of the tool call being run.
type callIDKey struct{}

// WithCallID returns a context for running the tool call with the given ID, so the tool can record
// what that call showed the model.
func WithCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callIDKey{}, id)
}

// CallID returns the ID of the tool call being run, as set by WithCallID, or "" if unknown.
func CallID(ctx context.Context) string {
	id, _ := ctx.Value(callIDKey{}).(string)
	return id
}

// markSeen records that tool call call showed the model lines from-to of path, whose contents are
// data. What it saw of a different version of the file is forgotten. from > to records only the
// contents.
func (r *Root) markSeen(path string, data []byte, call string, from, to int) {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	h := sha256.Sum256(data)
	f := r.seen.files[path]
	if f == nil || f.hash != h {
		f = &seenFile{hash: h}
		r.seen.files[path] = f
	}
	f.views = append(f.views, seenView{call: call, lines: addRange(nil, from, to)})
}

// markEdited records that path was changed by edits (spans, in the old contents' line numbers) to
// data, by tool call call, which showed the model the lines shown (in the new line numbers). Lines
// other calls showed move to their new numbers; lines the edits replaced drop out of those views,
// since the model saw them only as they were.
func (r *Root) markEdited(path string, data []byte, spans []editSpan, call string, shown []lineRange) {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	f := &seenFile{hash: sha256.Sum256(data)}
	if old := r.seen.files[path]; old != nil {
		for _, v := range old.views {
			if lines := shiftSeen(v.lines, spans); len(lines) > 0 {
				f.views = append(f.views, seenView{call: v.call, lines: lines})
			}
		}
	}
	f.views = append(f.views, seenView{call: call, lines: shown})
	r.seen.files[path] = f
}

// markWritten records that tool call call wrote data to path. The model wrote every line, so it knows
// them all.
func (r *Root) markWritten(path string, data []byte, call string) {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	r.seen.files[path] = &seenFile{
		hash:  sha256.Sum256(data),
		views: []seenView{{call: call, lines: addRange(nil, 1, len(splitLines(string(data))))}},
	}
}

// seenLines returns the lines of path the model has seen.
func (r *Root) seenLines(path string) []lineRange {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	if f := r.seen.files[path]; f != nil {
		return f.lines()
	}
	return nil
}

// ForgetSeen forgets every file the model has read, e.g. when a new conversation starts.
func (r *Root) ForgetSeen() {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	r.seen.files = make(map[string]*seenFile)
}

// ForgetCalls forgets what the given tool calls showed the model, for when their output is removed
// from the conversation. A file of which nothing is left counts as not read.
func (r *Root) ForgetCalls(ids []string) {
	if len(ids) == 0 {
		return
	}
	forget := make(map[string]bool, len(ids))
	for _, id := range ids {
		forget[id] = true
	}
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	for path, f := range r.seen.files {
		kept := f.views[:0]
		for _, v := range f.views {
			if !forget[v.call] {
				kept = append(kept, v)
			}
		}
		f.views = kept
		if len(kept) == 0 {
			delete(r.seen.files, path)
		}
	}
}

// checkFresh returns an error unless the model has read path this session and its current contents are
// what it saw. This stops edits based on a stale or imagined view of the file.
func (r *Root) checkFresh(path string, current []byte) error {
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	f := r.seen.files[path]
	if f == nil {
		return fmt.Errorf("%s has not been read this session (or what was read has been removed from the "+
			"conversation to save room); call read_file on it before modifying it", path)
	}
	if f.hash != sha256.Sum256(current) {
		return fmt.Errorf("%s changed since it was last read; call read_file again before modifying it", path)
	}
	return nil
}

// checkSeen returns an error unless the model has been shown every line from-to of path. A large file
// is read in parts, and an edit must not touch lines the model never saw.
func (r *Root) checkSeen(path string, from, to int) error {
	if from > to {
		return nil
	}
	for _, l := range r.seenLines(path) {
		if l.from <= from && to <= l.to {
			return nil
		}
	}
	return fmt.Errorf("lines %d-%d of %s have not all been read; call read_file with offset=%d and limit=%d before modifying them",
		from, to, path, from, to-from+1)
}

// addRange adds from-to to a sorted list of ranges, merging it with ranges it overlaps or touches.
func addRange(ranges []lineRange, from, to int) []lineRange {
	if from > to {
		return ranges
	}
	n := lineRange{from, to}
	out := make([]lineRange, 0, len(ranges)+1)
	for _, r := range ranges {
		if r.to+1 < n.from || n.to+1 < r.from {
			out = append(out, r) // disjoint
			continue
		}
		n.from, n.to = min(n.from, r.from), max(n.to, r.to)
	}
	out = append(out, n)
	sort.Slice(out, func(i, j int) bool { return out[i].from < out[j].from })
	return out
}

// editSpan is one replacement made by an edit: it covered lines from-to of the old contents and
// changed the file's line count by delta. An edit's spans are in order.
type editSpan struct{ from, to, delta int }

// shiftSeen maps line ranges of a file's old contents onto its contents after edits: lines before or
// after a span keep their text and move by the deltas of the spans before them, and lines a span
// replaced are dropped.
func shiftSeen(ranges []lineRange, spans []editSpan) []lineRange {
	var out []lineRange
	for _, r := range ranges {
		cur, shift := r.from, 0 // cur: the first line of r not yet mapped
		for _, s := range spans {
			if s.from > r.to {
				break // this and later spans come after the range
			}
			if s.to >= cur {
				if s.from > cur {
					out = addRange(out, cur+shift, s.from-1+shift) // the unchanged lines before s
				}
				cur = s.to + 1
			}
			shift += s.delta
		}
		if cur <= r.to {
			out = addRange(out, cur+shift, r.to+shift)
		}
	}
	return out
}

// splitLines splits text into lines. A final newline ends the last line rather than starting another.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// render numbers lines of text starting at line from, up to limit lines (0: no limit), stopping
// before the result would exceed budget bytes. It returns the result and the lines shown, from-to;
// to < from if no whole line could be shown. When the result isn't the whole file it says which lines
// it holds and how to read on.
func render(text string, from, limit, budget int) (out string, shownFrom, shownTo int) {
	lines := splitLines(text)
	n := len(lines)
	if n == 0 {
		return "(empty file)", 1, 0
	}
	end := n
	if limit > 0 && from+limit-1 < n {
		end = from + limit - 1
	}
	var b strings.Builder
	last := from - 1
	for i := from; i <= end; i++ {
		line := fmt.Sprintf("%d: %s\n", i, lines[i-1])
		if b.Len()+len(line) > budget {
			if i == from {
				// A single line longer than the budget (e.g. minified code): show its start only.
				cut := budget
				for cut > 0 && !utf8.RuneStart(line[cut]) {
					cut--
				}
				return fmt.Sprintf("%s\n\n[line %d is %d bytes and only its start is shown; it can't be edited with "+
					"find_replace_in_file or overwritten with create_file]", line[:cut], i, len(lines[i-1])), from, from - 1
			}
			break
		}
		b.WriteString(line)
		last = i
	}
	out = strings.TrimSuffix(b.String(), "\n")
	if from > 1 || last < n {
		out += fmt.Sprintf("\n\n[showing lines %d-%d of %d", from, last, n)
		if last < n {
			out += fmt.Sprintf("; call read_file with offset=%d to read on", last+1)
		}
		out += "]"
	}
	return out, from, last
}

// renderEdits shows the lines of the edited text around each change, numbered, within budget bytes.
// spans are the changes as replaceText reports them, in the old text's line numbers. It returns the
// result and the lines it shows.
func renderEdits(text string, spans []editSpan, budget int) (string, []lineRange) {
	lines := splitLines(text)
	n := len(lines)
	if n == 0 {
		return "(the file is now empty)", nil
	}
	// Map each change to the new text, widened by the context and merged where they meet.
	var windows []lineRange
	shift := 0
	for _, sp := range spans {
		from := sp.from + shift
		to := max(sp.to+shift+sp.delta, from) // a deletion leaves no lines; show where it was
		shift += sp.delta
		windows = addRange(windows, max(1, from-tuning.EditContext), min(n, to+tuning.EditContext))
	}

	var b strings.Builder
	var shown []lineRange
	for wi, w := range windows {
		if wi > 0 {
			b.WriteString("...\n")
		}
		for i := w.from; i <= w.to; i++ {
			line := fmt.Sprintf("%d: %s\n", i, lines[i-1])
			if b.Len()+len(line) > budget {
				fmt.Fprintf(&b, "\n[the rest of the changes, from line %d, aren't shown; call read_file with offset=%d to see them]",
					i, i)
				return b.String(), shown
			}
			b.WriteString(line)
			shown = addRange(shown, i, i)
		}
	}
	return strings.TrimSuffix(b.String(), "\n"), shown
}

// maxFileBytes is the largest file the model can read or edit. A read holds the whole file in memory, since
// edits are checked against all of its contents.
const maxFileBytes = 10 << 20

// readFile reads a file for the model to see or edit.
func readFile(path string) ([]byte, error) {
	data, err := readRegular(path, maxFileBytes)
	if errors.Is(err, errTooLarge) {
		return nil, fmt.Errorf("it is over %d MB, the most the file tools can handle; search it with grep, or take the "+
			"part you need with a command such as sed -n or tail if you have the bash tool", maxFileBytes>>20)
	}
	return data, err
}

// Read File Tool

type ReadFile struct{ Root *Root }

func (ReadFile) Name() string {
	return "read_file"
}

func (ReadFile) Description() string {
	return "Read a text file. Returns its lines prefixed with 1-based line numbers. A large file is returned in " +
		"parts: the result then says which lines it shows and the offset to read on from. Only lines that have " +
		"been read can be edited."
}

func (ReadFile) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "The path to the file to read, relative to the workspace root."
			},
			"offset": {
				"type": "integer",
				"description": "The 1-based line number to start reading at. Defaults to 1."
			},
			"limit": {
				"type": "integer",
				"description": "The most lines to return. Defaults to as many as fit."
			}
		},
		"required": ["path"]
	}`)
}

func (rf ReadFile) Prepare(input json.RawMessage) (Call, error) {
	var params struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(input, &params); err != nil {
		return nil, fmt.Errorf("failed to unmarshal input: %w", err)
	}
	if params.Offset < 0 || params.Limit < 0 {
		return nil, errors.New("offset and limit must not be negative")
	}
	from := max(params.Offset, 1)
	resolvedPath, err := rf.Root.ResolvePath(params.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}
	return NewCall(func(ctx context.Context) (string, error) {
		data, err := readFile(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("failed to read file: %w", err)
		}
		if n := len(splitLines(string(data))); from > max(n, 1) {
			return "", fmt.Errorf("offset %d is past the end of the file, which has %d lines", from, n)
		}
		out, shownFrom, shownTo := render(string(data), from, params.Limit, rf.Root.budget())
		rf.Root.markSeen(resolvedPath, data, CallID(ctx), shownFrom, shownTo)
		return out, nil
	}, permissions.Access{Op: permissions.OpRead, Path: resolvedPath}), nil
}

// List Directory Tool

type ListDir struct{ Root *Root }

func (ListDir) Name() string {
	return "list_dir"
}

func (ListDir) Description() string {
	return "List the contents of a directory. Returns one name per line, sorted, with a / after the names of " +
		"directories. Hidden entries, whose names start with a dot, are counted but not listed."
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
		hidden := 0
		for _, entry := range entries {
			switch {
			case strings.HasPrefix(entry.Name(), "."):
				hidden++
			case entry.IsDir():
				names = append(names, entry.Name()+"/")
			default:
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		return renderNames(names, hidden, ld.Root.budget()), nil
	}, permissions.Access{Op: permissions.OpRead, Path: resolvedPath}), nil
}

// renderNames lists names, one per line, within budget bytes, and says what it leaves out: the names that
// don't fit, and the hidden entries.
func renderNames(names []string, hidden, budget int) string {
	entries := "entries"
	if hidden == 1 {
		entries = "entry"
	}
	switch {
	case len(names) == 0 && hidden == 0:
		return "(empty directory)"
	case len(names) == 0:
		return fmt.Sprintf("(nothing but %d hidden %s, with a name starting with a dot)", hidden, entries)
	}
	shown, size := 0, 0
	for shown < len(names) && size+len(names[shown])+1 <= budget {
		size += len(names[shown]) + 1
		shown++
	}
	out := strings.Join(names[:shown], "\n")
	if shown < len(names) {
		out += fmt.Sprintf("\n\n[showing the first %d of %d entries; to see the others, use ls with a pattern if you "+
			"have the bash tool]", shown, len(names))
	}
	if hidden > 0 {
		out += fmt.Sprintf("\n\n[%d hidden %s not listed]", hidden, entries)
	}
	return out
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
		"true. Include enough surrounding lines to make the match unique. Only lines that have been read can be " +
		"changed. Returns the changed lines and a few lines around them, prefixed with their 1-based line numbers " +
		"in the edited file, so there's no need to read the file again."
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
		data, err := readFile(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("failed to read file: %w", err)
		}
		if err := fr.Root.checkFresh(resolvedPath, data); err != nil {
			return "", err
		}
		newData, spans, err := replaceText(string(data), params.OldText, params.NewText, params.ReplaceAll)
		if err != nil {
			return "", err
		}
		for _, sp := range spans {
			if err := fr.Root.checkSeen(resolvedPath, sp.from, sp.to); err != nil {
				return "", fmt.Errorf("no changes were made: %w", err)
			}
		}
		if err := writeAtomic(resolvedPath, []byte(newData)); err != nil {
			return "", fmt.Errorf("failed to write file: %w", err)
		}
		// Unchanged lines the model saw before are still known to it, at their new positions, and so are
		// the lines shown around the changes.
		snippet, shown := renderEdits(newData, spans, fr.Root.budget())
		fr.Root.markEdited(resolvedPath, []byte(newData), spans, CallID(ctx), shown)
		changes := "1 change"
		if len(spans) > 1 {
			changes = fmt.Sprintf("%d changes", len(spans))
		}
		return fmt.Sprintf("Edited %s (%s); it now has %d lines. The changed lines, with up to %d lines around each:\n%s",
			params.Path, changes, len(splitLines(newData)), tuning.EditContext, snippet), nil
	}, permissions.Access{Op: permissions.OpWrite, Path: resolvedPath,
		Preview: previewReplace(params.OldText, params.NewText, params.ReplaceAll)}), nil
}

// replaceText replaces oldText in content. Unless replaceAll is set, oldText must occur exactly once.
// It never guesses: a missing or ambiguous match is an error that tells the model how to correct it.
// It also returns the lines each replacement covered.
func replaceText(content, oldText, newText string, replaceAll bool) (string, []editSpan, error) {
	// Models emit "\n" line endings; adapt to a file that uses CRLF. This changes no meaning.
	if strings.Contains(content, "\r\n") && !strings.Contains(oldText, "\r\n") {
		oldText = strings.ReplaceAll(oldText, "\n", "\r\n")
		newText = strings.ReplaceAll(newText, "\n", "\r\n")
	}

	lines := matchLines(content, oldText)
	switch n := len(lines); {
	case n == 0:
		return "", nil, fmt.Errorf("old_text was not found in the file; no changes were made. %s", nearMatch(content, oldText))
	case n > 1 && !replaceAll:
		return "", nil, fmt.Errorf("old_text occurs %d times (starting at lines %s); no changes were made. "+
			"Include more surrounding context to make it unique, or set replace_all to true",
			n, joinInts(lines))
	}

	oldNL, newNL := strings.Count(oldText, "\n"), strings.Count(newText, "\n")
	extent := oldNL // how many lines after its first old_text reaches into
	if strings.HasSuffix(oldText, "\n") {
		extent-- // a final newline ends old_text's last line; the next line is untouched
	}
	spans := make([]editSpan, len(lines))
	for i, l := range lines {
		spans[i] = editSpan{from: l, to: l + extent, delta: newNL - oldNL}
	}
	return strings.ReplaceAll(content, oldText, newText), spans, nil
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

// matchLines returns the 1-based line numbers where non-overlapping occurrences of sub begin: the
// occurrences strings.ReplaceAll replaces.
func matchLines(content, sub string) []int {
	var lines []int
	offset, line := 0, 1
	for {
		i := strings.Index(content[offset:], sub)
		if i < 0 {
			return lines
		}
		pos := offset + i
		line += strings.Count(content[offset:pos], "\n")
		lines = append(lines, line)
		line += strings.Count(sub, "\n")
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

// writeAtomic replaces path's contents with data, keeping an existing file's permission bits. The data
// goes to a temporary file in the same directory that is then renamed over path, so a crash or a full
// disk never leaves the file half-written.
func writeAtomic(path string, data []byte) (err error) {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".harnisch-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	// Make the rename itself durable. Not every filesystem can sync a directory, so errors are ignored.
	if d, derr := os.Open(dir); derr == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// grep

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
			data, err := readRegular(file, limit)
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
	cut := maxGrepLineBytes
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut] + " [...]"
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
		"existing file it must have been read with read_file first; prefer find_replace_in_file for edits. Returns " +
		"the number of lines written."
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
		// Overwriting is an edit of every line, so the model must have seen the whole file as it is now.
		existing, err := readFile(resolvedPath)
		overwrite := err == nil
		switch {
		case overwrite:
			if err := cf.Root.checkFresh(resolvedPath, existing); err != nil {
				return "", fmt.Errorf("file already exists: %w", err)
			}
			if err := cf.Root.checkSeen(resolvedPath, 1, len(splitLines(string(existing)))); err != nil {
				return "", fmt.Errorf("file already exists, and overwriting it replaces every line: %w", err)
			}
		case !errors.Is(err, fs.ErrNotExist):
			return "", fmt.Errorf("failed to check existing file: %w", err)
		}
		if err := writeAtomic(resolvedPath, []byte(params.Contents)); err != nil {
			return "", fmt.Errorf("failed to write file: %w", err)
		}
		cf.Root.markWritten(resolvedPath, []byte(params.Contents), CallID(ctx))
		verb := "Created"
		if overwrite {
			verb = "Overwrote"
		}
		return fmt.Sprintf("%s %s (%d lines).", verb, params.Path, len(splitLines(params.Contents))), nil
	}, permissions.Access{Op: permissions.OpWrite, Path: resolvedPath,
		Preview: cf.Root.previewWrite(resolvedPath, params.Contents)}), nil
}
