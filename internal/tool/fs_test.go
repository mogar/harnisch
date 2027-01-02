package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/permissions"
)

// newWorkspace returns a root over <tmp>/ws alongside an <tmp>/outside directory holding a secret file.
func newWorkspace(t *testing.T) (root *Root, outside string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(base, "ws")
	outside = filepath.Join(base, "outside")
	for _, dir := range []string{ws, outside} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret\n"), 0644); err != nil {
		t.Fatal(err)
	}
	root, err = NewRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func TestResolvePath(t *testing.T) {
	root, outside := newWorkspace(t)
	ws := root.Dir()
	base := filepath.Dir(ws)

	if err := os.Mkdir(filepath.Join(ws, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "ws2"), 0755); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"outlink":  outside,                          // directory outside the workspace
		"inlink":   filepath.Join(ws, "sub"),         // directory inside the workspace
		"dangling": filepath.Join(outside, "absent"), // target doesn't exist yet
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(ws, name)); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name    string
		path    string
		want    string
		inside  bool
		wantErr bool
	}{
		{name: "root", path: ".", want: ws, inside: true},
		{name: "relative existing", path: "sub", want: filepath.Join(ws, "sub"), inside: true},
		{name: "relative missing", path: "new.txt", want: filepath.Join(ws, "new.txt"), inside: true},
		{name: "missing nested dirs", path: "a/b/c.txt", want: filepath.Join(ws, "a/b/c.txt"), inside: true},
		{name: "symlink inside", path: "inlink/new.txt", want: filepath.Join(ws, "sub/new.txt"), inside: true},
		{name: "absolute inside", path: filepath.Join(ws, "sub"), want: filepath.Join(ws, "sub"), inside: true},
		{name: "dotdot escape", path: "../outside/secret.txt", want: filepath.Join(outside, "secret.txt")},
		{name: "absolute outside", path: filepath.Join(outside, "secret.txt"), want: filepath.Join(outside, "secret.txt")},
		{name: "sibling with shared prefix", path: filepath.Join(base, "ws2"), want: filepath.Join(base, "ws2")},
		{name: "missing file under symlinked dir", path: "outlink/new.txt", want: filepath.Join(outside, "new.txt")},
		{name: "missing nested under symlinked dir", path: "outlink/a/b.txt", want: filepath.Join(outside, "a/b.txt")},
		{name: "empty", path: "", wantErr: true},
		{name: "dangling symlink", path: "dangling", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := root.ResolvePath(tt.path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ResolvePath(%q) = %q, want error", tt.path, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolvePath(%q) error: %v", tt.path, err)
			}
			if got != tt.want {
				t.Errorf("ResolvePath(%q) = %q, want %q", tt.path, got, tt.want)
			}
			if inside := root.Contains(got); inside != tt.inside {
				t.Errorf("Contains(%q) = %v, want %v", got, inside, tt.inside)
			}
		})
	}
}

// A write through a symlinked directory must report where it really lands, so the permissions engine
// sees it as outside the workspace.
func TestCreateFileThroughSymlinkedDirReportsRealPath(t *testing.T) {
	root, outside := newWorkspace(t)
	if err := os.Symlink(outside, filepath.Join(root.Dir(), "link")); err != nil {
		t.Fatal(err)
	}

	call, err := (CreateFile{Root: root}).Prepare(json.RawMessage(`{"path":"link/new.txt","contents":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := permissions.Access{Op: permissions.OpWrite, Path: filepath.Join(outside, "new.txt")}
	if got := withoutPreviews(call.Accesses()); len(got) != 1 || got[0] != want {
		t.Errorf("Accesses() = %v, want [%v]", got, want)
	}
	if root.Contains(want.Path) {
		t.Errorf("Contains(%q) = true, want false", want.Path)
	}
}

func TestGrepSymlinks(t *testing.T) {
	root, outside := newWorkspace(t)
	ws := root.Dir()
	if err := os.WriteFile(filepath.Join(ws, "real.txt"), []byte("secret here\n"), 0644); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"outfile.txt": filepath.Join(outside, "secret.txt"), // must not leak
		"outdir":      outside,                              // must not break the walk
		"infile.txt":  filepath.Join(ws, "real.txt"),        // still searched
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(ws, name)); err != nil {
			t.Fatal(err)
		}
	}

	out, err := runTool(t, Grep{Root: root}, json.RawMessage(`{"pattern":"secret"}`))
	if err != nil {
		t.Fatalf("grep failed: %v", err)
	}
	if strings.Contains(out, "outfile.txt") {
		t.Errorf("grep read through a symlink outside the workspace:\n%s", out)
	}
	for _, want := range []string{"real.txt:1:", "infile.txt:1:"} {
		if !strings.Contains(out, want) {
			t.Errorf("grep output missing %q:\n%s", want, out)
		}
	}
}

// runTool prepares and runs a tool call the way the agent loop does.
func runTool(t *testing.T, tl Tool, input json.RawMessage) (string, error) {
	t.Helper()
	call, err := tl.Prepare(input)
	if err != nil {
		return "", err
	}
	return call.Run(context.Background())
}

// withoutPreviews leaves out the previews, which have tests of their own.
func withoutPreviews(accesses []permissions.Access) []permissions.Access {
	out := slices.Clone(accesses)
	for i := range out {
		out[i].Preview = ""
	}
	return out
}

func TestPrepareAccesses(t *testing.T) {
	root, _ := newWorkspace(t)
	ws := root.Dir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		tool  Tool
		input string
		want  permissions.Access
	}{
		{ReadFile{Root: root}, `{"path":"a.txt"}`, permissions.Access{Op: permissions.OpRead, Path: filepath.Join(ws, "a.txt")}},
		{ListDir{Root: root}, `{}`, permissions.Access{Op: permissions.OpRead, Path: ws}},
		{Grep{Root: root}, `{"pattern":"x"}`, permissions.Access{Op: permissions.OpRead, Path: ws}},
		{FindReplaceInFile{Root: root}, `{"path":"a.txt","old_text":"h","new_text":"j"}`, permissions.Access{Op: permissions.OpWrite, Path: filepath.Join(ws, "a.txt")}},
		{CreateFile{Root: root}, `{"path":"d/new.txt"}`, permissions.Access{Op: permissions.OpWrite, Path: filepath.Join(ws, "d/new.txt")}},
	}
	for _, tt := range tests {
		t.Run(tt.tool.Name(), func(t *testing.T) {
			call, err := tt.tool.Prepare(json.RawMessage(tt.input))
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			got := withoutPreviews(call.Accesses())
			if len(got) != 1 || got[0] != tt.want {
				t.Errorf("Accesses() = %v, want [%v]", got, tt.want)
			}
		})
	}
}

func TestPrepareHasNoSideEffects(t *testing.T) {
	root, _ := newWorkspace(t)
	target := filepath.Join(root.Dir(), "d", "new.txt")

	call, err := (CreateFile{Root: root}).Prepare(json.RawMessage(`{"path":"d/new.txt","contents":"hi"}`))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(target)); !os.IsNotExist(err) {
		t.Fatalf("Prepare touched the filesystem (stat err: %v)", err)
	}
	if _, err := call.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "hi" {
		t.Fatalf("Run didn't write the file: %q, %v", data, err)
	}
}
