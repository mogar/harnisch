// Package sandbox runs shell commands inside a bubblewrap (bwrap) container.
//
// The container sees:
//
//	/usr, /etc, /opt      read-only (the system's programs and libraries)
//	the workspace         read-write, at its real path
//	  its .git dirs       read-only (at the top of the workspace and one level down)
//	/home/sandbox         read-write, persistent per workspace (HOME; build caches live here)
//	/tmp                  an empty tmpfs, discarded after each command
//	/proc, /dev           private instances
//
// Everything else, including the user's home directory, other disks and /run (desktop, D-Bus and
// ssh-agent sockets), is absent. All namespaces are unshared: the command can't see or signal other
// processes, and has no network unless Config.Network is set. The environment is cleared, so API keys
// in the harness's environment never reach the command. The process can't gain privileges (bwrap sets
// no_new_privs), and runs in a new session so it can't inject keystrokes into the terminal.
//
// Git metadata is read-only because git runs code from it outside the sandbox: hooks, and commands named
// in its config (core.hooksPath, core.fsmonitor, filter drivers). A writable .git would let a sandboxed
// command plant code that runs the next time the user runs git. Git commands that only read work.
//
// When the command's first process exits or bwrap is killed, the kernel kills everything left in the
// container's PID namespace, so background jobs can't outlive the command.
package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Home is where the sandbox's persistent home directory is mounted.
const Home = "/home/sandbox"

const path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// Config describes a sandbox for one workspace.
type Config struct {
	Workspace string // absolute, symlink-resolved; mounted read-write
	HomeDir   string // host directory mounted at Home; created if missing
	Network   bool   // share the host's network
	Bwrap     string // path to bwrap; empty looks it up in PATH
}

// HomeFor returns the default persistent home for a workspace's sandbox:
// $XDG_CACHE_HOME/harnisch/sandbox/<hash of workspace>.
func HomeFor(workspace string) (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(workspace))
	return filepath.Join(dir, "harnisch", "sandbox", hex.EncodeToString(sum[:8])), nil
}

// GitDirs returns the git directories that are mounted read-only: the workspace's own and those of
// repositories one level below it. A .git file (a worktree or submodule) points elsewhere; if that is
// inside the workspace it is one of these, and otherwise it isn't mounted at all.
func (c Config) GitDirs() []string {
	var dirs []string
	add := func(dir string) {
		p := filepath.Join(dir, ".git")
		if info, err := os.Lstat(p); err == nil && info.IsDir() {
			dirs = append(dirs, p)
		}
	}
	add(c.Workspace)
	entries, _ := os.ReadDir(c.Workspace)
	for _, e := range entries {
		if e.IsDir() && e.Name() != ".git" {
			add(filepath.Join(c.Workspace, e.Name()))
		}
	}
	return dirs
}

// Args returns the bwrap arguments that run script with bash in dir, which must be inside the
// workspace. Mount order matters: later mounts go on top of earlier ones, so the workspace is bound
// after /tmp and /home in case it lies under them, and its git directories after it.
func (c Config) Args(dir, script string) []string {
	args := []string{
		"--unshare-all", // user, pid, ipc, uts, cgroup and network namespaces
		"--die-with-parent",
		"--new-session",
		"--clearenv",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/bin", "/bin",
		"--symlink", "usr/sbin", "/sbin",
		"--symlink", "usr/lib", "/lib",
		"--symlink", "usr/lib64", "/lib64",
		"--ro-bind", "/etc", "/etc",
		"--ro-bind-try", "/opt", "/opt",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	}
	if c.Network {
		// /etc/resolv.conf is often a symlink into /run, which is otherwise absent.
		args = append(args, "--share-net",
			"--ro-bind-try", "/run/systemd/resolve", "/run/systemd/resolve")
	}
	args = append(args,
		"--bind", c.HomeDir, Home,
		"--bind", c.Workspace, c.Workspace,
	)
	for _, g := range c.GitDirs() {
		args = append(args, "--ro-bind", g, g)
	}
	args = append(args,
		"--chdir", dir,
		"--setenv", "PATH", path,
		"--setenv", "HOME", Home,
		"--setenv", "TMPDIR", "/tmp",
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "TERM", "dumb",
		"--setenv", "NO_COLOR", "1",
		"--",
		"/bin/bash", "-c", script,
	)
	return args
}

// Command builds the command that runs script in dir inside the sandbox. Its stdin is empty. When ctx
// is cancelled the whole container is killed.
func (c Config) Command(ctx context.Context, dir, script string) (*exec.Cmd, error) {
	bwrap := c.Bwrap
	if bwrap == "" {
		var err error
		if bwrap, err = exec.LookPath("bwrap"); err != nil {
			return nil, errors.New("bubblewrap (bwrap) is not installed")
		}
	}
	if err := os.MkdirAll(c.HomeDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating sandbox home: %w", err)
	}
	cmd := exec.CommandContext(ctx, bwrap, c.Args(dir, script)...)
	// Own process group, so a Ctrl-C at the terminal reaches the harness (which cancels ctx) rather than
	// the command directly.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Kill() }
	// If something still holds the output pipes after bwrap dies, don't wait on it forever.
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}

// Check runs a trivial command in the sandbox to confirm bwrap works here (it can be blocked by
// AppArmor or by disabled user namespaces).
func (c Config) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd, err := c.Command(ctx, c.Workspace, "true")
	if err != nil {
		return err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("bubblewrap doesn't work here: %v: %s", err, out)
	}
	return nil
}
