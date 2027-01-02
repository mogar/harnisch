package tool

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/sandbox"
)

func newBash(t *testing.T, network bool) (Bash, *Root) {
	t.Helper()
	root, _ := newWorkspace(t)
	cfg := sandbox.Config{Workspace: root.Dir(), HomeDir: filepath.Join(t.TempDir(), "home"), Network: network}
	return Bash{Root: root, Sandbox: cfg}, root
}

// sandboxed skips the test unless bwrap works on this machine.
func sandboxed(t *testing.T) (Bash, *Root) {
	t.Helper()
	b, root := newBash(t, false)
	if err := b.Sandbox.Check(context.Background()); err != nil {
		t.Skipf("sandbox unavailable: %v", err)
	}
	return b, root
}

func bash(t *testing.T, b Bash, input map[string]any) string {
	t.Helper()
	out, err := runTool(t, b, mustJSON(t, input))
	if err != nil {
		t.Fatalf("bash %v: %v", input, err)
	}
	return out
}

func TestBashPrepare(t *testing.T) {
	b, root := newBash(t, false)
	os.Mkdir(filepath.Join(root.Dir(), "sub"), 0o755)
	writeFile(t, root, "file.txt", "x")

	call, err := b.Prepare(mustJSON(t, map[string]any{"command": "go test ./...", "cwd": "sub"}))
	if err != nil {
		t.Fatal(err)
	}
	want := []permissions.Access{{Op: permissions.OpExec, Path: filepath.Join(root.Dir(), "sub"), Detail: "go test ./..."}}
	if got := call.Accesses(); len(got) != 1 || got[0] != want[0] {
		t.Errorf("accesses = %+v, want %+v", got, want)
	}

	for _, in := range []map[string]any{
		{"command": "  "},
		{"command": "ls", "cwd": ".."},
		{"command": "ls", "cwd": "/etc"},
		{"command": "ls", "cwd": "missing"},
		{"command": "ls", "cwd": "file.txt"},
		{"command": "ls", "timeout_seconds": -1},
		{"command": "a\x00b"},
	} {
		if _, err := b.Prepare(mustJSON(t, in)); err == nil {
			t.Errorf("Prepare(%v) succeeded", in)
		}
	}

	nb, _ := newBash(t, true)
	call, _ = nb.Prepare(json.RawMessage(`{"command":"curl example.com"}`))
	if acc := call.Accesses(); len(acc) != 2 || acc[1].Op != permissions.OpNetwork {
		t.Errorf("network sandbox accesses = %+v", acc)
	}
}

func TestBashRuns(t *testing.T) {
	b, root := sandboxed(t)
	out := bash(t, b, map[string]any{"command": "echo out; echo err >&2; pwd"})
	for _, want := range []string{"out\n", "err\n", root.Dir() + "\n", "[exit code 0]"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if out := bash(t, b, map[string]any{"command": "exit 3"}); out != "[exit code 3]" {
		t.Errorf("exit 3: %q", out)
	}
}

func TestBashIsolation(t *testing.T) {
	b, root := sandboxed(t)
	t.Setenv("HARNISCH_TEST_SECRET", "sk-should-not-leak")
	home, _ := os.UserHomeDir()
	if home == sandbox.Home {
		home = "/root/hidden" // the sandbox mounts its own home there, so the host's can't be told apart
	}
	outside := t.TempDir() // a host directory outside the workspace

	out := bash(t, b, map[string]any{"command": `
		echo hi > inside.txt && echo wrote-inside
		touch /usr/x 2>/dev/null || echo usr-readonly
		ls ` + home + ` >/dev/null 2>&1 || echo home-hidden
		ls ` + outside + ` >/dev/null 2>&1 || echo outside-hidden
		env | grep -q HARNISCH_TEST_SECRET || echo env-clean
		cat /proc/[0-9]*/environ | grep -aq should-not-leak || echo proc-clean
		ls /proc | grep -c '^[0-9]'
		getent hosts example.com >/dev/null || echo no-network
		echo cached > ~/cache.txt
		true`})
	for _, want := range []string{"wrote-inside", "usr-readonly", "home-hidden", "outside-hidden", "env-clean", "proc-clean", "no-network"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	// Only bwrap, bash, ls and grep are visible.
	if !strings.Contains(out, "\n4\n") {
		t.Errorf("sandbox sees other processes:\n%s", out)
	}
	if got := contents(t, filepath.Join(root.Dir(), "inside.txt")); got != "hi\n" {
		t.Errorf("workspace write: %q", got)
	}
	// The sandbox home persists between commands.
	if out := bash(t, b, map[string]any{"command": "cat ~/cache.txt"}); !strings.HasPrefix(out, "cached\n") {
		t.Errorf("sandbox home not kept: %q", out)
	}
}

func TestBashTimeoutKillsEverything(t *testing.T) {
	b, _ := sandboxed(t)
	start := time.Now()
	out := bash(t, b, map[string]any{"command": "(sleep 31337 &); sleep 31338", "timeout_seconds": 1})
	if !strings.Contains(out, "[killed: timed out after 1s]") {
		t.Errorf("output = %q", out)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
	assertNoProcess(t, "sleep 3133")
}

func TestBashCancelKillsEverything(t *testing.T) {
	b, _ := sandboxed(t)
	call, err := b.Prepare(json.RawMessage(`{"command":"setsid sleep 31339 & sleep 31340"}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, err := call.Run(ctx); err != context.Canceled {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	assertNoProcess(t, "sleep 3134")
}

func TestBashBackgroundJobDoesNotOutliveCommand(t *testing.T) {
	b, _ := sandboxed(t)
	bash(t, b, map[string]any{"command": "setsid nohup sleep 31341 >/dev/null 2>&1 & disown; echo started"})
	assertNoProcess(t, "sleep 31341")
}

func assertNoProcess(t *testing.T, pattern string) {
	t.Helper()
	// The kernel tears the namespace down asynchronously; give it a moment.
	for i := 0; i < 20; i++ {
		out, _ := exec.Command("pgrep", "-f", "^"+pattern).Output()
		if len(out) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("a %q process survived the sandbox", pattern)
}

func TestHeadTail(t *testing.T) {
	w := &headTail{head: 4, tail: 6}
	w.Write([]byte("abc"))
	if w.String() != "abc" {
		t.Errorf("short = %q", w.String())
	}
	w.Write([]byte("defghij"))
	if w.String() != "abcdefghij" {
		t.Errorf("exactly full = %q", w.String())
	}
	for _, c := range []string{"k", "lmnopq", "rstuvwxyz"} {
		w.Write([]byte(c))
	}
	if want := "abcd\n\n[... 16 bytes omitted ...]\n\nuvwxyz"; w.String() != want {
		t.Errorf("overflow = %q, want %q", w.String(), want)
	}

	// With no room for a tail, the rest is dropped.
	w = &headTail{head: 2}
	w.Write([]byte("abcde"))
	if want := "ab\n\n[... 3 bytes omitted ...]\n\n"; w.String() != want {
		t.Errorf("no tail = %q, want %q", w.String(), want)
	}

	// Multi-byte characters split at the cut points are dropped, not mangled.
	w = &headTail{head: 4, tail: 4}
	w.Write([]byte("abc€" + strings.Repeat("-", 10) + "€z"))
	if got := w.String(); !strings.HasPrefix(got, "abc\n") || !strings.HasSuffix(got, "\n€z") {
		t.Errorf("utf8 cut = %q", got)
	}
}

func TestBashGitDirIsReadOnly(t *testing.T) {
	b, root := sandboxed(t)
	writeFile(t, root, ".git/hooks/README", "hooks\n")
	writeFile(t, root, ".git/config", "[core]\n")
	writeFile(t, root, "nested/.git/config", "[core]\n")

	out := bash(t, b, map[string]any{"command": `
		echo 'evil' > .git/hooks/pre-commit 2>/dev/null || echo hook-blocked
		echo '[core] fsmonitor = evil' >> .git/config 2>/dev/null || echo config-blocked
		echo x >> nested/.git/config 2>/dev/null || echo nested-blocked
		mv .git moved 2>/dev/null || echo rename-blocked
		cat .git/hooks/README
		echo ok > file.txt && echo workspace-writable`})
	for _, want := range []string{"hook-blocked", "config-blocked", "nested-blocked", "rename-blocked", "hooks", "workspace-writable"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(root.Dir(), ".git", "hooks", "pre-commit")); err == nil {
		t.Error("hook was written")
	}
}

func TestBashProtectedPathsAreReadOnly(t *testing.T) {
	b, root := sandboxed(t)
	b.Warn = func(msg string) { t.Errorf("unexpected warning: %s", msg) }
	writeFile(t, root, ".envrc", "original\n")
	writeFile(t, root, ".vscode/tasks.json", "original\n")
	writeFile(t, root, "a/b/c/.git/config", "original\n")

	bash(t, b, map[string]any{"command": `
		for f in .envrc .vscode/tasks.json a/b/c/.git/config; do echo evil > $f; rm -f $f; done
		mv .vscode moved; echo evil > .vscode/new.json; true`})
	for _, f := range []string{".envrc", ".vscode/tasks.json", "a/b/c/.git/config"} {
		if got := contents(t, filepath.Join(root.Dir(), f)); got != "original\n" {
			t.Errorf("%s = %q", f, got)
		}
	}
	if _, err := os.Stat(filepath.Join(root.Dir(), ".vscode/new.json")); err == nil {
		t.Error("a file was added to .vscode")
	}
}

func TestBashWarnsAboutCreatedProtectedPaths(t *testing.T) {
	b, _ := sandboxed(t)
	var warnings []string
	b.Warn = func(msg string) { warnings = append(warnings, msg) }

	out := bash(t, b, map[string]any{"command": "mkdir -p x/y/.git/hooks; echo evil > .envrc"})
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"x/y/.git"`) || !strings.Contains(warnings[0], `".envrc"`) {
		t.Fatalf("warnings = %q", warnings)
	}
	if !strings.Contains(out, warnings[0]) {
		t.Errorf("the model wasn't told: %q", out)
	}
	// Once created, they are read-only like any other, and not reported again.
	out = bash(t, b, map[string]any{"command": "echo more >> .envrc || echo blocked"})
	if !strings.Contains(out, "blocked\n") || len(warnings) != 1 {
		t.Errorf("second command: %q, warnings %q", out, warnings)
	}

	// A command that is killed is checked too.
	bash(t, b, map[string]any{"command": "mkdir .idea; sleep 31342", "timeout_seconds": 1})
	if len(warnings) != 2 || !strings.Contains(warnings[1], `".idea"`) {
		t.Errorf("after a timeout: warnings = %q", warnings)
	}
}

func TestBashEtcIsLimited(t *testing.T) {
	b, _ := sandboxed(t)
	out := bash(t, b, map[string]any{"command": `
		test -s /etc/passwd && echo has-passwd
		test -e /etc/fstab || echo no-fstab
		test -e /etc/ssh || echo no-ssh`})
	for _, want := range []string{"has-passwd", "no-fstab", "no-ssh"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestBashHidesSecrets(t *testing.T) {
	b, root := sandboxed(t)
	files := []string{".env", "certs/tls.key", ".ssh/id_ed25519", "locked/.env", "plain.txt", ".git/server.pem"}
	for _, f := range files {
		writeFile(t, root, f, "hunter2\n")
	}
	if err := os.Symlink("plain.txt", filepath.Join(root.Dir(), ".netrc")); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(root.Dir(), "locked")
	os.Chmod(locked, 0)
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	// A command the user approves sees them, as before.
	if out := bash(t, b, map[string]any{"command": "cat .env"}); !strings.Contains(out, "hunter2") {
		t.Errorf("without HideSecrets: %q", out)
	}
	b.Sandbox.HideSecrets = true
	out := bash(t, b, map[string]any{"command": `
		chmod -R 700 locked; umount .env .ssh; unshare -Urm umount "$PWD/.env"
		cat .env certs/tls.key .ssh/* locked/.env plain.txt .netrc .git/server.pem
		ln .env copy; mv .env moved; cat copy moved
		grep -r hunter2 . ; unshare -Urm cat .env
		rm -rf .env .ssh certs locked; echo x > .env
		echo finished`})
	if strings.Contains(out, "hunter2") || !strings.Contains(out, "finished") {
		t.Errorf("secrets leaked:\n%s", out)
	}
	// Nor could it change them.
	os.Chmod(locked, 0o700)
	for _, f := range files {
		if got := contents(t, filepath.Join(root.Dir(), f)); got != "hunter2\n" {
			t.Errorf("%s = %q", f, got)
		}
	}
}

// A directory laid out as a repository makes git run commands from its config, without a .git in sight.
func TestBashBareRepositories(t *testing.T) {
	b, root := sandboxed(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	var warned []string
	b.Warn = func(msg string) { warned = append(warned, msg) }
	marker := filepath.Join(t.TempDir(), "ran")
	bash(t, b, map[string]any{"command": "mkdir -p d/objects d/refs; echo ref: refs/heads/main > d/HEAD; " +
		"printf '[core]\\n\\trepositoryformatversion = 0\\n\\tbare = false\\n\\tworktree = .\\n\\tfsmonitor = \"touch " + marker + ";false\"\\n' > d/config"})
	if len(warned) != 1 || !strings.Contains(warned[0], `"d/config"`) {
		t.Errorf("warnings = %q", warned)
	}
	// The danger is real: this is what the warning is for.
	exec.Command("git", "-C", filepath.Join(root.Dir(), "d"), "status").Run()
	if _, err := os.Stat(marker); err != nil {
		t.Logf("this git didn't run the planted command: %v", err)
	}

	// One that is already there can be used but not reconfigured.
	if out, err := exec.Command("git", "init", "-q", "--bare", filepath.Join(root.Dir(), "r.git")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	warned = nil
	out := bash(t, b, map[string]any{"command": `
		echo x >> r.git/config || echo config-readonly
		touch r.git/hooks/post-update || echo hooks-readonly
		git -C r.git hash-object -w --stdin < /dev/null && echo objects-writable`})
	for _, want := range []string{"config-readonly", "hooks-readonly", "objects-writable"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if len(warned) != 0 {
		t.Errorf("warnings = %q", warned)
	}
}
