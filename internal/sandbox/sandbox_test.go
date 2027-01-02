package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// workspace creates files (a name ending in / is a directory) in a new workspace.
func workspace(t *testing.T, files map[string]string) Config {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := Config{Workspace: dir, HomeDir: "/host/home"}
	for name, body := range files {
		write(t, c, name, body)
	}
	return c
}

func write(t *testing.T, c Config, name, body string) {
	t.Helper()
	p := filepath.Join(c.Workspace, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	var err error
	if strings.HasSuffix(name, "/") {
		err = os.MkdirAll(p, 0o755)
	} else {
		err = os.WriteFile(p, []byte(body), 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, c Config, target, name string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(c.Workspace, name)); err != nil {
		t.Fatal(err)
	}
}

// rel makes paths relative to the workspace and sorts them.
func rel(c Config, paths []string) []string {
	out := []string{}
	for _, p := range paths {
		out = append(out, strings.TrimPrefix(p, c.Workspace+"/"))
	}
	slices.Sort(out)
	return out
}

func check(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func TestScanFindsProtectedPathsAtAnyDepth(t *testing.T) {
	c := workspace(t, map[string]string{
		".git/HEAD": "", ".git/modules/m/.git/HEAD": "", "a/b/c/.git/HEAD": "",
		".envrc": "", "a/.vscode/tasks.json": "", ".idea/": "", ".devcontainer/": "", ".gitmodules": "",
		".github/workflows/ci.yml": "", ".github/CODEOWNERS": "", "docs/workflows/x": "", "AGENTS.md": "", "b/.husky/": "",
		"x.code-workspace": "", ".claude/": "",
		"main.go": "", ".gitignore": "", "node_modules/pkg/.vscode/": "",
	})
	check(t, "Mounts", rel(c, c.Scan().Mounts()),
		".git", "a/b/c/.git", ".envrc", "a/.vscode", ".idea", ".devcontainer", ".gitmodules",
		".github/workflows", "AGENTS.md", "b/.husky", "x.code-workspace", ".claude")
}

func TestScanFollowsPointers(t *testing.T) {
	c := workspace(t, map[string]string{
		// A bare repository with a worktree beside it.
		".bare/HEAD": "", ".bare/worktrees/w/HEAD": "", ".bare/worktrees/w/commondir": "../..\n",
		"w/.git": "gitdir: ../.bare/worktrees/w\n",
		// Pointers to things that aren't git directories, or aren't in the workspace.
		"src/x.go": "", "bad/.git": "gitdir: ../src\n", "root/.git": "gitdir: ..\n", "out/.git": "gitdir: /etc\n",
		"envrc.real": "",
	})
	symlink(t, c, "envrc.real", ".envrc")
	symlink(t, c, "/etc/hosts", "src/.envrc")
	symlink(t, c, "missing", "bad/.envrc")
	check(t, "Mounts", rel(c, c.Scan().Mounts()),
		".bare", "w/.git", "bad/.git", "root/.git", "out/.git", "envrc.real")
}

func TestCreatedSince(t *testing.T) {
	c := workspace(t, map[string]string{".git/HEAD": "", "sub/.git/HEAD": "", "envrc.real": ""})
	symlink(t, c, "envrc.real", ".envrc")
	before := c.Scan()
	check(t, "unchanged", rel(c, c.Scan().CreatedSince(before)))

	write(t, c, "new/deep/.git/HEAD", "")
	write(t, c, "ordinary.txt", "")
	// Moving a repository's parent away and putting another in its place is a new repository.
	if err := os.Rename(filepath.Join(c.Workspace, "sub"), filepath.Join(c.Workspace, "moved")); err != nil {
		t.Fatal(err)
	}
	write(t, c, "sub/.git/HEAD", "")
	// So is pointing a symlink elsewhere.
	os.Remove(filepath.Join(c.Workspace, ".envrc"))
	symlink(t, c, "ordinary.txt", ".envrc")
	check(t, "created", rel(c, c.Scan().CreatedSince(before)),
		"new/deep/.git", "sub/.git", "moved/.git", ".envrc", "ordinary.txt")
}

func TestArgs(t *testing.T) {
	c := workspace(t, map[string]string{".git/HEAD": "", "a/.envrc": ""})
	args := c.Args(c.Scan(), nil, c.Workspace+"/a", "echo hi")

	// index finds a run of arguments.
	index := func(want ...string) int {
		for i := range args {
			if i+len(want) <= len(args) && slices.Equal(args[i:i+len(want)], want) {
				return i
			}
		}
		return -1
	}
	// Later mounts cover earlier ones.
	last := -1
	for _, m := range [][]string{
		{"--tmpfs", "/tmp"},
		{"--bind", "/host/home", Home},
		{"--bind", c.Workspace, c.Workspace},
		{"--ro-bind", c.Workspace + "/.git", c.Workspace + "/.git"},
		{"--ro-bind", c.Workspace + "/a/.envrc", c.Workspace + "/a/.envrc"},
		{"--chdir", c.Workspace + "/a"},
		{"--", "/bin/bash", "-c", "echo hi"},
	} {
		i := index(m...)
		if i <= last {
			t.Errorf("%q at %d, want it after %d:\n%q", m, i, last, args)
		}
		last = i
	}
	for _, flag := range []string{"--unshare-all", "--clearenv", "--new-session", "--die-with-parent"} {
		if index(flag) < 0 {
			t.Errorf("missing %s", flag)
		}
	}
	if slices.Contains(args, "/etc") {
		t.Error("all of /etc is mounted")
	}

	if index("--share-net") >= 0 {
		t.Error("network shared by default")
	}
	c.Network = true
	if args = c.Args(Protected{}, nil, c.Workspace, "true"); index("--share-net") < 0 {
		t.Error("network not shared")
	}
}

// git uses the config of a directory laid out as a git directory, whatever it is called.
func TestScanFindsGitDirsByLayout(t *testing.T) {
	c := workspace(t, map[string]string{
		"repo.git/HEAD": "", "repo.git/objects/": "", "repo.git/refs/": "", "repo.git/config": "", "repo.git/hooks/": "",
		// A worktree's git directory, and the repository it names, which needs no HEAD.
		"wt/HEAD": "", "wt/commondir": "../common\n", "common/config": "",
		"linked/HEAD": "", "linked/objects/": "", "linked/refs/": "", "real.cfg": "",
		"ordinary/HEAD": "", "ordinary/config": "", "src/config": "", "src/refs/": "", "src/objects/": "",
	})
	symlink(t, c, "../real.cfg", "linked/config")
	check(t, "Mounts", rel(c, c.Scan().Mounts()),
		"repo.git/HEAD", "repo.git/config", "repo.git/hooks", "wt/HEAD", "wt/commondir", "common/config",
		"linked/HEAD", "real.cfg")
}

func TestCreatedGitDirsByLayout(t *testing.T) {
	c := workspace(t, map[string]string{"config": "", "repo.git/HEAD": "", "repo.git/objects/": "", "repo.git/refs/": ""})
	before := c.Scan()
	write(t, c, "repo.git/objects/ab/cd", "")
	check(t, "ordinary use", rel(c, c.Scan().CreatedSince(before)))

	// Completing the layout makes files that were already there count, in the workspace itself too.
	write(t, c, "objects/", "")
	write(t, c, "refs/", "")
	write(t, c, "HEAD", "")
	write(t, c, "repo.git/hooks/", "")
	check(t, "created", rel(c, c.Scan().CreatedSince(before)), "HEAD", "config", "repo.git/hooks")
}

// bwrap's own environment can be read from inside the sandbox, so it must not be the harness's.
func TestCommandPassesNoEnvironment(t *testing.T) {
	c := workspace(t, nil)
	c.HomeDir, c.Bwrap = t.TempDir(), "/usr/bin/bwrap"
	cmd, err := c.Command(context.Background(), Protected{}, c.Workspace, "true")
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env == nil || len(cmd.Env) != 0 { // nil means the harness's environment
		t.Errorf("Env = %#v, want empty and not nil", cmd.Env)
	}
}
