package tool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// writeFile creates a file in the workspace and returns its absolute path.
func writeFile(t *testing.T, root *Root, name, contents string) string {
	t.Helper()
	path := filepath.Join(root.Dir(), name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readTool(t *testing.T, root *Root, name string) {
	t.Helper()
	if _, err := runTool(t, ReadFile{Root: root}, mustJSON(t, map[string]any{"path": name})); err != nil {
		t.Fatalf("read_file %s: %v", name, err)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func contents(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFindReplace(t *testing.T) {
	const original = "func a() {\n\treturn 1\n}\n\nfunc b() {\n\treturn 1\n}\n"
	tests := []struct {
		name       string
		file       string // defaults to original
		input      map[string]any
		want       string // expected file contents on success
		wantErr    []string
		skipRead   bool
		modifyFile bool // change the file after reading it
	}{
		{
			name:  "unique match",
			input: map[string]any{"old_text": "func a() {\n\treturn 1", "new_text": "func a() {\n\treturn 2"},
			want:  "func a() {\n\treturn 2\n}\n\nfunc b() {\n\treturn 1\n}\n",
		},
		{
			name:    "ambiguous match is rejected",
			input:   map[string]any{"old_text": "return 1", "new_text": "return 2"},
			wantErr: []string{"occurs 2 times", "lines 2, 6", "replace_all"},
		},
		{
			name:  "replace_all",
			input: map[string]any{"old_text": "return 1", "new_text": "return 2", "replace_all": true},
			want:  "func a() {\n\treturn 2\n}\n\nfunc b() {\n\treturn 2\n}\n",
		},
		{
			name:    "no match quotes whitespace near-match",
			input:   map[string]any{"old_text": "    return 1\n}", "new_text": "x"},
			wantErr: []string{"not found", `line 2: "\treturn 1"`, `line 6: "\treturn 1"`},
		},
		{
			name:    "no match at all",
			input:   map[string]any{"old_text": "nonexistent", "new_text": "x"},
			wantErr: []string{"not found", "re-read the file"},
		},
		{
			name:  "CRLF file with LF old_text",
			file:  "a\r\nb\r\nc\r\n",
			input: map[string]any{"old_text": "a\nb", "new_text": "a\nB"},
			want:  "a\r\nB\r\nc\r\n",
		},
		{
			name:     "unread file is rejected",
			input:    map[string]any{"old_text": "func a", "new_text": "func z"},
			skipRead: true,
			wantErr:  []string{"has not been read"},
		},
		{
			name:       "file changed since read is rejected",
			input:      map[string]any{"old_text": "func a", "new_text": "func z"},
			modifyFile: true,
			wantErr:    []string{"changed since it was last read"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, _ := newWorkspace(t)
			file := tt.file
			if file == "" {
				file = original
			}
			path := writeFile(t, root, "f.go", file)
			if !tt.skipRead {
				readTool(t, root, "f.go")
			}
			if tt.modifyFile {
				file += "// edited elsewhere\n"
				writeFile(t, root, "f.go", file)
			}

			tt.input["path"] = "f.go"
			_, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, tt.input))

			if tt.wantErr != nil {
				if err == nil {
					t.Fatalf("want error, got success; file now %q", contents(t, path))
				}
				for _, w := range tt.wantErr {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("error %q missing %q", err, w)
					}
				}
				if got := contents(t, path); got != file {
					t.Errorf("file modified despite error: %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := contents(t, path); got != tt.want {
				t.Errorf("file = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFindReplaceRejectsBadInput(t *testing.T) {
	root, _ := newWorkspace(t)
	for _, input := range []map[string]any{
		{"path": "f.go", "old_text": "", "new_text": "x"},
		{"path": "f.go", "old_text": "same", "new_text": "same"},
	} {
		if _, err := (FindReplaceInFile{Root: root}).Prepare(mustJSON(t, input)); err == nil {
			t.Errorf("Prepare(%v) succeeded, want error", input)
		}
	}
}

// A successful edit updates the recorded contents, so consecutive edits don't need a re-read.
func TestFindReplaceConsecutiveEdits(t *testing.T) {
	root, _ := newWorkspace(t)
	path := writeFile(t, root, "f.txt", "one two three\n")
	readTool(t, root, "f.txt")
	fr := FindReplaceInFile{Root: root}
	for _, step := range [][2]string{{"one", "1"}, {"two", "2"}} {
		in := mustJSON(t, map[string]any{"path": "f.txt", "old_text": step[0], "new_text": step[1]})
		if _, err := runTool(t, fr, in); err != nil {
			t.Fatalf("edit %v: %v", step, err)
		}
	}
	if got := contents(t, path); got != "1 2 three\n" {
		t.Errorf("file = %q", got)
	}
}

func TestFindReplacePreservesMode(t *testing.T) {
	root, _ := newWorkspace(t)
	path := writeFile(t, root, "run.sh", "echo hi\n")
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	readTool(t, root, "run.sh")
	in := mustJSON(t, map[string]any{"path": "run.sh", "old_text": "hi", "new_text": "bye"})
	if _, err := runTool(t, FindReplaceInFile{Root: root}, in); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0755 {
		t.Errorf("mode = %v, want 0755", info.Mode().Perm())
	}
}

func TestCreateFileOverwriteRequiresRead(t *testing.T) {
	root, _ := newWorkspace(t)
	path := writeFile(t, root, "f.txt", "original\n")
	cf := CreateFile{Root: root}
	in := mustJSON(t, map[string]any{"path": "f.txt", "contents": "replaced\n"})

	if _, err := runTool(t, cf, in); err == nil || !strings.Contains(err.Error(), "has not been read") {
		t.Fatalf("overwrite of unread file: err = %v", err)
	}
	if got := contents(t, path); got != "original\n" {
		t.Fatalf("file modified: %q", got)
	}

	readTool(t, root, "f.txt")
	if _, err := runTool(t, cf, in); err != nil {
		t.Fatalf("overwrite after read: %v", err)
	}
	if got := contents(t, path); got != "replaced\n" {
		t.Errorf("file = %q", got)
	}
}

func TestGrepSkipsHiddenAndBinary(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "src/main.go", "needle\n")
	writeFile(t, root, ".git/objects/abc", "needle\n")
	writeFile(t, root, ".hidden.txt", "needle\n")
	writeFile(t, root, "bin/agent", "needle\x00\x01\x02")
	writeFile(t, root, "crlf.txt", "needle\r\n")

	out, err := runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"needle"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{".git", ".hidden", "bin/agent", "\r"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("grep output contains %q:\n%s", unwanted, out)
		}
	}
	for _, want := range []string{"src/main.go:1: needle", "crlf.txt:1: needle"} {
		if !strings.Contains(out, want) {
			t.Errorf("grep output missing %q:\n%s", want, out)
		}
	}

	// Searching inside a hidden directory explicitly still works.
	out, err = runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"needle","path":".git"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "objects/abc:1:") {
		t.Errorf("explicit hidden-dir search missed the match:\n%s", out)
	}
}

func TestGrepSkipsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	root, _ := newWorkspace(t)
	writeFile(t, root, "ok.txt", "needle\n")
	locked := writeFile(t, root, "locked/secret.txt", "needle\n")
	lockedFile := writeFile(t, root, "nope.txt", "needle\n")
	for _, p := range []string{filepath.Dir(locked), lockedFile} {
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0755) })
	}

	out, err := runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"needle"}`))
	if err != nil {
		t.Fatalf("grep aborted on unreadable entries: %v", err)
	}
	if !strings.Contains(out, "ok.txt:1:") {
		t.Errorf("grep output missing ok.txt:\n%s", out)
	}
}

func TestTruncateRuneBoundary(t *testing.T) {
	// Put a 3-byte rune across the cut point.
	s := strings.Repeat("a", MaxResultBytes-1) + "€" + "tail"
	got := Truncate(s, 0)
	body := got[:strings.Index(got, "\n\n[truncated")]
	if !utf8.ValidString(body) {
		t.Fatalf("truncated output is not valid UTF-8")
	}
	if len(body) != MaxResultBytes-1 {
		t.Errorf("kept %d bytes, want %d", len(body), MaxResultBytes-1)
	}

	exact := strings.Repeat("a", MaxResultBytes)
	if Truncate(exact, 0) != exact {
		t.Errorf("result of exactly MaxResultBytes was truncated")
	}
}
