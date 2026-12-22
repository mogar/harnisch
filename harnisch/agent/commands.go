package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/termsafe"
	"github.com/mogar/harnisch/internal/tool"
)

// repl is what the slash commands act on.
type repl struct {
	agent    *agent.Agent
	root     *tool.Root
	recorder *sessionRecorder
	engine   *permissions.Engine
	sigCh    <-chan os.Signal // Ctrl-C, for commands that can be cancelled
	out      io.Writer
	// loadSystem, if set, returns the system prompt for a new session, reading the AGENTS.md files
	// again so edits to them take effect, and reports what it loaded on out.
	loadSystem func(out io.Writer) string
}

// command is a slash command. Everything about it is defined here, once: /help, usage errors and
// dispatch are all generated from the table in commands.
type command struct {
	name    string   // without the slash
	aliases []string // other names that run it
	// args describes the argument for /help and usage errors: "" for none, "<x>" for a required one,
	// "[x]" for an optional one. Dispatch enforces it, so run can rely on it.
	args string
	help string // one line, for /help
	run  func(r *repl, arg string) error
}

// errQuit ends the program.
var errQuit = errors.New("quit")

// commands returns the command table, in the order /help lists it. It is a function rather than a
// variable because /help refers to the table itself.
func commands() []command {
	return []command{
		{name: "help", help: "list the commands", run: (*repl).help},
		{name: "new", help: "start a new session (the current one stays saved), re-reading AGENTS.md", run: (*repl).newSession},
		{name: "session", help: "show the current session's ID, for -resume", run: (*repl).session},
		{name: "usage", help: "show token usage and how full the context window is", run: (*repl).usage},
		{name: "compact", args: "[focus]", run: (*repl).compact,
			help: "summarize the conversation so far to free up context; focus says what to keep most of"},
		{name: "grants", help: "list the permission grants in effect", run: (*repl).grants},
		{name: "revoke", args: "<tool|all>", help: "revoke the grants for a tool, or all of them", run: (*repl).revoke},
		{name: "quit", aliases: []string{"exit"}, help: "exit; Ctrl-D does too", run: func(*repl, string) error { return errQuit }},
	}
}

// lookup finds the command a name (without the slash) refers to.
func lookup(name string) (command, bool) {
	for _, c := range commands() {
		if c.name == name {
			return c, true
		}
		for _, alias := range c.aliases {
			if alias == name {
				return c, true
			}
		}
	}
	return command{}, false
}

// isCommand reports whether a line is meant as a command: it starts with a slash, and its first word
// has no other, so a message that starts with a path (/etc/hosts ...) goes to the model.
func isCommand(line string) bool {
	word, _, _ := strings.Cut(line, " ")
	return strings.HasPrefix(word, "/") && !strings.Contains(word[1:], "/")
}

// runCommand runs a command line (see isCommand). It returns errQuit if the program should exit; any
// other failure is reported to the user here.
func (r *repl) runCommand(line string) error {
	word, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	name := strings.TrimPrefix(word, "/")
	c, ok := lookup(name)
	switch {
	case !ok:
		fmt.Fprintf(r.out, "unknown command %s; /help lists the commands\n", termsafe.Strict(word))
		return nil
	case c.args == "" && arg != "":
		fmt.Fprintf(r.out, "/%s takes no argument\n", c.name)
		return nil
	case strings.HasPrefix(c.args, "<") && arg == "":
		fmt.Fprintf(r.out, "usage: %s\n", c.usage())
		return nil
	}
	err := c.run(r, arg)
	if err != nil && !errors.Is(err, errQuit) && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(r.out, "/%s failed: %s\n", c.name, termsafe.Text(err.Error()))
		return nil
	}
	return err
}

// usage returns how the command is written, e.g. "/compact [focus]".
func (c command) usage() string {
	if c.args == "" {
		return "/" + c.name
	}
	return "/" + c.name + " " + c.args
}

func (r *repl) help(string) error {
	cmds := commands()
	width := 0
	for _, c := range cmds {
		width = max(width, len(c.usage()))
	}
	for _, c := range cmds {
		line := fmt.Sprintf("%-*s  %s", width, c.usage(), c.help)
		if len(c.aliases) > 0 {
			line += " (also /" + strings.Join(c.aliases, ", /") + ")"
		}
		fmt.Fprintln(r.out, line)
	}
	fmt.Fprintln(r.out, "Ctrl-C cancels the current turn.")
	return nil
}

func (r *repl) newSession(string) error {
	r.agent.Reset()
	if r.loadSystem != nil {
		r.agent.System = r.loadSystem(r.out)
	}
	r.root.ForgetSeen()
	previous := r.recorder.id
	r.recorder.id = "" // the next message creates a new session
	if previous != "" {
		fmt.Fprintf(r.out, "started a new session; the previous one was %s\n", previous)
	} else {
		fmt.Fprintln(r.out, "started a new session")
	}
	return nil
}

func (r *repl) session(string) error {
	if r.recorder.id == "" {
		fmt.Fprintln(r.out, "no session saved yet")
	} else {
		fmt.Fprintf(r.out, "session %s (resume with -resume %s)\n", r.recorder.id, r.recorder.id)
	}
	return nil
}

func (r *repl) usage(string) error {
	u := r.agent.Usage
	fmt.Fprintf(r.out, "in=%d out=%d cache_read=%d cache_write=%d\n",
		u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
	fmt.Fprintf(r.out, "context: %s\n", r.agent.ContextUse())
	return nil
}

// compact summarizes the conversation so far, keeping the latest messages. Ctrl-C cancels it.
func (r *repl) compact(focus string) error {
	select { // drop a Ctrl-C that arrived while nothing was running
	case <-r.sigCh:
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-r.sigCh:
			fmt.Fprint(r.out, "\n[interrupted]\n")
			cancel()
		case <-done:
		}
	}()
	return r.agent.Compact(ctx, focus) // its progress is shown through the agent's events
}

func (r *repl) grants(string) error {
	grants := r.engine.Grants()
	if len(grants) == 0 {
		fmt.Fprintln(r.out, "no grants; tools ask before writing")
		return nil
	}
	for _, g := range grants {
		scope := "this session"
		if g.Saved {
			scope = "saved for this workspace"
		}
		fmt.Fprintf(r.out, "%-16s %-6s %s\n", g.Tool, g.Op, scope)
	}
	revoke, _ := lookup("revoke")
	fmt.Fprintf(r.out, "%s removes grants.\n", revoke.usage())
	return nil
}

func (r *repl) revoke(arg string) error {
	tool := arg
	if arg == "all" {
		tool = ""
	}
	n, err := r.engine.Revoke(context.Background(), tool)
	if err != nil {
		return fmt.Errorf("revoked %d grant(s) for this session, but the saved ones may remain: %w", n, err)
	}
	fmt.Fprintf(r.out, "revoked %d grant(s)\n", n)
	return nil
}
