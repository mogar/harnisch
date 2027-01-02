package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/sandbox"
)

const (
	defaultBashTimeout = 2 * time.Minute
	maxBashTimeout     = 10 * time.Minute
)

// Bash runs a shell command in the sandbox. What a command does can't be known in advance, so no grant
// can cover it: every call asks for approval, unless the user's settings leave it to the sandbox alone
// (permissions.Engine.AutoApproveExec).
type Bash struct {
	Root    *Root
	Sandbox sandbox.Config
	// AutoApproved, if set, reports whether commands run without asking at the moment, for the description
	// given to the model. It is asked each time, since auto-approval can stop during a session. The
	// permission engine decides.
	AutoApproved func() bool
	// Warn, if set, is called when a command has created protected paths, with a message for the user.
	// Results go only to the model.
	Warn func(msg string)
}

func (Bash) Name() string { return "bash" }

func (b Bash) Description() string {
	net := "There is no network access."
	if b.Sandbox.Network {
		net = "Network access is available."
	}
	approval := ", after the user approves it"
	if b.AutoApproved != nil && b.AutoApproved() {
		approval = ". It normally runs without asking the user, so take care not to delete or overwrite work that isn't yours"
	}
	secrets := ""
	if b.Sandbox.HideSecrets {
		secrets = " Files likely to hold credentials (.env, private keys, .ssh and the like) can't be read: opening one fails with \"Permission denied\", and such directories look empty. If you need one, ask the user."
	}
	return `Run a shell command with bash -c` + approval + `. Returns the combined stdout and stderr and the exit code.

The command runs in a sandbox: only the workspace is writable, and the rest of the filesystem shows just the system's programs and libraries (/usr, /opt, and the parts of /etc that common programs need). Existing .git, .vscode, .idea, .devcontainer, .husky, .claude, .github/workflows, .envrc, .gitmodules, AGENTS.md and *.code-workspace, and the config and hooks of bare git repositories, are read-only at any depth, so git commands that only read work but commit, add, checkout and the like fail.` + secrets + ` ` + net + ` HOME is ` + sandbox.Home + `, which is kept between commands, so build caches persist (and so does any config written there). /tmp is emptied after every command.

Each call starts a fresh shell: cd, exported variables and background jobs don't carry over to the next call. Stdin is empty, so interactive commands won't work. Long output keeps its beginning and end.`
}

func (Bash) Schema() json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"command": {"type": "string", "description": "The command to run"},
			"cwd": {"type": "string", "description": "Directory to run in, relative to the workspace root (default: the root)"},
			"timeout_seconds": {"type": "integer", "description": "Kill the command after this many seconds (default %d, max %d)"}
		},
		"required": ["command"]
	}`, int(defaultBashTimeout.Seconds()), int(maxBashTimeout.Seconds())))
}

func (b Bash) Prepare(input json.RawMessage) (Call, error) {
	var in struct {
		Command        string `json:"command"`
		Cwd            string `json:"cwd"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, fmt.Errorf("invalid input: %w", err)
	}
	if strings.TrimSpace(in.Command) == "" {
		return nil, errors.New("command cannot be empty")
	}
	if strings.ContainsRune(in.Command, 0) {
		return nil, errors.New("command contains a NUL byte")
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd = "."
	}
	dir, err := b.Root.ResolvePath(cwd)
	if err != nil {
		return nil, err
	}
	// Only the workspace is mounted in the sandbox.
	if !b.Root.Contains(dir) {
		return nil, fmt.Errorf("cwd %q is outside the workspace", in.Cwd)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("cwd %q is not a directory", in.Cwd)
	}
	timeout := defaultBashTimeout
	if in.TimeoutSeconds < 0 {
		return nil, errors.New("timeout_seconds must be positive")
	}
	if in.TimeoutSeconds > 0 {
		timeout = min(time.Duration(in.TimeoutSeconds)*time.Second, maxBashTimeout)
	}

	accesses := []permissions.Access{{Op: permissions.OpExec, Path: dir, Detail: in.Command}}
	if b.Sandbox.Network {
		accesses = append(accesses, permissions.Access{Op: permissions.OpNetwork})
	}
	run := func(ctx context.Context) (string, error) {
		return b.run(ctx, dir, in.Command, timeout)
	}
	return NewCall(run, accesses...), nil
}

func (b Bash) run(ctx context.Context, dir, command string, timeout time.Duration) (string, error) {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	before := b.Sandbox.Scan()
	cmd, err := b.Sandbox.Command(tctx, before, dir, command)
	if err != nil {
		return "", err
	}
	// Keep a quarter of the room for the start of the output (what ran, early errors) and the rest for
	// the end (the summary, the final error).
	budget := b.Root.budget()
	out := &headTail{head: budget / 4, tail: budget - budget/4}
	cmd.Stdout = out
	cmd.Stderr = out
	err = cmd.Run()
	// Even if the command was cancelled or timed out.
	created := b.warnCreated(before)

	var res strings.Builder
	res.WriteString(out.String())
	if res.Len() > 0 && !strings.HasSuffix(res.String(), "\n") {
		res.WriteString("\n")
	}
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err() // the user cancelled the turn
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		fmt.Fprintf(&res, "[killed: timed out after %s]", timeout)
	case errors.As(err, &exitErr):
		fmt.Fprintf(&res, "[exit code %d]", exitErr.ExitCode())
	case err != nil:
		return "", err // bwrap couldn't start
	default:
		res.WriteString("[exit code 0]")
	}
	if created != "" {
		res.WriteString("\n[" + created + "]")
	}
	return res.String(), nil
}

// maxCreatedShown is how many created paths a warning names.
const maxCreatedShown = 5

// warnCreated tells the user about protected paths that have appeared since before was scanned, and
// returns the message, or "" if there are none.
func (b Bash) warnCreated(before sandbox.Protected) string {
	created := b.Sandbox.Scan().CreatedSince(before)
	if len(created) == 0 {
		return ""
	}
	msg := DescribeCreated("the command", b.Root.Dir(), created)
	if b.Warn != nil {
		b.Warn(msg)
	}
	return msg
}

// DescribeCreated says, for the user and the model, that who has created protected paths in the workspace
// at root, which is dangerous because of what other programs do with them.
func DescribeCreated(who, root string, created []string) string {
	var names []string
	for _, p := range created[:min(len(created), maxCreatedShown)] {
		if rel, err := filepath.Rel(root, p); err == nil {
			p = rel
		}
		names = append(names, strconv.Quote(p))
	}
	list := strings.Join(names, ", ")
	if n := len(created) - len(names); n > 0 {
		list += fmt.Sprintf(" and %d more", n)
	}
	return who + " created " + list + "; git, an editor or another program may run code or take instructions from there outside the sandbox, so the user should check it first"
}

// headTail keeps the first head and last tail bytes written to it, so memory stays bounded however
// much a command prints. Errors usually show up at the end, so the tail gets most of the room.
type headTail struct {
	head, tail int
	h          []byte
	t          []byte // ring buffer once full
	pos        int    // next write position in t when full
	dropped    int64
}

func (w *headTail) Write(p []byte) (int, error) {
	n := len(p)
	if room := w.head - len(w.h); room > 0 {
		k := min(room, len(p))
		w.h = append(w.h, p[:k]...)
		p = p[k:]
	}
	if w.tail <= 0 {
		w.dropped += int64(len(p))
		return n, nil
	}
	for len(p) > 0 {
		if len(w.t) < w.tail {
			k := min(w.tail-len(w.t), len(p))
			w.t = append(w.t, p[:k]...)
			p = p[k:]
			continue
		}
		// Full: overwrite the oldest bytes.
		k := min(w.tail-w.pos, len(p))
		copy(w.t[w.pos:], p[:k])
		w.pos = (w.pos + k) % w.tail
		w.dropped += int64(k)
		p = p[k:]
	}
	return n, nil
}

func (w *headTail) String() string {
	if w.dropped == 0 {
		return string(w.h) + string(w.t)
	}
	tail := append(append([]byte{}, w.t[w.pos:]...), w.t[:w.pos]...)
	// The cut points may split a multi-byte character; drop the fragments.
	return fmt.Sprintf("%s\n\n[... %d bytes omitted ...]\n\n%s",
		strings.ToValidUTF8(string(w.h), ""), w.dropped, strings.ToValidUTF8(string(tail), ""))
}
