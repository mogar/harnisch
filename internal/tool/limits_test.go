package tool

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/tuning"
)

// readAll reads path in as many parts as it takes, following each part's note on where to read on.
func readAll(t *testing.T, root *Root, path string) {
	t.Helper()
	for off := 1; ; {
		out := read(t, root, map[string]any{"path": path, "offset": off})
		_, rest, ok := strings.Cut(out, "call read_file with offset=")
		if !ok {
			return
		}
		if _, err := fmt.Sscanf(rest, "%d", &off); err != nil {
			t.Fatalf("can't parse the offset to read on from: %q", rest)
		}
	}
}

func TestResultLimit(t *testing.T) {
	for _, tc := range []struct{ window, want int }{
		{0, MaxResultBytes},           // unknown
		{24576, 2457 * 4},             // a tenth of the window, at 4 bytes per token
		{1000, tuning.MinResultBytes}, // never below the floor
		{1_000_000, MaxResultBytes},   // nor above the cap
	} {
		if got := ResultLimit(tc.window); got != tc.want {
			t.Errorf("ResultLimit(%d) = %d, want %d", tc.window, got, tc.want)
		}
	}
}

func TestToolsStayWithinTheRootLimit(t *testing.T) {
	root, _ := newWorkspace(t)
	root.SetResultLimit(4096)
	writeFile(t, root, "big.txt", bigLines(1000))

	out := read(t, root, map[string]any{"path": "big.txt"})
	if len(out) > 4096 || !strings.Contains(out, "offset=") {
		t.Errorf("read_file returned %d bytes, want at most 4096 and a note on reading on", len(out))
	}
	out, err := runTool(t, Grep{Root: root}, mustJSON(t, map[string]any{"pattern": "line"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 4096 {
		t.Errorf("grep returned %d bytes", len(out))
	}
}

func TestEditShowsOnlyTheChanges(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "f.txt", strings.Replace(strings.Replace(numbered(100), "line 20\n", "TODO\n", 1), "line 80\n", "TODO\n", 1))
	read(t, root, map[string]any{"path": "f.txt"})

	out, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{
		"path": "f.txt", "old_text": "TODO\n", "new_text": "done\nreally\n", "replace_all": true}))
	if err != nil {
		t.Fatal(err)
	}
	// The second change is one line further down after the first added a line.
	for _, want := range []string{"2 changes", "now has 102 lines", "\n15: line 15\n", "20: done\n21: really\n22: line 21\n", "26: line 25\n...\n76: line 75\n",
		"81: done\n82: really\n", "87: line 85"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"14: ", "27: ", "50: ", "88: "} {
		if strings.Contains(out, "\n"+unwanted) {
			t.Errorf("unexpected line %q in:\n%s", unwanted, out)
		}
	}

	// Deleting lines shows where they were (line numbers are one more than the text's, from the first edit).
	out, err = runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{
		"path": "f.txt", "old_text": "line 50\nline 51\n", "new_text": ""}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "\n46: line 45\n") || !strings.Contains(out, "50: line 49\n51: line 52\n") ||
		!strings.HasSuffix(out, "\n56: line 57") {
		t.Errorf("deletion:\n%s", out)
	}
}

func TestEditContextBecomesEditable(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "f.txt", numbered(30))
	read(t, root, map[string]any{"path": "f.txt", "limit": 10})
	edit := func(old, new string) error {
		_, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{"path": "f.txt", "old_text": old, "new_text": new}))
		return err
	}
	if err := edit("line 20\n", "twenty\n"); err == nil {
		t.Fatal("edit of an unread line succeeded")
	}
	// Editing line 10 shows lines 5-15, so line 14 can be edited without reading it.
	if err := edit("line 10\n", "ten\n"); err != nil {
		t.Fatal(err)
	}
	if err := edit("line 14\n", "fourteen\n"); err != nil {
		t.Errorf("edit of a line shown around the last change: %v", err)
	}
	if err := edit("line 20\n", "twenty\n"); err == nil {
		t.Error("edit of an unread line succeeded")
	}
}

func TestEditResultStaysWithinTheLimit(t *testing.T) {
	root, _ := newWorkspace(t)
	root.SetResultLimit(4096)
	writeFile(t, root, "big.txt", bigLines(200))
	readAll(t, root, "big.txt")
	out, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{
		"path": "big.txt", "old_text": "xxxx\n", "new_text": "yyyy\n", "replace_all": true}))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 4096 || !strings.Contains(out, "aren't shown") {
		t.Errorf("edit result is %d bytes:\n%s", len(out), out)
	}
}

func TestCreateFileReportsLineCount(t *testing.T) {
	root, _ := newWorkspace(t)
	in := mustJSON(t, map[string]any{"path": "a.txt", "contents": "one\ntwo\nthree\n"})
	if out, err := runTool(t, CreateFile{Root: root}, in); err != nil || out != "Created a.txt (3 lines)." {
		t.Fatalf("create: %q, %v", out, err)
	}
	// The model wrote the file, so it can overwrite it without reading it.
	if out, err := runTool(t, CreateFile{Root: root}, in); err != nil || out != "Overwrote a.txt (3 lines)." {
		t.Fatalf("overwrite: %q, %v", out, err)
	}
}
