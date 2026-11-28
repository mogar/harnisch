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
	"github.com/mogar/harnisch/internal/lineedit"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/provider/anthropic"
	"github.com/mogar/harnisch/internal/provider/ollama"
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

	fmt.Printf("provider: %s model: %s workspace: %s\n", llm.Name(), llm.Model(), root.Dir())
	fmt.Println("Ctrl-C cancels the current turn; Ctrl-D or /quit exits.")
	if prompter == nil {
		fmt.Println("stdin is not a terminal: tool calls that need approval will be denied.")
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
