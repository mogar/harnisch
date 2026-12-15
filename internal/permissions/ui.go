package permissions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"

	"github.com/mogar/harnisch/internal/lineedit"
)

// ErrInterrupted is returned by TerminalPrompter when the user presses Ctrl-C at the prompt. It wraps
// context.Canceled so callers treat it like any other cancelled turn.
var ErrInterrupted = fmt.Errorf("permission prompt interrupted: %w", context.Canceled)

// LineReader reads one line of user input under a one-off prompt. *lineedit.Reader satisfies it;
// Ctrl-C must be reported as lineedit.ErrInterrupt.
type LineReader interface {
	ReadLineWithPrompt(prompt string) (string, error)
}

// TerminalPrompter asks for approval on an interactive terminal. Prompts are serialized, so concurrent
// tool calls never interleave on screen.
type TerminalPrompter struct {
	in  LineReader
	out io.Writer
	ws  Workspace // optional; flags accesses outside the workspace

	mu sync.Mutex
}

func NewTerminalPrompter(in LineReader, out io.Writer, ws Workspace) *TerminalPrompter {
	return &TerminalPrompter{in: in, out: out, ws: ws}
}

// key is what the user types to pick each choice.
var key = map[Choice]string{
	AllowOnce:     "y",
	AllowSession:  "a",
	AllowRemember: "r",
	Deny:          "n",
}

// Ask shows the request and reads answers until one is valid. Ctrl-C returns ErrInterrupted;
// Ctrl-D denies.
func (p *TerminalPrompter) Ask(ctx context.Context, pr Prompt) (Answer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// The line reader can't be interrupted by ctx, so don't start a prompt for a cancelled turn.
	if err := ctx.Err(); err != nil {
		return Answer{}, err
	}

	p.render(pr)
	for {
		line, err := p.in.ReadLineWithPrompt("allow? ")
		switch {
		case errors.Is(err, lineedit.ErrInterrupt):
			return Answer{}, ErrInterrupted
		case errors.Is(err, io.EOF):
			fmt.Fprintln(p.out)
			return Answer{Choice: Deny}, nil
		case err != nil:
			return Answer{}, err
		}
		if a, ok := parseAnswer(line, pr.Options); ok {
			return a, nil
		}
		fmt.Fprintf(p.out, "Please answer %s.\n", optionKeys(pr.Options))
	}
}

func (p *TerminalPrompter) render(pr Prompt) {
	fmt.Fprintf(p.out, "Allow %s to:\n", pr.Tool)
	if len(pr.Accesses) == 0 {
		fmt.Fprintln(p.out, "  (the tool did not say what it will access)")
	}
	for _, a := range pr.Accesses {
		line := fmt.Sprintf("  %-7s %s", a.Op, printable(a.Path))
		if a.Path != "" && p.ws != nil && !p.ws.Contains(a.Path) {
			line += "  (outside workspace)"
		}
		fmt.Fprintln(p.out, strings.TrimRight(line, " "))
		if a.Detail != "" {
			for _, l := range strings.Split(a.Detail, "\n") {
				fmt.Fprintln(p.out, "    | "+printable(l))
			}
		}
	}

	labels := make([]string, 0, len(pr.Options))
	for _, c := range pr.Options {
		label := c.String()
		if c == Deny {
			label += " (add a reason after n to tell the model why)"
		}
		labels = append(labels, key[c]+" = "+label)
	}
	fmt.Fprintln(p.out, "  "+strings.Join(labels, ", "))
}

// parseAnswer reads "y", "a", "r", or "n [reason]" (and long forms), accepting only offered choices.
func parseAnswer(line string, options []Choice) (Answer, bool) {
	word, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	var choice Choice
	switch strings.ToLower(word) {
	case "y", "yes":
		choice = AllowOnce
	case "a", "always", "session":
		choice = AllowSession
	case "r", "remember":
		choice = AllowRemember
	case "n", "no":
		choice = Deny
	default:
		return Answer{}, false
	}
	for _, c := range options {
		if c == choice {
			a := Answer{Choice: choice}
			if choice == Deny {
				a.Reason = strings.TrimSpace(rest)
			}
			return a, true
		}
	}
	return Answer{}, false
}

func optionKeys(options []Choice) string {
	keys := make([]string, len(options))
	for i, c := range options {
		keys[i] = key[c]
	}
	return strings.Join(keys, ", ")
}

// printable escapes characters that could make text shown in a prompt differ from what will run:
// control characters (carriage returns, terminal escape sequences) and invisible formatting characters
// (zero-width spaces, bidirectional overrides). The text comes from the model, so it can't be trusted
// to display honestly.
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteRune(r)
		case r == unicode.ReplacementChar:
			b.WriteString(`\ufffd`)
		case r < 0x80 && unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
