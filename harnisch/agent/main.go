// Harnisch agent is a minimal LLM agent harness.
//
// example usage:
//
//	agent -model qwen3.8:27b -root ~/code/project
//	agent -provider anthropic -effort high -root ~/code/project
//	agent -sandbox-net -root ~/code/project   # let sandboxed commands use the network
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

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error: ", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		providerName = flag.String("provider", "ollama", "model provider: ollama or anthropic")
		host         = flag.String("host", "http://localhost:11434", "Ollama server URL")
		numCtx       = flag.Int("num-ctx", 32768, "ollama: context window in tokens (lower it if the model doesn't fit in memory; 0 uses the server default, which is small)")
		numPredict   = flag.Int("num-predict", 8192, "ollama: most tokens in one response, thinking included; reserved out of -num-ctx (0 for no limit)")
		model        = flag.String("model", "", "model name (default qwen3.8:27b for ollama, "+anthropic.DefaultModel+" for anthropic)")
		effort       = flag.String("effort", "high", "anthropic: effort level (low, medium, high, xhigh, max; empty for the model default)")
		noFallbacks  = flag.Bool("no-fallbacks", false, "anthropic: disable server-side refusal fallbacks")
		rootDir      = flag.String("root", ".", "workspace root; tools cannot escape it")
		dbPath       = flag.String("db", "", `session database (default $XDG_DATA_HOME/harnisch/sessions.db); "off" disables saving`)
		continueLast = flag.Bool("continue", false, "resume the most recent session for this workspace")
		resumeID     = flag.String("resume", "", "resume the session with this ID")
		listSessions = flag.Bool("sessions", false, "list this workspace's sessions and exit")
		showAudit    = flag.Int("audit", 0, "print the last N permission decisions for this workspace and exit")
		noBash       = flag.Bool("no-bash", false, "don't offer the sandboxed bash tool")
		sandboxNet   = flag.Bool("sandbox-net", false, "give sandboxed commands network access")
	)
	flag.Parse()

	var llm provider.Provider
	switch *providerName {
	case "ollama":
		m := *model
		if m == "" {
			m = "qwen3.8:27b"
		}
		if *numCtx > 0 && *numPredict >= *numCtx {
			return fmt.Errorf("-num-predict (%d) must be smaller than -num-ctx (%d), to leave room for the conversation", *numPredict, *numCtx)
		}
		c := ollama.New(*host, m)
		c.NumCtx = *numCtx
		c.NumPredict = *numPredict
		llm = c
	case "anthropic":
		// Credentials come from the SDK's standard resolution: ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN,
		// or an `ant auth login` profile.
		llm = anthropic.New(*model, anthropic.Options{Effort: *effort, DisableFallbacks: *noFallbacks})
	default:
		return fmt.Errorf("unknown provider %q (want ollama or anthropic)", *providerName)
	}

	root, err := tool.NewRoot(*rootDir)
	if err != nil {
		return fmt.Errorf("workspace root: %w", err)
	}

	// Session store
	var st *store.Store
	if *dbPath != "off" {
		path := *dbPath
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
		return errors.New("-continue, -resume, -sessions and -audit need the session store (-db is off)")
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

	tools := []tool.Tool{
		tool.ReadFile{Root: root},
		tool.ListDir{Root: root},
		tool.FindReplaceInFile{Root: root},
		tool.Grep{Root: root},
		tool.CreateFile{Root: root},
	}
	// The bash tool only exists if the sandbox works; commands never run unsandboxed.
	var bashNote string
	if !*noBash {
		home, err := sandbox.HomeFor(root.Dir())
		if err != nil {
			return err
		}
		cfg := sandbox.Config{Workspace: root.Dir(), HomeDir: home, Network: *sandboxNet}
		if err := cfg.Check(ctx); err != nil {
			bashNote = fmt.Sprintf("bash tool disabled: %v", err)
		} else {
			tools = append(tools, tool.Bash{Root: root, Sandbox: cfg})
			bashNote = "bash commands run sandboxed, without network access."
			if *sandboxNet {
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

	engine := permissions.NewEngine(root, prompter)
	a := &agent.Agent{
		Provider:       llm,
		Tools:          registry,
		Permissions:    engine,
		System:         defaultSystemPrompt,
		MaxResultBytes: root.ResultLimit(),
		ForgetOutputs:  root.ForgetCalls,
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
	fmt.Println("Ctrl-C cancels the current turn; Ctrl-D or /quit exits; /new starts a new session.")
	fmt.Println("/compact [focus] summarizes the conversation so far to free up context.")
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
		if line == "/quit" || line == "/exit" {
			// TODO: dictionary of commands instead of hard coding
			break
		}
		if line == "/session" {
			if recorder.id == "" {
				fmt.Println("no session saved yet")
			} else {
				fmt.Printf("session %s (resume with -resume %s)\n", recorder.id, recorder.id)
			}
			continue
		}
		if line == "/new" {
			a.Reset()
			root.ForgetSeen()
			previous := recorder.id
			recorder.id = "" // the next message creates a new session
			if previous != "" {
				fmt.Printf("started a new session; the previous one was %s\n", previous)
			} else {
				fmt.Println("started a new session")
			}
			continue
		}
		if line == "/grants" {
			printGrants(engine.Grants())
			continue
		}
		if cmd, arg, _ := strings.Cut(line, " "); cmd == "/revoke" {
			revoke(ctx, engine, strings.TrimSpace(arg))
			continue
		}
		if cmd, arg, _ := strings.Cut(line, " "); cmd == "/compact" {
			compactNow(a, strings.TrimSpace(arg), sigCh)
			continue
		}
		if line == "/usage" {
			fmt.Printf("in=%d out=%d cache_read=%d cache_write=%d\n",
				a.Usage.InputTokens, a.Usage.OutputTokens,
				a.Usage.CacheReadTokens, a.Usage.CacheWriteTokens)
			fmt.Printf("context: %s\n", a.ContextUse())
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

		err = a.Turn(turnCtx, line, os.Stdout)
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

// compactNow runs /compact: it summarizes the conversation so far, keeping the latest messages. Ctrl-C
// cancels it.
func compactNow(a *agent.Agent, focus string, sigCh <-chan os.Signal) {
	select { // drop a Ctrl-C that arrived while nothing was running
	case <-sigCh:
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-sigCh:
			fmt.Print("\n[interrupted]\n")
			cancel()
		case <-done:
		}
	}()
	if err := a.Compact(ctx, focus, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "compact failed:", termsafe.Text(err.Error()))
	}
}
