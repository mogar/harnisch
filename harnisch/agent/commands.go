package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mogar/harnisch/internal/session"
	"github.com/mogar/harnisch/internal/termsafe"
)

// repl is what the slash commands act on.
type repl struct {
	sess  *session.Session
	sigCh <-chan os.Signal // Ctrl-C, for commands that can be cancelled
	out   io.Writer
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
		{name: "new", help: "start a new session (the current one stays saved), re-reading AGENTS.md and ending what was allowed for the session", run: (*repl).newSession},
		{name: "session", help: "show the current session's ID, for -resume", run: (*repl).session},
		{name: "usage", help: "show token usage and how full the context window is", run: (*repl).usage},
		{name: "compact", args: "[focus]", run: (*repl).compact,
			help: "summarize the conversation so far to free up context; focus says what to keep most of"},
		{name: "grants", help: "list the permission grants in effect", run: (*repl).grants},
		{name: "revoke", args: "<tool|all>", help: "revoke the grants for a tool, or all of them", run: (*repl).revoke},
		{name: "mcp", help: "show the MCP servers and their tools", run: (*repl).mcp},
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
	previous, reload, err := r.sess.Reset()
	if err != nil {
		return err
	}
	printReload(r.out, reload)
	if previous != "" {
		fmt.Fprintf(r.out, "started a new session; the previous one was %s\n", previous)
	} else {
		fmt.Fprintln(r.out, "started a new session")
	}
	return nil
}

func (r *repl) session(string) error {
	if id := r.sess.ID(); id == "" {
		fmt.Fprintln(r.out, "no session saved yet")
	} else {
		fmt.Fprintf(r.out, "session %s (resume with -resume %s)\n", id, id)
	}
	return nil
}

func (r *repl) usage(string) error {
	u := r.sess.Usage()
	fmt.Fprintf(r.out, "in=%d out=%d cache_read=%d cache_write=%d\n",
		u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
	fmt.Fprintf(r.out, "context: %s\n", r.sess.ContextUse())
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
	return r.sess.Compact(ctx, focus) // its progress is shown through the session's events
}

func (r *repl) grants(string) error {
	grants := r.sess.Grants()
	if len(grants) == 0 {
		fmt.Fprintln(r.out, "no grants; tools ask before writing")
		return nil
	}
	for _, g := range grants {
		scope := "this session"
		if g.Saved {
			scope = "saved for this workspace"
		}
		fmt.Fprintf(r.out, "%-16s %-6s %s\n", termsafe.Strict(g.Tool), g.Op, scope)
	}
	revoke, _ := lookup("revoke")
	fmt.Fprintf(r.out, "%s removes grants.\n", revoke.usage())
	return nil
}

func (r *repl) mcp(string) error {
	servers := r.sess.MCP()
	if len(servers) == 0 {
		fmt.Fprintln(r.out, "no MCP servers; the README says how to set one up")
		return nil
	}
	for _, s := range servers {
		fmt.Fprintln(r.out, mcpLine(s))
		if len(s.Tools) > 0 {
			fmt.Fprintf(r.out, "  tools: %s\n", termsafe.Strict(strings.Join(s.Tools, ", ")))
		}
		for _, n := range s.Notes {
			fmt.Fprintf(r.out, "  %s\n", termsafe.Strict(n))
		}
		if s.Stderr != "" {
			fmt.Fprintln(r.out, "  the end of its log:")
			for _, l := range strings.Split(s.Stderr, "\n") {
				fmt.Fprintf(r.out, "    | %s\n", termsafe.Strict(l))
			}
		}
	}
	return nil
}

// mcpLine describes an MCP server on one line.
func mcpLine(s session.MCPStatus) string {
	if s.Problem != "" {
		return fmt.Sprintf("MCP server %s is off: %s", s.Name, termsafe.Strict(s.Problem))
	}
	line := fmt.Sprintf("MCP server %s: %d tool(s), sandboxed", s.Name, len(s.Tools))
	if s.Network {
		line += ", WITH network access"
	} else {
		line += ", without network access"
	}
	if s.WriteDir != "" {
		line += ", can change files in " + termsafe.Strict(s.WriteDir) + "/"
	}
	if !s.Running {
		line += " (stopped; the next call starts it)"
	}
	return line
}

func (r *repl) revoke(arg string) error {
	tool := arg
	if arg == "all" {
		tool = ""
	}
	n, err := r.sess.Revoke(context.Background(), tool)
	if err != nil {
		return fmt.Errorf("revoked %d grant(s) for this session, but the saved ones may remain: %w", n, err)
	}
	fmt.Fprintf(r.out, "revoked %d grant(s)\n", n)
	return nil
}
