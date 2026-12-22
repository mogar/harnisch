package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/mogar/harnisch/internal/agent"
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
func (r *renderer) event(e agent.Event) {
	switch e.Kind {
	case agent.EventText:
		r.write(termsafe.Text(e.Text))
	case agent.EventThinking:
		// not shown yet
	case agent.EventToolCall:
		r.line(fmt.Sprintf("[tool call: %s %s]", termsafe.Strict(e.Call.Name), termsafe.Strict(clipJSON(e.Call.Input))))
	case agent.EventToolResult:
		if e.Denied {
			r.line("[denied]")
		}
	case agent.EventContext:
		r.line("[context: " + termsafe.Text(e.Text) + "]")
	case agent.EventWarning:
		r.warning(e.Text)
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
