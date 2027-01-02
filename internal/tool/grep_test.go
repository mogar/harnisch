package tool

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func grep(t *testing.T, root *Root, input map[string]any) string {
	t.Helper()
	out, err := runTool(t, Grep{Root: root}, mustJSON(t, input))
	if err != nil {
		t.Fatalf("grep %v: %v", input, err)
	}
	return out
}

func TestGrepSkipsIgnoredDependenciesAndSecrets(t *testing.T) {
	root, _ := newWorkspace(t)
	for _, f := range []string{
		"main.go", "vendor/lib/lib.go", "node_modules/pkg/index.js", "build/out.go", "logs/app.log",
		"keep.log", "sub/gen.pb.go", "sub/real.go", "server.key", "notes.md",
	} {
		writeFile(t, root, f, "NEEDLE\n")
	}
	writeFile(t, root, ".gitignore", "build/\n*.log\n!keep.log\n")
	writeFile(t, root, "sub/.gitignore", "*.pb.go\n")

	out := grep(t, root, map[string]any{"pattern": "NEEDLE"})
	for _, want := range []string{"main.go:1:", "keep.log:1:", "sub/real.go:1:", "notes.md:1:"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in:\n%s", want, out)
		}
	}
	for _, skip := range []string{"vendor/", "node_modules/", "build/", "logs/app.log", "gen.pb.go", "server.key"} {
		if strings.Contains(out, skip) {
			t.Errorf("should skip %s:\n%s", skip, out)
		}
	}

	// Naming a skipped directory searches it.
	if out := grep(t, root, map[string]any{"pattern": "NEEDLE", "path": "vendor"}); !strings.Contains(out, "vendor/lib/lib.go:1:") {
		t.Errorf("explicit vendor search: %s", out)
	}
}

func TestGrepStopsAfterEnoughMatches(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "many.txt", strings.Repeat("hit\n", maxGrepMatches+50))
	out := grep(t, root, map[string]any{"pattern": "hit"})
	if n := strings.Count(out, "many.txt:"); n != maxGrepMatches {
		t.Errorf("%d matches, want %d", n, maxGrepMatches)
	}
	if !strings.Contains(out, fmt.Sprintf("stopped after %d matches", maxGrepMatches)) {
		t.Error("no note about stopping")
	}
}

func TestGrepShortensLongLines(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, "min.js", "hit"+strings.Repeat("x", 5000)+"\n")
	out := grep(t, root, map[string]any{"pattern": "hit"})
	if len(out) > maxGrepLineBytes+40 || !strings.HasSuffix(out, "[...]") {
		t.Errorf("long line not shortened: %d bytes", len(out))
	}
}

func TestGrepRejectsEmptyPattern(t *testing.T) {
	root, _ := newWorkspace(t)
	if _, err := (Grep{Root: root}).Prepare(mustJSON(t, map[string]any{"pattern": ""})); err == nil {
		t.Error("empty pattern accepted")
	}
}

func TestGitignorePatterns(t *testing.T) {
	top := t.TempDir()
	os.MkdirAll(filepath.Join(top, ".git", "info"), 0o755)
	os.WriteFile(filepath.Join(top, ".git", "info", "exclude"), []byte("secret-notes.txt\n"), 0o644)
	os.WriteFile(filepath.Join(top, ".gitignore"), []byte(strings.Join([]string{
		"# comment",
		"*.o",
		"/rootonly.txt",
		"docs/*.html",
		"**/cache/",
		"out/**",
		"a/**/z.txt",
		"[Tt]emp*",
		`\#hash`,
		"!important.o",
	}, "\n")), 0o644)
	g := newGitignore(top)
	tests := []struct {
		path string
		dir  bool
		want bool
	}{
		{"x.o", false, true},
		{"deep/dir/x.o", false, true},
		{"important.o", false, false},
		{"rootonly.txt", false, true},
		{"sub/rootonly.txt", false, false},
		{"docs/index.html", false, true},
		{"docs/api/index.html", false, false},
		{"src/cache", true, true},
		{"src/cache", false, false}, // dir-only pattern
		{"out/anything/here", false, true},
		{"a/z.txt", false, true},
		{"a/b/c/z.txt", false, true},
		{"Temp1", false, true},
		{"temp.go", false, true},
		{"#hash", false, true},
		{"secret-notes.txt", false, true},
		{"main.go", false, false},
	}
	for _, tt := range tests {
		if got := g.ignored(filepath.Join(top, tt.path), tt.dir); got != tt.want {
			t.Errorf("ignored(%s, dir=%v) = %v, want %v", tt.path, tt.dir, got, tt.want)
		}
	}
}

// A symlink is judged by what it points to as well as by its own name.
func TestGrepDoesNotFollowSymlinksToSecrets(t *testing.T) {
	root, _ := newWorkspace(t)
	writeFile(t, root, ".env", "NEEDLE=secret\n")
	writeFile(t, root, ".ssh/config", "NEEDLE secret\n")
	writeFile(t, root, "sub/plain.txt", "NEEDLE plain\n")
	for name, target := range map[string]string{
		"notes.txt": ".env", "chain.txt": "notes.txt", "ssh.txt": ".ssh/config", "sub/up.txt": "../.env", "ok.txt": "sub/plain.txt",
	} {
		if err := os.Symlink(target, filepath.Join(root.Dir(), name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{".", "sub"} {
		if out := grep(t, root, map[string]any{"pattern": "NEEDLE", "path": path}); strings.Contains(out, "secret") || !strings.Contains(out, "plain") {
			t.Errorf("grep in %s:\n%s", path, out)
		}
	}
	if out := grep(t, root, map[string]any{"pattern": "NEEDLE"}); !strings.Contains(out, "ok.txt:1:") {
		t.Errorf("a symlink to an ordinary file was skipped:\n%s", out)
	}
}
