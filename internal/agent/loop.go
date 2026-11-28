// Implements the core loop for the agent: request, response, tool calls.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/tool"
)

// Authorizer decides whether a prepared tool call may run. *permissions.Engine satisfies it.
type Authorizer interface {
	Authorize(ctx context.Context, tool string, accesses []permissions.Access) (permissions.Verdict, error)
}

type Agent struct {
	Provider    provider.Provider
	Tools       *tool.Registry
	Permissions Authorizer // nil denies every tool call
	System      string
	MaxTurns    int

	Messages []chat.Message
	Usage    provider.Usage // accumulated across the session
}

// Turn sends one user message and runs the loop to completion
func (a *Agent) Turn(ctx context.Context, userText string, out io.Writer) error {
	a.Messages = append(a.Messages, chat.Message{
		Role:   chat.RoleUser,
		Blocks: []chat.Block{chat.Text{Text: userText}},
	})

	maxTurns := a.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 100
	}

	for turn := 0; turn < maxTurns; turn++ {
		assistant, stop, err := a.stream(ctx, out)
		if len(assistant.Blocks) > 0 {
			a.Messages = append(a.Messages, assistant)
		}
		if err != nil {
			a.settleOrphans(assistant, "interrupted by user")
			return err
		}
		switch stop.reason {
		case provider.StopRefusal:
			// The provider discards a refusal's partial output, so nothing was stored.
			if stop.detail != "" {
				return fmt.Errorf("the model declined to respond (%s)", stop.detail)
			}
			return errors.New("the model declined to respond")
		case provider.StopMaxTokens:
			// The final block may be cut off; a tool call's input could be incomplete, so don't run it.
			a.settleOrphans(assistant, "the response hit the output token limit; this tool call may be incomplete and was not run")
			return errors.New("response truncated: hit the output token limit")
		}

		calls := assistant.ToolUses()
		if len(calls) == 0 {
			return nil // no more tool calls, we're done
		}

		results := make([]chat.Block, 0, len(calls))
		var stopErr error
		for _, call := range calls {
			// check cancellation
			if stopErr != nil || ctx.Err() != nil {
				results = append(results, errorResult(call, "cancelled before execution"))
				continue
			}
			var result chat.Block
			result, stopErr = a.execute(ctx, call, out)
			results = append(results, result)
		}

		a.Messages = append(a.Messages, chat.Message{
			Role:   chat.RoleUser,
			Blocks: results,
		})

		if stopErr != nil {
			return stopErr // the user interrupted a permission prompt
		}
		if ctx.Err() != nil {
			return ctx.Err() // cancelled during tool execution
		}
	}
	return fmt.Errorf("max turns exceeded (%d)", maxTurns)
}

// streamStop records why the model stopped.
type streamStop struct {
	reason provider.StopReason
	detail string
}

// stream runs one inference call. Deltas are printed as they arrive; the returned message holds the
// blocks the provider emitted for the finished response.
func (a *Agent) stream(ctx context.Context, out io.Writer) (chat.Message, streamStop, error) {
	msg := chat.Message{
		Role:     chat.RoleAssistant,
		Provider: a.Provider.Name(),
		Model:    a.Provider.Model(),
	}
	var stop streamStop

	var specs []provider.ToolSpec
	for _, t := range a.Tools.All() {
		specs = append(specs, provider.ToolSpec{
			Name:        t.Name(),
			Description: t.Description(),
			Schema:      t.Schema(),
		})
	}

	events, err := a.Provider.Stream(ctx, provider.Request{
		System:   a.System,
		Messages: a.Messages,
		Tools:    specs,
	})
	if err != nil {
		return msg, stop, fmt.Errorf("failed to start stream: %w", err)
	}

	// Text the user has seen. If the stream dies before the provider emits the finished blocks, this is
	// kept so the history matches what was displayed.
	var shown strings.Builder

	// range over channel receives until closed
	for ev := range events {
		switch ev.Kind {
		case provider.EventTextDelta:
			shown.WriteString(ev.Text)
			fmt.Fprint(out, ev.Text) // stream to user on arrival
		case provider.EventThinkingDelta:
			// not displayed yet
		case provider.EventBlock:
			msg.Blocks = append(msg.Blocks, ev.Block)
		case provider.EventUsage:
			a.Usage.InputTokens += ev.Usage.InputTokens
			a.Usage.OutputTokens += ev.Usage.OutputTokens
			a.Usage.CacheReadTokens += ev.Usage.CacheReadTokens
			a.Usage.CacheWriteTokens += ev.Usage.CacheWriteTokens
		case provider.EventDone:
			stop = streamStop{reason: ev.Stop, detail: ev.Text}
			if ev.Model != "" {
				msg.Model = ev.Model // e.g. a fallback model served the response
			}
		case provider.EventError:
			err = ev.Err
		}
	}

	if err == nil {
		err = ctx.Err() // surface early cancellation
	}
	if err != nil && len(msg.Blocks) == 0 && shown.Len() > 0 {
		msg.Blocks = append(msg.Blocks, chat.Text{Text: shown.String()})
	}
	return msg, stop, err
}

// execute prepares, authorizes, and runs one tool call. Failures are reported to the model in the
// returned block; a non-nil error means the turn should stop (the permission prompt was interrupted).
func (a *Agent) execute(ctx context.Context, call chat.ToolUse, out io.Writer) (chat.Block, error) {
	fmt.Fprintf(out, "\n[tool call: %s %s]\n", call.Name, compact(call.Input))

	t, ok := a.Tools.Get(call.Name)
	if !ok {
		return errorResult(call, fmt.Sprintf("tool %s not found in %s", call.Name, a.toolNames())), nil
	}

	prepared, err := t.Prepare(call.Input)
	if err != nil {
		return errorResult(call, fmt.Sprintf("tool %s rejected input: %v", call.Name, err)), nil
	}

	if a.Permissions == nil {
		return errorResult(call, "no permissions engine configured; tool calls are disabled"), nil
	}
	verdict, err := a.Permissions.Authorize(ctx, call.Name, prepared.Accesses())
	if err != nil {
		return errorResult(call, "cancelled while awaiting permission"), err
	}
	if !verdict.Allowed {
		fmt.Fprintln(out, "[denied]")
		return errorResult(call, verdict.Message), nil
	}

	result, err := prepared.Run(ctx)
	if err != nil {
		return errorResult(call, fmt.Sprintf("tool %s execution failed: %v", call.Name, err)), nil
	}

	return chat.ToolResult{
		ID:      call.ID,
		Name:    call.Name,
		Content: tool.Truncate(result),
	}, nil
}

// settleOrphans guarantees every tool call has a tool result. This is necessary for some models.
func (a *Agent) settleOrphans(assistant chat.Message, reason string) {
	calls := assistant.ToolUses()
	if len(calls) == 0 {
		return
	}
	results := make([]chat.Block, 0, len(calls))
	for _, c := range calls {
		results = append(results, errorResult(c, reason))
	}
	a.Messages = append(a.Messages, chat.Message{Role: chat.RoleUser, Blocks: results})
}

func errorResult(call chat.ToolUse, msg string) chat.ToolResult {
	return chat.ToolResult{
		ID:      call.ID,
		Name:    call.Name,
		Content: "Error: " + msg,
		IsError: true,
	}
}

func (a *Agent) toolNames() string {
	var names []string
	for _, t := range a.Tools.All() {
		names = append(names, t.Name())
	}
	return strings.Join(names, ", ")
}

func compact(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}

	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	s := buf.String()
	// TODO: better length handling here?
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s

}
