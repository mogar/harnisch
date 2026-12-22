// Harnisch agent is a minimal LLM agent harness.
//
// Settings come from $XDG_CONFIG_HOME/harnisch/config.toml, if it exists; flags override it.
//
// example usage:
//
//	agent -model qwen3.8:27b -root ~/code/project
//	agent -provider anthropic -effort high -root ~/code/project
//	agent -sandbox-net -root ~/code/project   # let sandboxed commands use the network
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

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/instructions"
	"github.com/mogar/harnisch/internal/lineedit"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/provider/anthropic"
	"github.com/mogar/harnisch/internal/provider/ollama"
	"github.com/mogar/harnisch/internal/sandbox"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/termsafe"
	"github.com/mogar/harnisch/internal/tool"
)

// shutdownGrace is how long a turn has to save its progress after SIGTERM or SIGHUP before the process
// exits anyway (e.g. when it is stuck at a permission prompt that can't be interrupted).
const shutdownGrace = 5 * time.Second

const defaultSystemPrompt = `You are a coding assistant operating inside a workspace directory.

Use the provided tools to inspect files before answering questions about them.
Do not guess at file contents. If a tool returns an error, read the error and
adjust rather than repeating the same call.

Your context window is limited, so spend it carefully. Find code with grep and
read just the lines you need with read_file's offset and limit, rather than
whole files. An edit's result shows the changed lines, so don't re-read a file
to check an edit.

Answer concisely.`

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

// systemPrompt returns the default system prompt followed by the instructions in the AGENTS.md files,
// telling the user on out which files were loaded and any problem with them.
func systemPrompt(root *tool.Root, maxInputTokens int, out io.Writer) string {
	opts := instructions.Options{Workspace: root, Limit: instructions.Limit(maxInputTokens)}
	if path, err := instructions.UserFile(); err == nil {
		opts.UserFile = path
	}
	ins, warns := instructions.Load(opts)
	for _, w := range warns {
		fmt.Fprintf(out, "[warning: %s]\n", termsafe.Text(w))
	}
	if len(ins.Sources) > 0 {
		fmt.Fprintf(out, "instructions: %s\n", termsafe.Text(ins.Summary()))
	}
	return defaultSystemPrompt + ins.Prompt()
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
		rootDir      = flag.String("root", ".", "workspace root; tools cannot escape it")
		continueLast = flag.Bool("continue", false, "resume the most recent session for this workspace")
		resumeID     = flag.String("resume", "", "resume the session with this ID")
		listSessions = flag.Bool("sessions", false, "list this workspace's sessions and exit")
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

	var llm provider.Provider
	switch cfg.Provider {
	case "ollama":
		c := ollama.New(cfg.Ollama.Host, cfg.Ollama.Model)
		c.NumCtx = cfg.Ollama.NumCtx
		c.NumPredict = cfg.Ollama.NumPredict
		llm = c
	case "anthropic":
		// Credentials come from the SDK's standard resolution: ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN,
		// or an `ant auth login` profile.
		llm = anthropic.New(cfg.Anthropic.Model, anthropic.Options{Effort: cfg.Anthropic.Effort, DisableFallbacks: !cfg.Anthropic.Fallbacks})
	default:
		return fmt.Errorf("unknown provider %q", cfg.Provider) // Validate rules this out
	}

	root, err := tool.NewRoot(*rootDir)
	if err != nil {
		return fmt.Errorf("workspace root: %w", err)
	}

	// Session store
	var st *store.Store
	dbPath, err := cfg.DBPath()
	if err != nil {
		return err
	}
	if dbPath != "off" {
		path := dbPath
		if path == "" {
			if path, err = store.DefaultPath(); err != nil {
				return err
			}
		}
		if st, err = store.Open(path); err != nil {
			return fmt.Errorf("session store: %w", err)
		}
		defer st.Close()
	} else if *continueLast || *resumeID != "" || *listSessions || *showAudit > 0 {
		return errors.New("-continue, -resume, -sessions and -audit need the session store, which is off (-db or sessions.db)")
	}

	ctx := context.Background()
	if *listSessions {
		return printSessions(ctx, st, root.Dir())
	}
	if *showAudit > 0 {
		return printAudit(ctx, st, root.Dir(), *showAudit)
	}

	if c, ok := llm.(*anthropic.Client); ok {
		lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if err := c.LoadLimits(lookupCtx); err != nil {
			fmt.Fprintf(os.Stderr, "the model's context window is unknown, so requests aren't checked against it: %v\n", termsafe.Text(err.Error()))
		}
		cancel()
	}
	// Size tool results to the context window, so one result can't crowd out the conversation.
	root.SetResultLimit(tool.ResultLimit(llm.Capabilities().MaxInputTokens))

	recorder := &sessionRecorder{store: st, root: root.Dir()}
	var resumed []chat.Message
	if *continueLast || *resumeID != "" {
		id := *resumeID
		if id == "" {
			recent, err := st.List(ctx, root.Dir(), 1)
			if err != nil {
				return err
			}
			if len(recent) == 0 {
				return fmt.Errorf("no saved sessions for %s", root.Dir())
			}
			id = recent[0].ID
		}
		sess, err := st.Get(ctx, id)
		if err != nil {
			return fmt.Errorf("session %s: %w", id, err)
		}
		// Stored tool calls and results refer to paths in that session's workspace.
		if sess.ProjectRoot != root.Dir() {
			return fmt.Errorf("session %s belongs to workspace %s; run with -root %s", id, sess.ProjectRoot, sess.ProjectRoot)
		}
		if resumed, err = st.Messages(ctx, id); err != nil {
			return err
		}
		recorder.id = id
	}

	// Everything the agent reports is shown through the renderer, which escapes it for the terminal.
	render := newRenderer(os.Stdout)

	tools := []tool.Tool{
		tool.ReadFile{Root: root},
		tool.ListDir{Root: root},
		tool.FindReplaceInFile{Root: root},
		tool.Grep{Root: root},
		tool.CreateFile{Root: root},
	}
	// The bash tool only exists if the sandbox works; commands never run unsandboxed.
	var bashNote string
	if cfg.Bash.Enabled {
		home, err := sandbox.HomeFor(root.Dir())
		if err != nil {
			return err
		}
		sbx := sandbox.Config{Workspace: root.Dir(), HomeDir: home, Network: cfg.Bash.Network}
		if err := sbx.Check(ctx); err != nil {
			bashNote = fmt.Sprintf("bash tool disabled: %v", err)
		} else {
			tools = append(tools, tool.Bash{Root: root, Sandbox: sbx, Warn: render.warning})
			bashNote = "bash commands run sandboxed, without network access."
			if cfg.Bash.Network {
				bashNote = "bash commands run sandboxed, WITH network access."
			}
		}
	}
	registry := tool.NewRegistry()
	for _, t := range tools {
		if err := registry.Register(t); err != nil {
			return err
		}
	}

	rl := lineedit.New(os.Stdin, os.Stdout, "> ")

	// Approval prompts need an interactive terminal. Without one the engine has no prompter, so only
	// reads inside the workspace are allowed.
	var prompter permissions.Prompter
	if rl.IsTerminal() {
		prompter = permissions.NewTerminalPrompter(rl, os.Stdout, root)
	}

	// The system prompt, with the AGENTS.md instructions read afresh (at startup and on /new).
	loadSystem := func(out io.Writer) string {
		if !cfg.Instructions.AgentsMD {
			return defaultSystemPrompt
		}
		return systemPrompt(root, llm.Capabilities().MaxInputTokens, out)
	}

	engine := permissions.NewEngine(root, prompter)
	a := &agent.Agent{
		Provider:       llm,
		Tools:          registry,
		Permissions:    engine,
		MaxResultBytes: root.ResultLimit(),
		ForgetOutputs:  root.ForgetCalls,
		Events:         render.event,
	}
	if st != nil {
		a.Recorder = recorder
		a.Auditor = recorder
		if err := engine.UseGrantStore(ctx, &grantStore{rec: recorder}); err != nil {
			return err
		}
	}
	if resumed != nil {
		a.Resume(resumed)
	}

	fmt.Printf("provider: %s model: %s workspace: %s\n", llm.Name(), llm.Model(), root.Dir())
	a.System = loadSystem(os.Stdout) // after the banner, so its report follows it
	fmt.Println("Ctrl-C cancels the current turn; Ctrl-D or /quit exits; /help lists the commands.")
	if prompter == nil {
		fmt.Println("stdin is not a terminal: tool calls that need approval will be denied.")
	}
	switch {
	case st == nil:
		fmt.Println("session saving is off.")
	case resumed != nil:
		fmt.Printf("resumed session %s (%d messages). Files must be re-read before they can be edited.\n", recorder.id, len(resumed))
		fmt.Printf("context: %s\n", a.ContextUse())
	}
	if bashNote != "" {
		fmt.Println(bashNote)
	}
	if n := len(engine.Grants()); n > 0 {
		fmt.Printf("%d saved permission grant(s) for this workspace; /grants lists them.\n", n)
	}

	// Signal handling: SIGINT cancels the turn; SIGTERM and SIGHUP end the program.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)
	var (
		quitting   atomic.Bool
		turnMu     sync.Mutex
		cancelTurn context.CancelFunc // set while a turn runs
	)
	cmds := &repl{agent: a, root: root, recorder: recorder, engine: engine, sigCh: sigCh, out: os.Stdout, loadSystem: loadSystem}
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

		err = a.Turn(turnCtx, line)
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
		fmt.Printf("[context: %s]\n", a.ContextUse())
	}
	return nil
}
