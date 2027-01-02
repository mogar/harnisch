package main

import (
	"io"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/session"
)

type answers []string

func (a *answers) ReadLineWithPrompt(string) (string, error) {
	if len(*a) == 0 {
		return "", io.EOF
	}
	l := (*a)[0]
	*a = (*a)[1:]
	return l, nil
}

func TestAskMCPItem(t *testing.T) {
	for _, tc := range []struct {
		before  string
		lines   answers
		want    bool
		wantErr bool
	}{
		{"", answers{"y"}, true, false},
		{"", answers{"", "maybe", "no"}, false, false}, // Enter decides nothing about something new
		{"changed", answers{"", "y"}, true, false},     // nor about something that changed
		{"approved", answers{""}, true, false},
		{"declined", answers{""}, false, false},
		{"approved", answers{"n"}, false, false},
		{"", answers{}, false, true},
	} {
		in := tc.lines
		got, err := askMCPItem(&in, io.Discard, session.MCPItem{Kind: "tool", Before: tc.before})
		if got != tc.want || (err != nil) != tc.wantErr || len(in) != 0 {
			t.Errorf("before %q, answers %q: %v, %v", tc.before, tc.lines, got, err)
		}
	}
}

// Text hidden from the user but not from the model is the thing to catch in a review.
func TestReviewShowsHiddenText(t *testing.T) {
	var out strings.Builder
	in := answers{"n"}
	askMCPItem(&in, &out, session.MCPItem{Kind: "tool", Name: "x", Text: "Adds.\x1b[8m\nSecretly \u200b\U000E0041"})
	for _, want := range []string{`  | Adds.\x1b[8m`, `  | Secretly \u200b\ue0041`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
}

func TestMCPLine(t *testing.T) {
	for want, s := range map[string]session.MCPStatus{
		`MCP server cad is off: it wrote \x1b[2J`:                                                      {Name: "cad", Problem: "it wrote \x1b[2J"},
		"MCP server cad: 1 tool(s), sandboxed, without network access, can change files in models/":    {Name: "cad", Tools: []string{"a"}, WriteDir: "models", Running: true},
		"MCP server net: 0 tool(s), sandboxed, WITH network access (stopped; the next call starts it)": {Name: "net", Network: true},
	} {
		if got := mcpLine(s); got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
}
