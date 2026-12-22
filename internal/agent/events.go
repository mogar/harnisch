package agent

import "github.com/mogar/harnisch/internal/chat"

// EventKind says what an Event reports.
type EventKind int

const (
	// EventText is part of the model's reply, as it streams (Text).
	EventText EventKind = iota
	// EventThinking is part of the model's reasoning, as it streams (Text).
	EventThinking
	// EventToolCall: the model asked to run a tool (Call). It is about to be checked and run.
	EventToolCall
	// EventToolResult is the outcome of a call reported by EventToolCall (Call, Result, Denied), whether
	// it ran, failed or was refused.
	EventToolResult
	// EventContext reports something done to make the conversation fit the context window, such as
	// removing old tool output or summarizing (Text).
	EventContext
	// EventWarning is something the user should know that doesn't stop the turn (Text).
	EventWarning
)

// Event is something that happened during a turn or a compaction, for a frontend to show. Events
// carry text exactly as the model, tools or provider produced it: a frontend must escape it for its
// medium (for a terminal, with termsafe) before showing it.
type Event struct {
	Kind   EventKind
	Text   string          // EventText, EventThinking, EventContext, EventWarning
	Call   chat.ToolUse    // EventToolCall, EventToolResult
	Result chat.ToolResult // EventToolResult: what the model is sent
	Denied bool            // EventToolResult: the user or the policy refused the call
	// Agent is the label of the subagent the event comes from, or "" for the main agent. The model wrote
	// it, so it too must be escaped.
	Agent string
}

// emit reports an event to the frontend, if there is one.
func (a *Agent) emit(e Event) {
	if a.Events != nil {
		a.Events(e)
	}
}

// emitText reports an event of a kind that carries only Text.
func (a *Agent) emitText(kind EventKind, text string) {
	a.emit(Event{Kind: kind, Text: text})
}
