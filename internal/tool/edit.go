package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/tuning"
)

// FindReplaceInFile is the find_replace_in_file tool. It changes only lines the model has read, in a file that
// hasn't changed since.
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
