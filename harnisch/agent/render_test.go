package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
)

func render(events ...agent.Event) string {
	var out bytes.Buffer
	r := newRenderer(&out)
	for _, e := range events {
		r.event(e)
	}
	return out.String()
}

func text(s string) agent.Event { return agent.Event{Kind: agent.EventText, Text: s} }

func call(name, input string) chat.ToolUse {
	return chat.ToolUse{ID: "c1", Name: name, Input: json.RawMessage(input)}
}

func TestRenderTurn(t *testing.T) {
	c := call("read_file", `{ "path": "a.go" }`)
	got := render(
		text("Let me "), text("look."),
		agent.Event{Kind: agent.EventThinking, Text: "not shown"},
		agent.Event{Kind: agent.EventToolCall, Call: c},
		agent.Event{Kind: agent.EventToolResult, Call: c, Result: chat.ToolResult{Content: "1: package main"}},
		agent.Event{Kind: agent.EventToolCall, Call: call("bash", `{"command":"rm -rf /"}`)},
		agent.Event{Kind: agent.EventToolResult, Denied: true},
		agent.Event{Kind: agent.EventContext, Text: "removed the output of 1 earlier tool call(s) to make room"},
		text("Done.\n"),
		agent.Event{Kind: agent.EventWarning, Text: "careful"},
	)
	want := "Let me look.\n" + // a bracketed line starts on a line of its own...
		"[tool call: read_file {\"path\":\"a.go\"}]\n" + // ...the result of a call that ran isn't shown...
		"[tool call: bash {\"command\":\"rm -rf /\"}]\n" + // ...and there is no blank line between them
		"[denied]\n" +
		"[context: removed the output of 1 earlier tool call(s) to make room]\n" +
		"Done.\n" +
		"[warning: careful]\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The model can echo anything it read, including escape sequences that would rewrite the screen or
// the clipboard, so nothing reaches the terminal raw.
func TestRenderEscapes(t *testing.T) {
	got := render(
		text("hi \x1b]52;c;cGF5bG9hZA==\x07 there\n"),
		agent.Event{Kind: agent.EventWarning, Text: "careful\x1b[2J"},
		agent.Event{Kind: agent.EventContext, Text: "could not summarize: \x1b[31mred"},
		agent.Event{Kind: agent.EventToolCall, Call: call("evil\u202e", `{"path":"a\u200b.go"}`)},
	)
	if strings.ContainsAny(got, "\x1b\x07\u202e\u200b") {
		t.Errorf("raw control or invisible characters reached the terminal: %q", got)
	}
	for _, want := range []string{`\x1b]52`, "[warning: careful", "[context: could not summarize", "[tool call: evil"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q: %q", want, got)
		}
	}
}

func TestClipJSON(t *testing.T) {
	if got := clipJSON(nil); got != "{}" {
		t.Errorf("clipJSON(nil) = %q", got)
	}
	if got := clipJSON(json.RawMessage("not json")); got != "not json" {
		t.Errorf("invalid JSON = %q", got)
	}
	long := json.RawMessage(`{"text":"` + strings.Repeat("é", 100) + `"}`)
	got := clipJSON(long)
	if !strings.HasSuffix(got, "...") || len(got) > clipJSONMax+3 || !utf8.ValidString(got) {
		t.Errorf("clipJSON(long) = %q (%d bytes)", got, len(got))
	}
}
