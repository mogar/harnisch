package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Server describes the sandbox of a long-running program, such as an MCP server, that talks over its
// stdin and stdout. It is stricter than the one for commands (Config): the program sees the system's
// programs and libraries, the read-only Mounts, a home directory of its own, and nothing of the
// workspace but WriteDir.
type Server struct {
	Command string // absolute path, run directly rather than through a shell
	Args    []string
	// HomeDir is the host directory mounted at Home; created if missing. It must not be the home that
	// commands use, where one could leave code for a server with network access to run.
	HomeDir string
	Mounts  []string // absolute, symlink-resolved paths mounted read-only
	// WriteDir is the one directory of the workspace the server can use, mounted read-write, and where it
	// starts; "" for none. It must be absolute and symlink-resolved. Protected paths in it are read-only
	// and likely secrets hidden, as they were when the server started; see Config.Scan.
	WriteDir string
	Network  bool // share the host's network, including services that listen only on its loopback address
	// Env is added to the server's environment, which is otherwise empty apart from PATH, HOME and the
	// like. It may hold credentials, so it never appears on a command line.
	Env   map[string]string
	Bwrap string // path to bwrap; empty looks it up in PATH
}

// stopGrace is how long a server may take to exit once its stdin is closed, before it is killed.
const stopGrace = 2 * time.Second

// stderrTail is how much of the end of a server's stderr is kept.
const stderrTail = 4 * 1024

// ServerHomeFor returns the persistent home of the named server for a workspace:
// $XDG_CACHE_HOME/harnisch/mcp/<hash of workspace>/<name>.
func ServerHomeFor(workspace, name string) (string, error) {
	home, err := HomeFor(workspace)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(filepath.Dir(home)), "mcp", filepath.Base(home), name), nil
}

// workspace returns WriteDir as a command sandbox's workspace, for finding protected paths and secrets.
func (s Server) workspace() Config { return Config{Workspace: s.WriteDir, HideSecrets: true} }

// Scan finds the protected paths in WriteDir. Comparing scans shows those the server has created.
func (s Server) Scan() Protected {
	if s.WriteDir == "" {
		return Protected{}
	}
	return s.workspace().Scan()
}

// options returns the bwrap options for the server's sandbox.
func (s Server) options() ([]string, error) {
	args := baseArgs(s.Network)
	for _, m := range s.Mounts {
		args = append(args, "--ro-bind", m, m)
	}
	args = append(args, "--bind", s.HomeDir, Home)
	dir := Home
	if s.WriteDir != "" {
		dir = s.WriteDir
		args = append(args, "--bind", dir, dir)
		for _, p := range s.Scan().Mounts() {
			args = append(args, "--ro-bind", p, p)
		}
		hidden, err := s.workspace().secrets()
		if err != nil {
			return nil, err
		}
		args = append(args, hideArgs(hidden)...)
	}
	names := make([]string, 0, len(s.Env))
	for name := range s.Env {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		args = append(args, "--setenv", name, s.Env[name])
	}
	args = append(args, "--chdir", dir)
	return append(args, envArgs...), nil
}

// Process is a running Server.
type Process struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser

	cmd    *exec.Cmd
	stderr *tail
	done   chan struct{} // closed once the program has exited
	once   sync.Once
}

// Start starts the server. It outlives any one request, so there is no context: Close stops it, and the
// kernel does if the harness dies.
func (s Server) Start() (*Process, error) {
	bwrap := s.Bwrap
	if bwrap == "" {
		var err error
		if bwrap, err = exec.LookPath("bwrap"); err != nil {
			return nil, errors.New("bubblewrap (bwrap) is not installed")
		}
	}
	if err := os.MkdirAll(s.HomeDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the server's home: %w", err)
	}
	opts, err := s.options()
	if err != nil {
		return nil, err
	}
	for _, o := range opts {
		if strings.ContainsRune(o, 0) {
			return nil, errors.New("a path or environment variable for the sandbox contains a NUL byte")
		}
	}

	// Plain files rather than the pipes exec.Cmd makes, which it closes as soon as the program exits,
	// losing what was still to be read.
	var files []*os.File
	pipe := func() (r, w *os.File) {
		if err != nil {
			return nil, nil
		}
		if r, w, err = os.Pipe(); err == nil {
			files = append(files, r, w)
		}
		return r, w
	}
	optR, optW := pipe()
	inR, inW := pipe()
	outR, outW := pipe()
	if err != nil {
		closeAll(files)
		return nil, err
	}

	// bwrap reads its options from a pipe (fd 3): any user of this machine can read a command line, and
	// the environment set here may hold credentials.
	cmd := exec.Command(bwrap, append([]string{"--args", "3", "--", s.Command}, s.Args...)...)
	cmd.ExtraFiles = []*os.File{optR}
	cmd.Env = []string{}
	p := &Process{Stdin: inW, Stdout: outR, cmd: cmd, stderr: &tail{}, done: make(chan struct{})}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, p.stderr
	// Own process group, so a Ctrl-C at the terminal doesn't reach the server.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = stopGrace
	if err := cmd.Start(); err != nil {
		closeAll(files)
		return nil, err
	}
	closeAll([]*os.File{optR, inR, outW}) // the child has its own copies
	go func() {
		// Fails harmlessly if bwrap has died; the server's output then ends, which the caller sees.
		io.WriteString(optW, strings.Join(opts, "\x00")+"\x00")
		optW.Close()
	}()
	go func() {
		cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func closeAll(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

// Done is closed once the server has exited.
func (p *Process) Done() <-chan struct{} { return p.done }

// Kill stops the server at once, along with everything it started.
func (p *Process) Kill() { p.cmd.Process.Kill() }

// Close stops the server: it closes its stdin, which asks it to exit, and kills it if it doesn't.
func (p *Process) Close() {
	p.once.Do(func() {
		p.Stdin.Close()
		select {
		case <-p.done:
		case <-time.After(stopGrace):
			p.Kill()
			<-p.done
		}
		p.Stdout.Close()
	})
}

// Stderr returns the end of what the server has written to stderr. It is the server's text: escape it to
// show it.
func (p *Process) Stderr() string { return p.stderr.String() }

// tail keeps the last stderrTail bytes written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(b)
	if len(b) > stderrTail {
		b = b[len(b)-stderrTail:]
	}
	if over := len(t.buf) + len(b) - stderrTail; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, b...)
	return n, nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(bytes.TrimSpace(t.buf)), "")
}
