package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/mogar/harnisch/internal/permissions"
)

// ListDir is the list_dir tool.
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
