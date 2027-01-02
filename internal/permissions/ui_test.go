package permissions

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/lineedit"
)

// line is one scripted ReadLineWithPrompt result.
type line struct {
	text string
	err  error
}

type scriptedReader struct {
	t     *testing.T
	lines []line
	reads int
}

func (r *scriptedReader) ReadLineWithPrompt(prompt string) (string, error) {
	r.reads++
	if len(r.lines) == 0 {
		r.t.Fatal("unexpected read")
	}
	l := r.lines[0]
	r.lines = r.lines[1:]
	return l.text, l.err
}

func ask(t *testing.T, pr Prompt, lines ...line) (Answer, error, string, *scriptedReader) {
	t.Helper()
	var out strings.Builder
	r := &scriptedReader{t: t, lines: lines}
	p := NewTerminalPrompter(r, &out, dirWorkspace(ws))
	a, err := p.Ask(context.Background(), pr)
	return a, err, out.String(), r
}

var writePrompt = Prompt{Tool: "create_file", Accesses: []Access{write(insideFile)}, Options: []Choice{AllowOnce, AllowSession, AllowRemember, Deny}}

func TestTerminalPrompterAnswers(t *testing.T) {
	tests := []struct {
		input string
		want  Answer
	}{
		{"y", Answer{Choice: AllowOnce}},
		{"  YES  ", Answer{Choice: AllowOnce}},
		{"a", Answer{Choice: AllowSession}},
		{"r", Answer{Choice: AllowRemember}},
		{"remember", Answer{Choice: AllowRemember}},
		{"n", Answer{Choice: Deny}},
		{"n   put it in docs/ instead ", Answer{Choice: Deny, Reason: "put it in docs/ instead"}},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err, _, _ := ask(t, writePrompt, line{text: tt.input})
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("answer = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestTerminalPrompterRetriesInvalidInput(t *testing.T) {
	// "a" isn't offered for an outside access, and blank or unknown input must not pick a default.
	pr := Prompt{Tool: "read_file", Accesses: []Access{read(outsideFile)}, Options: onceOrDeny}
	got, err, out, r := ask(t, pr, line{text: ""}, line{text: "maybe"}, line{text: "a"}, line{text: "y"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Choice != AllowOnce || r.reads != 4 {
		t.Errorf("answer = %+v after %d reads, want allow once after 4", got, r.reads)
	}
	if n := strings.Count(out, "Please answer y, n."); n != 3 {
		t.Errorf("got %d retry hints, want 3:\n%s", n, out)
	}
}

func TestTerminalPrompterRendering(t *testing.T) {
	pr := Prompt{Tool: "grep", Accesses: []Access{read(insideFile), read(outsideFile), {Op: OpExec}}, Options: onceOrDeny}
	_, _, out, _ := ask(t, pr, line{text: "n"})

	for _, want := range []string{
		"Allow grep to:",
		"read    " + insideFile + "\n",
		"read    " + outsideFile + "  (outside workspace)",
		"exec\n",
		"y = allow once, n = deny",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "a = ") {
		t.Errorf("session option shown when not offered:\n%s", out)
	}

	_, _, out, _ = ask(t, writePrompt, line{text: "n"})
	if !strings.Contains(out, "y = allow once, a = allow for session, r = remember for this workspace, n = deny") {
		t.Errorf("session option missing:\n%s", out)
	}
}

func TestTerminalPrompterInterrupt(t *testing.T) {
	_, err, _, _ := ask(t, writePrompt, line{err: lineedit.ErrInterrupt})
	if !errors.Is(err, ErrInterrupted) || !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want ErrInterrupted wrapping context.Canceled", err)
	}
}

func TestTerminalPrompterEOFDenies(t *testing.T) {
	got, err, _, _ := ask(t, writePrompt, line{err: io.EOF})
	if err != nil || got.Choice != Deny {
		t.Errorf("got (%+v, %v), want deny", got, err)
	}
}

func TestTerminalPrompterCancelledContext(t *testing.T) {
	r := &scriptedReader{t: t}
	p := NewTerminalPrompter(r, io.Discard, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Ask(ctx, writePrompt); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if r.reads != 0 {
		t.Error("prompted despite a cancelled context")
	}
}

func TestLineeditReaderIsLineReader(t *testing.T) {
	var _ LineReader = (*lineedit.Reader)(nil)
}

func TestTerminalPrompterShowsDetailSafely(t *testing.T) {
	cmd := "rm -rf build\nls\rgo test ./...\x1b[2K\u202egnp.exe"
	pr := Prompt{Tool: "bash", Accesses: []Access{{Op: OpExec, Path: ws, Detail: cmd}}, Options: onceOrDeny}
	_, _, out, _ := ask(t, pr, line{text: "n"})
	for _, want := range []string{
		"exec    " + ws + "\n",
		"    | rm -rf build\n",
		`    | ls\x0dgo test ./...\x1b[2K\u202egnp.exe` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.ContainsAny(out, "\r\x1b\u202e") {
		t.Errorf("raw control or formatting characters reached the terminal: %q", out)
	}
}

// A message typed or pasted too early must not count as an approval because of its first word.
func TestTerminalPrompterRejectsMessagesAsApprovals(t *testing.T) {
	got, err, _, r := ask(t, writePrompt, line{text: "a quick question first"}, line{text: "yes but only the first"},
		line{text: "r u sure?"}, line{text: "no thanks"})
	if err != nil || r.reads != 4 || got != (Answer{Choice: Deny, Reason: "thanks"}) {
		t.Errorf("answer = %+v, %v after %d reads", got, err, r.reads)
	}
}

func TestTerminalPrompterShowsPreview(t *testing.T) {
	a := write(insideFile)
	a.Preview = "(new file)\n+ ok\n+ \x1b[2Khidden"
	pr := Prompt{Tool: "create_file", Accesses: []Access{a}, Options: onceOrDeny}
	_, _, out, _ := ask(t, pr, line{text: "n"})
	if want := "write   " + insideFile + "\n    | (new file)\n    | + ok\n    | + \\x1b[2Khidden\n  y = "; !strings.Contains(out, want) {
		t.Errorf("output missing %q:\n%s", want, out)
	}

	// The path is repeated after a preview that may have pushed it off the screen.
	pr.Accesses[0].Preview = strings.Repeat("+ x\n", 50)
	_, _, out, _ = ask(t, pr, line{text: "n"})
	if strings.Count(out, insideFile) != 2 {
		t.Errorf("path not repeated:\n%s", out)
	}
}
