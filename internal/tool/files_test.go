package tool

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// within fails the test if f takes long enough that it must be stuck.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s hangs", what)
	}
}

// Opening a pipe waits for a writer, where Ctrl-C can't reach, so no file tool may do it.
func TestPipesAreRefused(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "ok.txt", "needle\n")
	for _, name := range []string{"pipe", ".gitignore"} {
		if err := syscall.Mkfifo(filepath.Join(root.Dir(), name), 0o644); err != nil {
			t.Skipf("no pipes here: %v", err)
		}
	}
	tests := []struct {
		tool  Tool
		input map[string]any
	}{
		{ReadFile{Root: root}, map[string]any{"path": "pipe"}},
		{FindReplaceInFile{Root: root}, map[string]any{"path": "pipe", "old_text": "a", "new_text": "b"}},
		{CreateFile{Root: root}, map[string]any{"path": "pipe", "contents": "x"}},
		{Grep{Root: root}, map[string]any{"path": "pipe", "pattern": "x"}},
		{ListDir{Root: root}, map[string]any{"path": "pipe"}},
	}
	for _, tt := range tests {
		within(t, tt.tool.Name(), func() {
			if out, err := runTool(t, tt.tool, mustJSON(t, tt.input)); err == nil {
				t.Errorf("%s on a pipe = %q, want an error", tt.tool.Name(), out)
			}
		})
	}
	within(t, "a search beside pipes", func() {
		out, err := runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"needle"}`))
		if err != nil || out != "ok.txt:1: needle" {
			t.Errorf("grep = %q, %v", out, err)
		}
	})
}

func TestHugeFilesAreRefused(t *testing.T) {
	root, _ := newWorkspace(t)
	sparse := func(name string, size int64) {
		if err := os.Truncate(writeFile(t, root, name, "needle\n"), size); err != nil {
			t.Fatal(err)
		}
	}
	sparse("max", maxFileBytes)
	sparse("over", maxFileBytes+1)
	sparse("huge", 1<<40)

	if _, err := runTool(t, ReadFile{Root: root}, json.RawMessage(`{"path":"max"}`)); err != nil {
		t.Errorf("a file of exactly the limit: %v", err)
	}
	for _, name := range []string{"over", "huge"} {
		_, err := runTool(t, ReadFile{Root: root}, mustJSON(t, map[string]any{"path": name}))
		if err == nil || !strings.Contains(err.Error(), "over 10 MB") || !strings.Contains(err.Error(), "grep") {
			t.Errorf("reading %s: %v; want the limit and what to do instead", name, err)
		}
	}
	// A search that names the file must not say that nothing matched.
	if out, err := runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"needle","path":"huge"}`)); err == nil {
		t.Errorf("grep of a huge file = %q, want an error", out)
	}
	if out, err := runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"needle"}`)); err != nil || out != "(no matches found)" {
		t.Errorf("grep beside huge files = %q, %v", out, err)
	}
}

// A file too large to read can still be searched by name, with the right line numbers.
func TestGrepSearchesALargeFileByName(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "big.log", strings.Repeat("0123456789abcde\n", maxFileBytes/16+1)+"needle\n")
	out, err := runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"needle","path":"big.log"}`))
	if want := fmt.Sprintf("big.log:%d: needle", maxFileBytes/16+2); err != nil || out != want {
		t.Errorf("grep = %q, %v; want %q", out, err, want)
	}
}

func TestReadFileOfADirectory(t *testing.T) {
	root, _ := newWorkspace(t)
	if _, err := runTool(t, ReadFile{Root: root}, json.RawMessage(`{"path":"."}`)); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("err = %v", err)
	}
}

func TestListDir(t *testing.T) {
	list := func(t *testing.T, root *Root) string {
		t.Helper()
		out, err := runTool(t, ListDir{Root: root}, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Run("hidden entries are counted", func(t *testing.T) {
		root, _ := newWorkspace(t)
		if got := list(t, root); got != "(empty directory)" {
			t.Errorf("empty: %q", got)
		}
		writeFile(t, root, ".env", "x")
		if got := list(t, root); strings.Contains(got, "empty") || !strings.Contains(got, "1 hidden entry") {
			t.Errorf("only a hidden file: %q", got)
		}
		writeFile(t, root, ".git/config", "x")
		writeFile(t, root, "sub/b", "x")
		writeFile(t, root, "a", "x")
		if got := list(t, root); got != "a\nsub/\n\n[2 hidden entries not listed]" {
			t.Errorf("both: %q", got)
		}
	})
	t.Run("a long listing fits and says how much it shows", func(t *testing.T) {
		root, _ := newWorkspace(t)
		root.SetResultLimit(4096)
		const n = 1000
		for i := range n {
			writeFile(t, root, fmt.Sprintf("a-file-with-a-name-%04d", i), "")
		}
		writeFile(t, root, ".hidden", "")
		got := list(t, root)
		if Truncate(got, root.ResultLimit()) != got {
			t.Errorf("%d bytes, which would be cut again", len(got))
		}
		names, notes, _ := strings.Cut(got, "\n\n")
		shown := strings.Split(names, "\n")
		if last := shown[len(shown)-1]; last != fmt.Sprintf("a-file-with-a-name-%04d", len(shown)-1) {
			t.Errorf("the last name is cut: %q", last)
		}
		if !strings.Contains(notes, fmt.Sprintf("first %d of %d entries", len(shown), n)) || !strings.Contains(notes, "1 hidden entry") {
			t.Errorf("notes = %q", notes)
		}
	})
}
