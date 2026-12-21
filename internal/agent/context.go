package agent

import (
	"fmt"
	"math"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
)

// Context window accounting. Providers report how many tokens a request used only after it has been
// sent, and Ollama silently drops the oldest messages of a prompt that doesn't fit, so the size of the
// next request has to be estimated before sending it. The estimate converts the request's size in bytes
// to tokens at the rate the provider's last report showed. Before any report the rate is a guess that
// errs towards too many tokens.

// defaultBytesPerToken is the guess used before a request has been measured. Code and JSON run at
// about 3-4 bytes per token for current tokenizers; the low end overestimates rather than under.
const defaultBytesPerToken = 3.0

// A measured rate outside these bounds means the provider didn't count the whole prompt (e.g. it left
// out tokens it had cached), so the measurement is ignored.
const (
	minBytesPerToken = 1.0
	maxBytesPerToken = 8.0
)

// messageOverhead approximates the bytes of role markers and block framing each message adds.
const messageOverhead = 16

// contextMeter estimates the token size of requests from measurements of earlier ones. The rate
// describes the model's tokenizer and the mix of content, so it carries over to a new conversation.
type contextMeter struct {
	bytesPerToken float64 // 0 until a request has been measured
}

// observe records the provider's report for a request of reqBytes bytes.
func (m *contextMeter) observe(reqBytes int, u provider.Usage) {
	prompt := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	if prompt <= 0 || reqBytes <= 0 {
		return
	}
	if rate := float64(reqBytes) / float64(prompt); rate >= minBytesPerToken && rate <= maxBytesPerToken {
		m.bytesPerToken = rate
	}
}

// estimate returns the approximate token size of a request of reqBytes bytes.
func (m *contextMeter) estimate(reqBytes int) int {
	rate := m.bytesPerToken
	if rate == 0 {
		rate = defaultBytesPerToken
	}
	return int(math.Ceil(float64(reqBytes) / rate))
}

// requestBytes approximates the size of a request as the model sees it.
func requestBytes(system string, tools []provider.ToolSpec, msgs []chat.Message) int {
	n := len(system)
	for _, t := range tools {
		n += len(t.Name) + len(t.Description) + len(t.Schema)
	}
	for _, m := range msgs {
		n += messageBytes(m)
	}
	return n
}

func messageBytes(m chat.Message) int {
	n := messageOverhead
	for _, b := range m.Blocks {
		switch b := b.(type) {
		case chat.Text:
			n += len(b.Text)
		case chat.Thinking:
			n += len(b.Text) // Raw holds a signature, which isn't text the model reads
		case chat.ToolUse:
			n += len(b.ID) + len(b.Name) + len(b.Input)
		case chat.ToolResult:
			n += len(b.ID) + len(b.Name) + len(b.Content)
		case chat.Opaque:
			n += len(b.Raw)
		}
	}
	return n
}

// requestMessages returns the history as a request carries it when the current turn starts at message
// start of the window (see window): the output of trimmed tool calls is replaced with a note (see trim),
// and for a provider whose model uses thinking only from the current turn, earlier thinking is left out.
// The stored history keeps everything.
func (a *Agent) requestMessages(start int) []chat.Message {
	msgs := a.window()
	dropThinking := a.Provider.Capabilities().CurrentThinkingOnly
	if !dropThinking && len(a.trimmed) == 0 {
		return msgs
	}
	out := make([]chat.Message, 0, len(msgs))
	for i, m := range msgs {
		dropHere := dropThinking && i < start && m.Role == chat.RoleAssistant
		if !dropHere && !a.hasTrimmed(m) {
			out = append(out, m)
			continue
		}
		signed := hasSignedBlocks(m)
		kept := m
		kept.Blocks = make([]chat.Block, 0, len(m.Blocks))
		for _, b := range m.Blocks {
			switch b := b.(type) {
			case chat.Thinking:
				if !dropHere {
					kept.Blocks = append(kept.Blocks, b)
				}
			case chat.ToolResult:
				if a.trimmed[b.ID] {
					b.Content = trimmedResult
				}
				kept.Blocks = append(kept.Blocks, b)
			case chat.ToolUse:
				if a.trimmed[b.ID] && !signed {
					b.Input = shortenInput(b.Input)
				}
				kept.Blocks = append(kept.Blocks, b)
			default:
				kept.Blocks = append(kept.Blocks, b)
			}
		}
		if len(kept.Blocks) > 0 { // a response that was only thinking leaves nothing to send
			out = append(out, kept)
		}
	}
	return out
}

// hasTrimmed reports whether m holds a tool call or result that has been trimmed.
func (a *Agent) hasTrimmed(m chat.Message) bool {
	if len(a.trimmed) == 0 {
		return false
	}
	for _, b := range m.Blocks {
		switch b := b.(type) {
		case chat.ToolUse:
			if a.trimmed[b.ID] {
				return true
			}
		case chat.ToolResult:
			if a.trimmed[b.ID] {
				return true
			}
		}
	}
	return false
}

// currentTurnStart returns the index of the user's last message: the last user message with text, as
// opposed to one carrying only tool results. With none, the whole history is the current turn.
func currentTurnStart(msgs []chat.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != chat.RoleUser {
			continue
		}
		for _, b := range msgs[i].Blocks {
			if _, ok := b.(chat.Text); ok {
				return i
			}
		}
	}
	return 0
}

// ContextUse is how full the model's context window is.
type ContextUse struct {
	Tokens int // the approximate size of the conversation so far, as the next request would carry it
	Limit  int // the most a request may hold; 0 if unknown
}

// String formats the use as e.g. "12.3k of 24.6k tokens (50%)".
func (u ContextUse) String() string {
	if u.Limit <= 0 {
		return fmt.Sprintf("about %s tokens (the model's limit is unknown)", kilo(u.Tokens))
	}
	return fmt.Sprintf("%s of %s tokens (%d%%)", kilo(u.Tokens), kilo(u.Limit), u.Tokens*100/u.Limit)
}

func kilo(n int) string {
	if n < 1000 {
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("%.1fk", float64(n)/1000)
}

// ContextUse estimates how much of the context window the conversation fills. It is meant for between
// turns, so the next request starts a new turn and all the thinking so far counts as earlier.
func (a *Agent) ContextUse() ContextUse {
	return ContextUse{
		Tokens: a.meter.estimate(requestBytes(a.System, a.toolSpecs(), a.requestMessages(len(a.window())))),
		Limit:  a.Provider.Capabilities().MaxInputTokens,
	}
}

// checkFits returns an error wrapping provider.ErrContextWindow if a request of reqBytes bytes is
// likely too big to send.
func (a *Agent) checkFits(reqBytes int) error {
	limit := a.Provider.Capabilities().MaxInputTokens
	if limit <= 0 {
		return nil
	}
	if est := a.meter.estimate(reqBytes); est > limit {
		return fmt.Errorf("%w (the request would be about %s tokens; the limit is %s)", provider.ErrContextWindow, kilo(est), kilo(limit))
	}
	return nil
}
