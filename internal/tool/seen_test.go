package tool

import (
	"context"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/tuning"
)

// runAs runs a tool call as the call with the given ID.
func runAs(t *testing.T, id string, tl Tool, input map[string]any) (string, error) {
	t.Helper()
	call, err := tl.Prepare(mustJSON(t, input))
	if err != nil {
		return "", err
	}
	return call.Run(WithCallID(context.Background(), id))
}

func TestForgetCallsForgetsWhatTheyShowed(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "f.txt", numbered(30))
	edit := func(id, old, new string) error {
		_, err := runAs(t, id, FindReplaceInFile{Root: root}, map[string]any{"path": "f.txt", "old_text": old, "new_text": new})
		return err
	}
	if _, err := runAs(t, "r1", ReadFile{Root: root}, map[string]any{"path": "f.txt", "limit": 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := runAs(t, "r2", ReadFile{Root: root}, map[string]any{"path": "f.txt", "offset": 6, "limit": 15}); err != nil {
		t.Fatal(err)
	}

	// Once r1's output is gone, lines 1-5 (which only it showed) are unread; 6-20 are still read.
	root.ForgetCalls([]string{"r1"})
	if err := edit("e1", "line 2\n", "two\n"); err == nil || !strings.Contains(err.Error(), "offset=2") {
		t.Errorf("edit of a line only a forgotten call showed: %v", err)
	}
	if err := edit("e1", "line 8\n", "eight\nand a half\n"); err != nil {
		t.Fatalf("edit of a line a remembered call showed: %v", err)
	}

	// After forgetting r2 too, only what the edits show is known: e1 showed lines 3-14 of its result, and
	// e2 (old line 13, now 14) shows 9-19.
	root.ForgetCalls([]string{"r2"})
	if err := edit("e2", "line 13\n", "thirteen\n"); err != nil {
		t.Errorf("edit of a line the last edit showed: %v", err)
	}
	if err := edit("e3", "line 22\n", "twenty-two\n"); err == nil {
		t.Error("edit of a line no remembered call showed succeeded")
	}

	// With every call forgotten, the file counts as not read at all.
	root.ForgetCalls([]string{"e1", "e2"})
	if err := edit("e4", "line 9\n", "nine\n"); err == nil || !strings.Contains(err.Error(), "has not been read") {
		t.Errorf("edit after forgetting everything: %v", err)
	}
}

func TestEditDropsReplacedLinesFromOtherViews(t *testing.T) {
	root, _ := newWorkspace(t)
	root.SetResultLimit(tuning.MinResultBytes)
	writeFile(t, root, "f.txt", numbered(10))
	if _, err := runAs(t, "r", ReadFile{Root: root}, map[string]any{"path": "f.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := runAs(t, "e", FindReplaceInFile{Root: root}, map[string]any{"path": "f.txt", "old_text": "line 5\n", "new_text": "five\n"}); err != nil {
		t.Fatal(err)
	}
	// The read never showed the new line 5; only the edit did.
	root.ForgetCalls([]string{"e"})
	got := root.seenLines(root.Dir() + "/f.txt")
	if len(got) != 2 || got[0] != (lineRange{1, 4}) || got[1] != (lineRange{6, 10}) {
		t.Errorf("seen lines = %v, want 1-4 and 6-10", got)
	}
}

// A subagent's tools use a fork of the Root: neither agent may edit lines only the other has read, and
// an edit through one makes the other read the file again.
func TestForkHasItsOwnReads(t *testing.T) {
	root, _ := newWorkspace(t)
	root.SetResultLimit(tuning.MinResultBytes)
	writeFile(t, root, "f.txt", numbered(10))
	sub := root.Fork()
	if sub.Dir() != root.Dir() || sub.ResultLimit() != root.ResultLimit() {
		t.Errorf("fork: dir %q limit %d, want %q %d", sub.Dir(), sub.ResultLimit(), root.Dir(), root.ResultLimit())
	}
	edit := func(r *Root, id, old, new string) error {
		_, err := runAs(t, id, FindReplaceInFile{Root: r}, map[string]any{"path": "f.txt", "old_text": old, "new_text": new})
		return err
	}

	if _, err := runAs(t, "sub-read", ReadFile{Root: sub}, map[string]any{"path": "f.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := edit(root, "main-edit", "line 2\n", "two\n"); err == nil || !strings.Contains(err.Error(), "has not been read") {
		t.Errorf("main agent edited a file only the subagent read: %v", err)
	}

	if _, err := runAs(t, "main-read", ReadFile{Root: root}, map[string]any{"path": "f.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := edit(sub, "sub-edit", "line 3\n", "three\n"); err != nil {
		t.Fatalf("subagent's edit of a file it read: %v", err)
	}
	if err := edit(root, "main-edit", "line 4\n", "four\n"); err == nil {
		t.Error("main agent edited a file the subagent changed after it was read")
	}
}
