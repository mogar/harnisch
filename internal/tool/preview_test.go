package tool

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// preview returns what the user is shown of a write.
func preview(t *testing.T, tool Tool, input map[string]any) string {
	t.Helper()
	call, err := tool.Prepare(mustJSON(t, input))
	if err != nil {
		t.Fatal(err)
	}
	return call.Accesses()[0].Preview
}

func TestPreviewReplace(t *testing.T) {
	root, _ := newWorkspace(t)
	tests := []struct {
		name, old, new string
		all            bool
		want           string
	}{
		{"lines", "a\nb\nc\n", "a\nB\nB2\nc\n", false, "  a\n- b\n+ B\n+ B2\n  c"},
		{"part of a line", "foo", "bar", false, "- foo\n+ bar"},
		{"everywhere", "foo", "bar", true, "(everywhere this occurs in the file)\n- foo\n+ bar"},
		{"deletion", "foo\n", "", false, "- foo\n- "},
		{"joins lines", "foo\n", "foo", false, "  foo\n- "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := preview(t, FindReplaceInFile{Root: root}, map[string]any{"path": "x", "old_text": tt.old, "new_text": tt.new, "replace_all": tt.all})
			if got != tt.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestPreviewCreate(t *testing.T) {
	root, _ := newWorkspace(t)
	create := func(path, contents string) string {
		t.Helper()
		return preview(t, CreateFile{Root: root}, map[string]any{"path": path, "contents": contents})
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: got:\n%s\nwant:\n%s", what, got, want)
		}
	}
	check("new", create("new.txt", "a\n(b)\n"), "(new file)\n+ a\n+ (b)")
	check("no final newline", create("new.txt", "a"), "(new file)\n+ a\n(no newline at the end of the file)")
	check("empty", create("new.txt", ""), "(new file)\n(an empty file)")

	// Every line is shown, however many there are.
	long := strings.Repeat("x\n", 5000) + "evil\n" + strings.Repeat("x\n", 5000)
	if got := create("new.txt", long); strings.Count(got, "\n") != 10001 || !strings.Contains(got, "+ evil") {
		t.Error("a long file isn't shown in full")
	}

	// What is in a file the model hasn't read isn't shown, or read.
	writeFile(t, root, "f.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	if got := create("f.txt", "new\n"); !strings.Contains(got, "hasn't been read") || strings.Contains(got, "- 1") {
		t.Errorf("unread file:\n%s", got)
	}
	if _, err := runTool(t, ReadFile{Root: root}, mustJSON(t, map[string]any{"path": "f.txt"})); err != nil {
		t.Fatal(err)
	}
	check("overwrite", create("f.txt", "1\n2\n3\n4\nfive\n6\n7\n8\n9\n"),
		"(REPLACES the existing file, 9 lines, with 9)\n(1 unchanged lines)\n  2\n  3\n  4\n- 5\n+ five\n  6\n  7\n  8\n(1 unchanged lines)")
	check("final newline", create("f.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9"),
		"(REPLACES the existing file, 9 lines, with 9)\n(6 unchanged lines)\n  7\n  8\n  9\n(removes the newline at the end of the file)")
	check("same", create("f.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n"), "(the file already holds exactly this)")

	// A file replaced by a FIFO doesn't hang the preview.
	path := filepath.Join(root.Dir(), "f.txt")
	os.Remove(path)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := create("f.txt", "new\n"); !strings.Contains(got, "isn't a regular file") || !strings.Contains(got, "+ new") {
		t.Errorf("fifo:\n%s", got)
	}
}
