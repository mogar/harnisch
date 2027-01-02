// Harnisch agent is a minimal LLM agent harness.
//
// Settings come from $XDG_CONFIG_HOME/harnisch/config.toml, if it exists; flags override it.
//
// example usage:
//
//	agent -model qwen3.8:27b -root ~/code/project
//	agent -provider anthropic -effort high -root ~/code/project
//	agent -provider openai -host http://localhost:8080 -model my-model -root ~/code/project   # e.g. Loom
//	agent -sandbox-net -root ~/code/project   # let sandboxed commands use the network
//	agent -auto-approve -root ~/code/project   # edit files and run sandboxed commands without asking
//	agent -show-config > ~/.config/harnisch/config.toml   # start a config file
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/mogar/harnisch/internal/lineedit"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/session"
	"github.com/mogar/harnisch/internal/termsafe"
	"github.com/mogar/harnisch/internal/tool"
)

// shutdownGrace is how long a turn has to save its progress after SIGTERM or SIGHUP before the process
// exits anyway (e.g. when it is stuck at a permission prompt that can't be interrupted).
const shutdownGrace = 5 * time.Second

// handleTermination makes SIGTERM and SIGHUP end the program. begin marks the program as quitting and
// returns the running turn's cancel function, if a turn is running. A running turn is cancelled so it
// records its progress and the main loop can return; if it hasn't within shutdownGrace, or if no turn
// was running (the program is waiting for input, which can't be interrupted), the terminal is put
// back to normal and the process exits.
func handleTermination(begin func() context.CancelFunc) {
	termCh := make(chan os.Signal, 1)
	signal.Notify(termCh, syscall.SIGTERM, syscall.SIGHUP)

	fd := int(os.Stdin.Fd())
	var saved *term.State
	if term.IsTerminal(fd) {
		saved, _ = term.GetState(fd) // cooked mode: input is in raw mode only while a line is read
	}
	go func() {
		sig := <-termCh
		if cancel := begin(); cancel != nil {
			cancel()
			time.Sleep(shutdownGrace)
		}
		if saved != nil {
			term.Restore(fd, saved)
		}
		fmt.Fprintf(os.Stderr, "\nexiting on %v\n", sig)
		code := 1
		if s, ok := sig.(syscall.Signal); ok {
			code = 128 + int(s)
		}
		os.Exit(code)
	}()
}

// printBanner tells the user what the session is running with.
func printBanner(out io.Writer, sess *session.Session) {
	info := sess.Info()
	fmt.Fprintf(out, "provider: %s model: %s workspace: %s\n", info.Provider, info.Model, info.Workspace)
	printReload(out, session.Reload{Instructions: info.Instructions, Warnings: info.Warnings})
	fmt.Fprintln(out, "Ctrl-C cancels the current turn; Ctrl-D or /quit exits; /help lists the commands.")
	if !info.Approvals {
		fmt.Fprintln(out, "stdin is not a terminal: tool calls that need approval will be denied.")
	}
	switch {
	case !info.Saving:
		fmt.Fprintln(out, "session saving is off.")
	case info.Resumed > 0:
		fmt.Fprintf(out, "resumed session %s (%d messages). Files must be re-read before they can be edited.\n", sess.ID(), info.Resumed)
		fmt.Fprintf(out, "context: %s\n", sess.ContextUse())
	}
	if info.AutoApprove {
		fmt.Fprintln(out, "files in the workspace are edited WITHOUT ASKING, except protected paths and likely secrets.")
	}
	switch b := info.Bash; {
	case b.Unavailable != "":
		fmt.Fprintf(out, "bash tool disabled: %s\n", termsafe.Text(b.Unavailable))
	case b.Enabled && b.Network:
		fmt.Fprintln(out, "bash commands run sandboxed, WITH network access.")
	case b.Enabled && b.AutoApprove:
		fmt.Fprintln(out, "bash commands run sandboxed WITHOUT ASKING, without network access. They can change or delete files in the workspace.")
	case b.Enabled:
		fmt.Fprintln(out, "bash commands run sandboxed, without network access.")
	}
	for _, s := range info.MCP {
		fmt.Fprintln(out, mcpLine(s))
	}
	if info.SavedGrants > 0 {
		fmt.Fprintf(out, "%d saved permission grant(s) for this workspace; /grants lists them.\n", info.SavedGrants)
	}
}

// printReload reports the instructions files that were loaded, and any problems with them.
func printReload(out io.Writer, r session.Reload) {
	for _, w := range r.Warnings {
		fmt.Fprintf(out, "[warning: %s]\n", termsafe.Text(w))
	}
	if r.Instructions != "" {
		fmt.Fprintf(out, "instructions: %s\n", termsafe.Text(r.Instructions))
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error: ", err)
		os.Exit(1)
	}
}

func run() error {
	settings := defineSettingFlags(flag.CommandLine)
	var (
		configPath   = flag.String("config", "", `settings file (default $XDG_CONFIG_HOME/harnisch/config.toml); "off" uses only the defaults and flags`)
		showConfig   = flag.Bool("show-config", false, "print the settings in effect, as a config file, and exit")
		rootDir      = flag.String("root", ".", "workspace root; anything outside it needs your approval. It can't hold your home directory")
		continueLast = flag.Bool("continue", false, "resume the most recent session for this workspace")
		resumeID     = flag.String("resume", "", "resume the session with this ID")
		listSessions = flag.Bool("sessions", false, "list this workspace's sessions and exit")
		reviewMCP    = flag.Bool("mcp-review", false, "decide which tools of the MCP servers in the settings file the model may have, and exit")
		showAudit    = flag.Int("audit", 0, "print the last N permission decisions for this workspace and exit")
	)
	flag.Parse()
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; settings are given as flags, e.g. -model", flag.Arg(0))
	}

	cfg, _, err := loadSettings(*configPath, flag.CommandLine, settings)
	if err != nil {
		return err
	}
	if *showConfig {
		text, err := cfg.TOML()
		if err != nil {
			return err
		}
		fmt.Print(text)
		return nil
	}

	st, err := session.OpenStore(cfg)
	if err != nil {
		return err
	}
	if st != nil {
		defer st.Close()
	} else if *continueLast || *resumeID != "" || *listSessions || *showAudit > 0 || *reviewMCP {
		return errors.New("-continue, -resume, -sessions, -audit and -mcp-review need the session store, which is off (-db or sessions.db)")
	}

	ctx := context.Background()
	if *listSessions || *showAudit > 0 {
		root, err := tool.NewRoot(*rootDir)
		if err != nil {
			return fmt.Errorf("workspace root: %w", err)
		}
		if *listSessions {
			return printSessions(ctx, st, root.Dir())
		}
		return printAudit(ctx, st, root.Dir(), *showAudit)
	}

	// Everything the session reports is shown through the renderer, which escapes it for the terminal.
	render := newRenderer(os.Stdout)
	rl := lineedit.New(os.Stdin, os.Stdout, "> ")
	if *reviewMCP {
		if !rl.IsTerminal() {
			return errors.New("-mcp-review needs a terminal to ask you on")
		}
		return runMCPReview(ctx, cfg, *rootDir, st, rl, os.Stdout)
	}
	opts := session.Options{
		Config:    cfg,
		Workspace: *rootDir,
		Store:     st,
		Events:    render.event,
		Resume:    *resumeID,
		Continue:  *continueLast,
	}
	if *configPath != "off" {
		opts.SettingsFile = *configPath
	}
	// Approval prompts need an interactive terminal. Without one the session has no prompter, so only
	// reads inside the workspace are allowed.
	if rl.IsTerminal() {
		opts.Prompter = func(ws permissions.Workspace) permissions.Prompter {
			return permissions.NewTerminalPrompter(rl, os.Stdout, ws)
		}
	}
	sess, err := session.New(ctx, opts)
	if err != nil {
		return err
	}
	defer sess.Close()
	printBanner(os.Stdout, sess)

	// Signal handling: SIGINT cancels the turn; SIGTERM and SIGHUP end the program.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)
	var (
		quitting   atomic.Bool
		turnMu     sync.Mutex
		cancelTurn context.CancelFunc // set while a turn runs
	)
	cmds := &repl{sess: sess, sigCh: sigCh, out: os.Stdout}
	handleTermination(func() context.CancelFunc {
		quitting.Store(true)
		turnMu.Lock()
		defer turnMu.Unlock()
		return cancelTurn
	})

	for !quitting.Load() {
		fmt.Println()
		raw, err := rl.ReadLine()
		if errors.Is(err, lineedit.ErrInterrupt) {
			continue
		}
		if errors.Is(err, io.EOF) { // Ctrl-D
			fmt.Println()
			break
		}
		if err != nil {
			return err
		}
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if isCommand(line) {
			if err := cmds.runCommand(line); errors.Is(err, errQuit) {
				break
			}
			continue
		}

		// Drop a Ctrl-C that arrived while no turn was running (only possible
		// when stdin isn't a terminal) so it doesn't cancel this turn.
		select {
		case <-sigCh:
		default:
		}

		// Fresh context on each turn
		turnCtx, cancel := context.WithCancel(context.Background())
		turnMu.Lock()
		cancelTurn = cancel
		turnMu.Unlock()
		if quitting.Load() { // a termination signal arrived before the turn was registered
			cancel()
			break
		}

		// Watcher to convert signal into a context cancellation
		done := make(chan struct{})
		go func() {
			select {
			case <-sigCh:
				fmt.Print("\n[interrupted]\n")
				cancel()
			case <-done:
			}
		}()

		err = sess.Send(turnCtx, line)
		close(done)
		turnMu.Lock()
		cancelTurn = nil
		turnMu.Unlock()
		cancel() // always call cancel to avoid context leaks

		if errors.Is(err, permissions.ErrInterrupted) {
			fmt.Println("[interrupted]") // the prompt already ended its line
		}
		fmt.Println()
		if err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "turn failed:", termsafe.Text(err.Error()))
			if errors.Is(err, provider.ErrContextWindow) {
				fmt.Fprintln(os.Stderr, "/new starts a fresh session.")
			}
		}
		fmt.Printf("[context: %s]\n", sess.ContextUse())
	}
	return nil
}
