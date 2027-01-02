package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/mogar/harnisch/internal/permissions"
)

// CreateFile is the create_file tool. It overwrites a file only if the model has read all of it.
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
