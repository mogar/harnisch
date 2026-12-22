package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/session"
	"github.com/mogar/harnisch/internal/termsafe"
)

// renderer shows the agent's events in the terminal. Events carry text as the model, tools or provider
// produced it, which can include terminal escape sequences (the model can echo anything it read), so
// everything is escaped here: termsafe.Text for prose, termsafe.Strict for names and inputs the user
// must be able to judge exactly.
type renderer struct {
	out     io.Writer
	midLine bool // the last thing written didn't end its line
}

func newRenderer(out io.Writer) *renderer {
	return &renderer{out: out}
}

// event shows one event. It has the signature of agent.Agent.Events.
//
// A subagent's events are indented under the call that started it. Its text isn't shown: its reply goes
// to the main agent, which tells the user what matters.
func (r *renderer) event(e agent.Event) {
	indent := ""
	if e.Agent != "" {
		indent = "  "
	}
	switch e.Kind {
	case agent.EventText:
		if e.Agent == "" {
			r.write(termsafe.Text(e.Text))
		}
	case agent.EventThinking:
		// not shown yet
	case agent.EventToolCall:
		if desc, mode, ok := session.SubagentCall(e.Call); ok {
			r.line(indent + fmt.Sprintf("[subagent (%s): %s]", termsafe.Strict(mode), termsafe.Strict(desc)))
			return
		}
		r.line(indent + fmt.Sprintf("[tool call: %s %s]", termsafe.Strict(e.Call.Name), termsafe.Strict(clipJSON(e.Call.Input))))
	case agent.EventToolResult:
		_, _, sub := session.SubagentCall(e.Call)
		switch {
		case e.Denied:
			r.line(indent + "[denied]")
		case sub && e.Result.IsError:
			r.line(indent + "[subagent failed]")
		case sub:
			r.line(indent + "[subagent done]")
		}
	case agent.EventContext:
		r.line(indent + "[context: " + termsafe.Text(e.Text) + "]")
	case agent.EventWarning:
		r.line(indent + "[warning: " + termsafe.Text(e.Text) + "]")
	}
}

// warning shows a warning, from the agent or from elsewhere (e.g. the bash tool).
func (r *renderer) warning(msg string) {
	r.line("[warning: " + termsafe.Text(msg) + "]")
}

// write writes already-escaped text, keeping track of whether it ended its line.
func (r *renderer) write(s string) {
	if s == "" {
		return
	}
	fmt.Fprint(r.out, s)
	r.midLine = !strings.HasSuffix(s, "\n")
}

// line writes already-escaped text as a line of its own, starting a new line first if needed.
func (r *renderer) line(s string) {
	if r.midLine {
		fmt.Fprintln(r.out)
	}
	fmt.Fprintln(r.out, s)
	r.midLine = false
}

// clipJSONMax is the most bytes of a tool call's input shown.
const clipJSONMax = 120

// clipJSON returns raw JSON on one line, cut to clipJSONMax bytes.
func clipJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	var buf bytes.Buffer
	s := string(raw)
	if err := json.Compact(&buf, raw); err == nil {
		s = buf.String()
	}
	if len(s) <= clipJSONMax {
		return s
	}
	cut := clipJSONMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
