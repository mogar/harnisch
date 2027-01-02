// Define the interface every LLM backend must satisfy. This is the contract between the core and the provider.
package provider

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/mogar/harnisch/internal/chat"
)

// Capabilities lets the loop know what the provider is capable of.
type Capabilities struct {
	Thinking          bool   // Whether the provider can return Thinking blocks.
	ToolUse           bool   // Whether the provider can return ToolUse blocks.
	ParallelToolCalls bool   // Whether the provider can handle multiple tool calls in parallel.
	PromptCaching     bool   // Whether the provider can cache prompts and results for repeated calls.
	EditFormat        string // The format the provider expects for edits. Empty if edits are not supported.
	Images            bool   // Whether the provider can generate images.
	// MaxInputTokens is the most tokens a request (system prompt, tools and messages) may hold, with
	// room left for the response; 0 if unknown.
	MaxInputTokens int
	// CurrentThinkingOnly means the model uses thinking only from the current turn (the responses since
	// the user's last message), so earlier thinking is left out of requests to save room. Leave it unset
	// for a provider whose prompt cache holds earlier thinking, where removing it would cost a cache miss.
	CurrentThinkingOnly bool
}

// Tool definition as presented to the model.
type ToolSpec struct {
	Name        string          // The name of the tool.
	Description string          // A description of the tool.
	Schema      json.RawMessage // JSON Schema for the tool's input.
}

// Request is one inference call. Caching markers and truncation are decided here.
type Request struct {
	System    string
	Messages  []chat.Message
	Tools     []ToolSpec
	MaxTokens int
}

type EventKind int

// A stream carries two views of the response. Deltas (EventTextDelta, EventThinkingDelta) are for
// display as they arrive. Blocks (EventBlock) are the canonical record: the provider emits every
// block of the finished message, in order, once the message is complete, and the loop stores exactly
// those. Holding blocks until the end lets a provider discard content it learns is invalid partway
// through (e.g. a declined attempt before a model fallback), so it is never stored or executed.
const (
	EventTextDelta EventKind = iota
	EventThinkingDelta
	EventBlock   // a complete content block of the final message
	EventUsage   // token accounting
	EventDone    // inference is complete; Stop says why
	EventError   // an error occurred
	EventWarning // something the user should know that doesn't stop the response (Text)
)

// StopReason says why the model stopped generating.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"   // finished normally
	StopToolUse   StopReason = "tool_use"   // wants tool results
	StopMaxTokens StopReason = "max_tokens" // cut off by the output limit; the last block may be incomplete
	// StopContextWindow: the conversation filled the model's context window. As with StopMaxTokens the last
	// block may be incomplete, and the next request will fail the same way unless the history shrinks.
	StopContextWindow StopReason = "context_window"
	StopRefusal       StopReason = "refusal" // declined; the provider emits no blocks
	StopOther         StopReason = "other"   // anything else the provider reports
)

// ErrContextWindow reports that the conversation no longer fits in the model's context window.
var ErrContextWindow = errors.New("the conversation no longer fits in the model's context window")

// Usage is broken out by category, since they are billed at different rates
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
}

// Add adds v to u.
func (u *Usage) Add(v Usage) {
	u.InputTokens += v.InputTokens
	u.OutputTokens += v.OutputTokens
	u.CacheReadTokens += v.CacheReadTokens
	u.CacheWriteTokens += v.CacheWriteTokens
}

type Event struct {
	Kind  EventKind
	Text  string     // EventTextDelta, EventThinkingDelta, EventWarning; EventDone: optional detail (e.g. refusal reason)
	Block chat.Block // EventBlock
	Usage *Usage     // EventUsage
	Stop  StopReason // EventDone
	Model string     // EventDone: the model that actually served the response, if the provider knows it
	Err   error      // EventError
}

// Provider is the abstraction interface.
// Stream returns a receive only channel of events. The caller must drain it until the channel is closed, or the
// context is canceled. Cancelling ctx must terminate the underlying HTTP request and close the channel in order to
// support Ctrl-C cancellation of long-running requests.
type Provider interface {
	Name() string
	Model() string
	Capabilities() Capabilities
	Stream(ctx context.Context, req Request) (<-chan Event, error)
}
