package tool

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// numbered returns n lines "line 1" ... "line n", each ending in a newline.
func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

// bigLines returns n lines of about 100 bytes each, so a few hundred overflow one read.
func bigLines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d %s\n", i, strings.Repeat("x", 90))
	}
	return b.String()
}

func read(t *testing.T, root *Root, input map[string]any) string {
	t.Helper()
	out, err := runTool(t, ReadFile{Root: root}, mustJSON(t, input))
	if err != nil {
		t.Fatalf("read_file %v: %v", input, err)
	}
	return out
}

func TestReadFileWhole(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "f.txt", "a\nb\n")
	if got := read(t, root, map[string]any{"path": "f.txt"}); got != "1: a\n2: b" {
		t.Errorf("got %q", got) // no phantom third line for the final newline
	}
	writeFile(t, root, "empty.txt", "")
	if got := read(t, root, map[string]any{"path": "empty.txt"}); got != "(empty file)" {
		t.Errorf("empty: %q", got)
	}
}

func TestReadFileOffsetLimit(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "f.txt", numbered(10))
	got := read(t, root, map[string]any{"path": "f.txt", "offset": 4, "limit": 3})
	want := "4: line 4\n5: line 5\n6: line 6\n\n[showing lines 4-6 of 10; call read_file with offset=7 to read on]"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if _, err := runTool(t, ReadFile{Root: root}, mustJSON(t, map[string]any{"path": "f.txt", "offset": 11})); err == nil {
		t.Error("offset past the end succeeded")
	}
	if _, err := runTool(t, ReadFile{Root: root}, mustJSON(t, map[string]any{"path": "f.txt", "limit": -1})); err == nil {
		t.Error("negative limit succeeded")
	}
}

func TestReadFileLargeIsPaged(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "big.txt", bigLines(1000))
	first := read(t, root, map[string]any{"path": "big.txt"})
	if len(first) > MaxResultBytes {
		t.Fatalf("result is %d bytes", len(first))
	}
	if !strings.Contains(first, "of 1000; call read_file with offset=") {
		t.Fatalf("no paging note: %q", first[len(first)-200:])
	}
	var next int
	fmt.Sscanf(first[strings.LastIndex(first, "offset=")+len("offset="):], "%d", &next)
	second := read(t, root, map[string]any{"path": "big.txt", "offset": next})
	if !strings.HasPrefix(second, fmt.Sprintf("%d: line %d ", next, next)) {
		t.Errorf("second page starts %q", second[:40])
	}
}

func TestReadFileHugeLine(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "min.js", strings.Repeat("é", MaxResultBytes)+"\n")
	got := read(t, root, map[string]any{"path": "min.js"})
	if !strings.Contains(got, "only its start is shown") || len(got) > MaxResultBytes {
		t.Errorf("huge line: %d bytes, %q", len(got), got[len(got)-120:])
	}
	// The line was never fully shown, so it can't be edited.
	_, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{"path": "min.js", "old_text": "éé", "new_text": "e", "replace_all": true}))
	if err == nil || !strings.Contains(err.Error(), "have not all been read") {
		t.Errorf("edit of unseen line: %v", err)
	}
}

func TestEditRequiresSeenLines(t *testing.T) {
	root, _ := newWorkspace(t)
	path := writeFile(t, root, "f.txt", numbered(10))
	read(t, root, map[string]any{"path": "f.txt", "limit": 5})

	edit := func(old, new string) error {
		_, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{"path": "f.txt", "old_text": old, "new_text": new}))
		return err
	}
	if err := edit("line 8\n", "eight\n"); err == nil || !strings.Contains(err.Error(), "offset=8") {
		t.Fatalf("edit of unread line: %v", err)
	}
	if err := edit("line 5\nline 6", "five\nsix"); err == nil {
		t.Fatal("edit reaching past the read lines succeeded")
	}
	if got := contents(t, path); got != numbered(10) {
		t.Fatalf("file changed by rejected edits: %q", got)
	}
	// Inside the lines read, it works; afterwards the unread lines are still unread.
	if err := edit("line 2\n", "two\nand a bit\n"); err != nil {
		t.Fatal(err)
	}
	if err := edit("line 4\n", "four\n"); err != nil {
		t.Fatalf("second edit in seen lines (now shifted): %v", err)
	}
}

func TestEditKeepsSeenLinesOfLargeFile(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "big.txt", bigLines(1000))
	read(t, root, map[string]any{"path": "big.txt", "offset": 900, "limit": 50})

	// Inserting lines before the end of the seen range moves it, and the response shows the edit.
	out, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{
		"path": "big.txt", "old_text": "line 910 ", "new_text": "new A\nnew B\nline 910 "}))
	if err != nil {
		t.Fatal(err)
	}
	// The change covers new lines 910-912 (912 is the rest of the line edited), so 905-917 are shown.
	if !strings.Contains(out, "\n905: line 905 ") || !strings.Contains(out, "910: new A\n911: new B\n912: line 910 ") ||
		!strings.Contains(out, "\n917: line 915 ") || strings.Contains(out, "904: ") || strings.Contains(out, "918: ") {
		t.Errorf("response doesn't show just the edit and its context:\n%s", out)
	}
	// Old line 949 is now line 951, and still counts as read.
	if _, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{
		"path": "big.txt", "old_text": "line 949 ", "new_text": "LINE 949 "})); err != nil {
		t.Errorf("edit of shifted seen line: %v", err)
	}
}

func TestCreateFileOverwriteRequiresWholeFileRead(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "f.txt", numbered(10))
	read(t, root, map[string]any{"path": "f.txt", "limit": 9})
	in := mustJSON(t, map[string]any{"path": "f.txt", "contents": "new\n"})
	if _, err := runTool(t, CreateFile{Root: root}, in); err == nil || !strings.Contains(err.Error(), "every line") {
		t.Fatalf("overwrite of partly read file: %v", err)
	}
	read(t, root, map[string]any{"path": "f.txt", "offset": 10})
	if _, err := runTool(t, CreateFile{Root: root}, in); err != nil {
		t.Fatal(err)
	}
}

func TestWritesLeaveNoTempFiles(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "f.txt", "hello\n")
	readTool(t, root, "f.txt")
	if _, err := runTool(t, FindReplaceInFile{Root: root}, mustJSON(t, map[string]any{"path": "f.txt", "old_text": "hello", "new_text": "bye"})); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(t, CreateFile{Root: root}, mustJSON(t, map[string]any{"path": "g.txt", "contents": "x"})); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root.Dir())
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "f.txt g.txt" {
		t.Errorf("workspace holds %v", names)
	}
	if info, _ := os.Stat(filepath.Join(root.Dir(), "g.txt")); info.Mode().Perm() != 0o644 {
		t.Errorf("new file mode %v", info.Mode().Perm())
	}
}

func TestShiftSeen(t *testing.T) {
	ranges := []lineRange{{1, 10}, {20, 30}}
	spans := []editSpan{{from: 5, to: 5, delta: 2}, {from: 25, to: 26, delta: -1}}
	got := shiftSeen(ranges, spans)
	// Replaced lines 5 and 25-26 drop out; the rest move by the deltas before them.
	want := []lineRange{{1, 4}, {8, 12}, {22, 26}, {28, 31}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := addRange([]lineRange{{1, 3}, {7, 9}}, 4, 6); fmt.Sprint(got) != "[{1 9}]" {
		t.Errorf("adjacent ranges not merged: %v", got)
	}
}
