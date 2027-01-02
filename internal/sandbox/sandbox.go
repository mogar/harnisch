// Package sandbox runs shell commands inside a bubblewrap (bwrap) container.
//
// The container sees:
//
//	/usr, /opt            read-only (the system's programs and libraries)
//	/etc                  read-only, and only the files common programs need (etcPaths)
//	the workspace         read-write, at its real path
//	  protected paths     read-only (.git, .vscode, .envrc, a bare repository's config, ...; see Protected)
//	  likely secrets      hidden, if Config.HideSecrets is set (.env, private keys, .ssh, ...)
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
// Protected paths are read-only because other programs run code from them outside the sandbox: git runs
// hooks and commands named in its config, editors run workspace tasks, direnv runs .envrc. If they were
// writable, a sandboxed command could plant code that runs the next time the user does something
// ordinary. Git commands that only read work. A command can still create a protected path that didn't
// exist; the caller finds those by comparing scans (Protected.CreatedSince).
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
	"strings"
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
	// HideSecrets makes files likely to hold credentials (permissions.IsSecret) unreadable. What a command
	// prints is sent to the model provider, so this must be set if the user doesn't see each command first.
	HideSecrets bool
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

// etcPaths are the parts of /etc that common programs need, as glob patterns. The rest stays out: it
// describes this machine and its services, and whatever a command prints is sent to the model provider.
var etcPaths = []string{
	// Users, name lookup and time.
	"passwd", "group", "nsswitch.conf", "hosts", "host.conf", "gai.conf", "resolv.conf", "services",
	"protocols", "localtime", "timezone",
	// Shared libraries, and the links that pick between versions of a program.
	"ld.so.*", "alternatives",
	// TLS certificates and settings.
	"ssl", "pki", "ca-certificates", "ca-certificates.conf", "crypto-policies",
	// Settings that tools and language runtimes read.
	"gitconfig", "python3*", "java*", "maven", "perl", "fonts", "mime.types", "terminfo", "locale.alias",
	"os-release", "lsb-release", "debian_version",
}

// baseArgs returns the bwrap arguments every sandbox starts with: new namespaces, an empty environment,
// and the system's programs and libraries. network shares the host's network, its loopback included.
func baseArgs(network bool) []string {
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
		"--ro-bind-try", "/opt", "/opt",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	}
	for _, pattern := range etcPaths {
		matches, _ := filepath.Glob(filepath.Join("/etc", pattern))
		for _, m := range matches {
			args = append(args, "--ro-bind-try", m, m) // follows symlinks, such as resolv.conf's
		}
	}
	if network {
		// Name lookup may go through systemd-resolved's socket; /run is otherwise absent.
		args = append(args, "--share-net",
			"--ro-bind-try", "/run/systemd/resolve", "/run/systemd/resolve")
	}
	return args
}

// Args returns the bwrap arguments that run script with bash in dir, which must be inside the
// workspace, with the paths in prot read-only and those in hidden covered up. Mount order matters: later
// mounts go on top of earlier ones, so the workspace is bound after /tmp and /home in case it lies under
// them.
func (c Config) Args(prot Protected, hidden []Hidden, dir, script string) []string {
	args := baseArgs(c.Network)
	args = append(args,
		"--bind", c.HomeDir, Home,
	)
	args = append(args, writableArgs(c.Workspace, prot, hidden)...)
	args = append(args, "--chdir", dir)
	args = append(args, envArgs...)
	return append(args, "--", "/bin/bash", "-c", script)
}

// envArgs sets the environment every sandboxed program gets.
var envArgs = []string{
	"--setenv", "PATH", path,
	"--setenv", "HOME", Home,
	"--setenv", "TMPDIR", "/tmp",
	"--setenv", "LANG", "C.UTF-8",
	"--setenv", "TERM", "dumb",
	"--setenv", "NO_COLOR", "1",
}

// writableArgs returns the arguments that make the host directory dir writable at its real path, apart from
// the paths in prot, which are read-only, and those in hidden, which are covered up. The hidden paths come
// last because a protected directory can hold one.
func writableArgs(dir string, prot Protected, hidden []Hidden) []string {
	args := []string{"--bind", dir, dir}
	for _, p := range prot.Mounts() {
		args = append(args, "--ro-bind", p, p)
	}
	return append(args, hideArgs(hidden)...)
}

// hideArgs returns the arguments that cover up hidden.
func hideArgs(hidden []Hidden) []string {
	var args []string
	for _, h := range hidden {
		if h.Dir {
			args = append(args, "--tmpfs", h.Path, "--remount-ro", h.Path)
		} else {
			// bwrap mounts without device access, so opening this fails with "Permission denied", which
			// is clearer to the command than an empty file.
			args = append(args, "--ro-bind", "/dev/null", h.Path)
		}
	}
	return args
}

// killDelay is how long to wait for a sandbox's output to end once it has exited or been killed, in case
// something outside it still holds the pipes.
const killDelay = 2 * time.Second

// bwrapCommand returns a command that runs bwrap, for the caller to add arguments to. Every sandbox is
// started through it, so that what keeps the harness's own secrets and terminal out of reach is set up once.
// bwrap is the path to it, or "" to look it up in PATH; homeDir is the host directory that will be mounted
// at Home, which is created if missing. Cancelling ctx kills the sandbox.
func bwrapCommand(ctx context.Context, bwrap, homeDir string) (*exec.Cmd, error) {
	if bwrap == "" {
		var err error
		if bwrap, err = exec.LookPath("bwrap"); err != nil {
			return nil, errors.New("bubblewrap (bwrap) is not installed")
		}
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the sandbox's home: %w", err)
	}
	cmd := exec.CommandContext(ctx, bwrap)
	// --clearenv clears the program's environment, not bwrap's own. Part of bwrap stays in the sandbox as
	// process 1, where the program can read its /proc/1/environ, so it must not get the harness's API keys.
	cmd.Env = []string{}
	// Own process group, so a Ctrl-C at the terminal reaches only the harness, which decides what to stop.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = killDelay
	return cmd, nil
}

// Command builds the command that runs script in dir inside the sandbox. prot is a fresh Scan. Its stdin
// is empty. When ctx is cancelled the whole container is killed.
func (c Config) Command(ctx context.Context, prot Protected, dir, script string) (*exec.Cmd, error) {
	cmd, err := bwrapCommand(ctx, c.Bwrap, c.HomeDir)
	if err != nil {
		return nil, err
	}
	var hidden []Hidden
	if c.HideSecrets {
		if hidden, err = c.secrets(); err != nil {
			return nil, err
		}
	}
	cmd.Args = append(cmd.Args, c.Args(prot, hidden, dir, script)...)
	return cmd, nil
}

// Check runs a trivial command in the sandbox to confirm bwrap works here (it can be blocked by
// AppArmor or by disabled user namespaces).
func (c Config) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd, err := c.Command(ctx, c.Scan(), c.Workspace, "true")
	if err != nil {
		return err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		if why := Blocked(string(out)); why != nil {
			return fmt.Errorf("%w (%s)", why, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("bubblewrap doesn't work here: %v: %s", err, out)
	}
	return nil
}
