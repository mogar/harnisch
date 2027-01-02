package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/text"
)

// ReadFile is the read_file tool. It records the lines it shows, since only those can be edited.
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

// render numbers lines of contents starting at line from, up to limit lines (0: no limit), stopping
// before the result would exceed budget bytes. It returns the result and the lines shown, from-to;
// to < from if no whole line could be shown. When the result isn't the whole file it says which lines
// it holds and how to read on.
func render(contents string, from, limit, budget int) (out string, shownFrom, shownTo int) {
	lines := splitLines(contents)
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
				return fmt.Sprintf("%s\n\n[line %d is %d bytes and only its start is shown; it can't be edited with "+
					"find_replace_in_file or overwritten with create_file]", text.Head(line, budget), i, len(lines[i-1])), from, from - 1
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
