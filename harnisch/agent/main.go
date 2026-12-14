// Harnisch agent is a minimal LLM agent harness.
//
// example usage:
//
//	agent -model qwen3.5:35b -root ~/code/project
//	agent -provider anthropic -effort high -root ~/code/project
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
	"syscall"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/lineedit"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/provider/anthropic"
	"github.com/mogar/harnisch/internal/provider/ollama"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/tool"
)

const defaultSystemPrompt = `You are a coding assistant operating inside a workspace directory.

Use the provided tools to inspect files before answering questions about them.
Do not guess at file contents. If a tool returns an error, read the error and
adjust rather than repeating the same call.

Answer concisely.`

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
		model        = flag.String("model", "", "model name (default qwen3.5:35b for ollama, "+anthropic.DefaultModel+" for anthropic)")
		effort       = flag.String("effort", "high", "anthropic: effort level (low, medium, high, xhigh, max; empty for the model default)")
		noFallbacks  = flag.Bool("no-fallbacks", false, "anthropic: disable server-side refusal fallbacks")
		rootDir      = flag.String("root", ".", "workspace root; tools cannot escape it")
		dbPath       = flag.String("db", "", `session database (default $XDG_DATA_HOME/harnisch/sessions.db); "off" disables saving`)
		continueLast = flag.Bool("continue", false, "resume the most recent session for this workspace")
		resumeID     = flag.String("resume", "", "resume the session with this ID")
		listSessions = flag.Bool("sessions", false, "list this workspace's sessions and exit")
	)
	flag.Parse()

	var llm provider.Provider
	switch *providerName {
	case "ollama":
		m := *model
		if m == "" {
			m = "qwen3.5:35b"
		}
		llm = ollama.New(*host, m)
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
	} else if *continueLast || *resumeID != "" || *listSessions {
		return errors.New("-continue, -resume and -sessions need the session store (-db is off)")
	}

	ctx := context.Background()
	if *listSessions {
		return printSessions(ctx, st, root.Dir())
	}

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

	registry := tool.NewRegistry()
	for _, t := range []tool.Tool{
		tool.ReadFile{Root: root},
		tool.ListDir{Root: root},
		tool.FindReplaceInFile{Root: root},
		tool.Grep{Root: root},
		tool.CreateFile{Root: root},
	} {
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

	a := &agent.Agent{
		Provider:    llm,
		Tools:       registry,
		Permissions: permissions.NewEngine(root, prompter),
		System:      defaultSystemPrompt,
	}
	if st != nil {
		a.Recorder = recorder
	}
	if resumed != nil {
		a.Resume(resumed)
	}

	fmt.Printf("provider: %s model: %s workspace: %s\n", llm.Name(), llm.Model(), root.Dir())
	fmt.Println("Ctrl-C cancels the current turn; Ctrl-D or /quit exits.")
	if prompter == nil {
		fmt.Println("stdin is not a terminal: tool calls that need approval will be denied.")
	}
	switch {
	case st == nil:
		fmt.Println("session saving is off.")
	case resumed != nil:
		fmt.Printf("resumed session %s (%d messages). Files must be re-read before they can be edited.\n", recorder.id, len(resumed))
	}

	// Signal handling: SIGINT cancels the turn
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	for {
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
		if line == "/usage" {
			fmt.Printf("in=%d out=%d cache_read=%d cache_write=%d\n",
				a.Usage.InputTokens, a.Usage.OutputTokens,
				a.Usage.CacheReadTokens, a.Usage.CacheWriteTokens)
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
		cancel() // always call cancel to avoid context leaks

		if errors.Is(err, permissions.ErrInterrupted) {
			fmt.Println("[interrupted]") // the prompt already ended its line
		}
		fmt.Println()
		if err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "turn failed: ", err)
		}
	}
	return nil
}

// sessionRecorder connects the agent to the store. The session row is created on the first save, so
// starting and quitting without a turn leaves nothing behind.
type sessionRecorder struct {
	store *store.Store
	root  string
	id    string
}

func (r *sessionRecorder) Record(ctx context.Context, firstSeq int, msgs []chat.Message, usage []agent.UsageRecord) error {
	if r.id == "" {
		id, err := r.store.Create(ctx, r.root)
		if err != nil {
			return err
		}
		r.id = id
	}
	rows := make([]store.Usage, len(usage))
	for i, u := range usage {
		rows[i] = store.Usage{
			Provider: u.Provider, Model: u.Model,
			InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
		}
	}
	return r.store.Append(ctx, r.id, firstSeq, msgs, rows)
}

func printSessions(ctx context.Context, st *store.Store, root string) error {
	sessions, err := st.List(ctx, root, 20)
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		fmt.Printf("no saved sessions for %s\n", root)
		return nil
	}
	for _, s := range sessions {
		fmt.Printf("%s  %s  %3d msgs  %s\n", s.ID, s.UpdatedAt.Local().Format("2006-01-02 15:04"), s.Messages, s.Title)
	}
	return nil
}
