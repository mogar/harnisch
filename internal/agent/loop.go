// Implements the core loop for the agent: request, response, tool calls.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// UsageRecord is the token accounting for one inference call.
type UsageRecord struct {
	Provider string
	Model    string // the model that served the call, which may differ from the one requested
	provider.Usage
}

// Recorder persists the conversation as it grows. Record stores msgs as messages firstSeq onwards,
// together with usage, atomically; on error nothing is stored and the same range is retried later.
type Recorder interface {
	Record(ctx context.Context, firstSeq int, msgs []chat.Message, usage []UsageRecord) error
}

// AuditRecord is one permission decision about a tool call.
type AuditRecord struct {
	ToolUseID string
	Tool      string
	Input     json.RawMessage // as the model sent it
	Accesses  []permissions.Access
	Verdict   permissions.Verdict
}

// ErrNotAudited is wrapped by the error that stops a turn because a permission decision couldn't be
// written to the audit log.
var ErrNotAudited = errors.New("writing audit log")

// Auditor writes permission decisions to a durable log. Audit is called after every decision and
// before the tool runs; if it fails, the tool doesn't run.
type Auditor interface {
	Audit(ctx context.Context, r AuditRecord) error
}

type Agent struct {
	Provider    provider.Provider
	Tools       *tool.Registry
	Permissions Authorizer // nil denies every tool call
	System      string
	MaxTurns    int
	// MaxResultBytes caps each tool result (see tool.ResultLimit); 0 means tool.MaxResultBytes.
	MaxResultBytes int
	// ForgetOutputs, if set, is called with the IDs of tool calls whose output has been trimmed from
	// the conversation, so the tools stop counting on the model having seen it (see tool.Root.ForgetCalls).
	ForgetOutputs func(ids []string)
	Recorder      Recorder // nil keeps the session in memory only
	Auditor       Auditor  // nil keeps no audit log
	// Events, if set, is told what happens during a turn or a compaction, as it happens, so a frontend
	// can show it. It is called on the goroutine running the turn; the turn waits while it runs.
	Events func(Event)

	Messages []chat.Message
	Usage    provider.Usage // accumulated across the session

	saved        int             // Messages[:saved] have been recorded
	pendingUsage []UsageRecord   // usage not yet recorded
	meter        contextMeter    // estimates the size of requests
	trimmed      map[string]bool // IDs of tool calls whose output is left out of requests
	// trimmedAt maps each trimmed call's tool and input (callKey) to len(Messages) when it was trimmed,
	// so a later call with the same key is known to re-run it (see trimmedRepeats).
	trimmedAt map[string]int
}

// Resume continues a stored session. Its messages are already recorded.
func (a *Agent) Resume(msgs []chat.Message) {
	a.Messages = msgs
	a.saved = len(msgs)
}

// Reset starts a new conversation: the next message is the first of a new session. Messages not yet
// recorded are dropped.
func (a *Agent) Reset() {
	a.Messages = nil
	a.Usage = provider.Usage{}
	a.saved = 0
	a.pendingUsage = nil
	a.trimmed = nil
	a.trimmedAt = nil
}

// flush records everything since the last successful flush. It runs even when ctx was cancelled,
// since an interrupted turn is still part of the history.
func (a *Agent) flush(ctx context.Context) error {
	if a.Recorder == nil || (a.saved == len(a.Messages) && len(a.pendingUsage) == 0) {
		return nil
	}
	if err := a.Recorder.Record(context.WithoutCancel(ctx), a.saved, a.Messages[a.saved:], a.pendingUsage); err != nil {
		return err
	}
	a.saved = len(a.Messages)
	a.pendingUsage = nil
	return nil
}

// Turn sends one user message and runs the loop to completion. Each loop step (the model's response
// plus its tool results) is recorded as one unit, so a crash never stores a tool call without its
// result.
func (a *Agent) Turn(ctx context.Context, userText string) (err error) {
	defer func() {
		if ferr := a.flush(ctx); ferr != nil {
			err = errors.Join(err, fmt.Errorf("saving session: %w", ferr))
		}
	}()

	a.Messages = append(a.Messages, chat.Message{
		Role:   chat.RoleUser,
		Blocks: []chat.Block{chat.Text{Text: userText}},
	})
	userMsg := len(a.Messages) - 1

	maxTurns := a.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 100
	}

	retried := false // whether this step has been retried after compacting
	for turn := 0; turn < maxTurns; turn++ {
		// Afresh for each request: what a tool says of itself can change when a call ends auto-approval.
		specs := a.toolSpecs()
		if err := a.makeRoom(ctx, specs); err != nil {
			return err
		}
		assistant, stop, err := a.stream(ctx, specs)

		var notSent *notSentError
		unsent := errors.As(err, &notSent)
		overflow := unsent || stop.reason == provider.StopContextWindow ||
			(err != nil && errors.Is(err, provider.ErrContextWindow))
		if overflow && !retried && ctx.Err() == nil {
			retried = true
			a.emitText(EventContext, "the conversation doesn't fit in the context window")
			if a.compactToRetry(ctx) {
				// Send the step again. A response cut off by the full window is dropped: it was shown,
				// but it may be incomplete, and keeping it would leave less room for the retry.
				turn--
				continue
			}
		}
		if unsent && turn == 0 {
			// The model never saw this message. Drop it, so the user can send something shorter, or
			// start over, without it taking up room.
			a.dropMessage(userMsg)
			return fmt.Errorf("%w; your message was not sent", err)
		}
		if len(assistant.Blocks) > 0 {
			a.Messages = append(a.Messages, assistant)
		}
		if err != nil {
			reason := "the response failed before this tool call could run"
			if ctx.Err() != nil {
				reason = "interrupted by user"
			}
			a.settleOrphans(assistant, reason)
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
		case provider.StopContextWindow:
			a.settleOrphans(assistant, "the response filled the context window; this tool call may be incomplete and was not run")
			return provider.ErrContextWindow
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
			result, stopErr = a.execute(ctx, call)
			results = append(results, result)
		}

		a.Messages = append(a.Messages, chat.Message{
			Role:   chat.RoleUser,
			Blocks: results,
		})
		// If the session can't be saved, stop rather than keep running tools off the record.
		if err := a.flush(ctx); err != nil {
			return fmt.Errorf("saving session: %w", err)
		}

		retried = false
		if stopErr != nil {
			return stopErr // the user interrupted a permission prompt
		}
		if ctx.Err() != nil {
			return ctx.Err() // cancelled during tool execution
		}
	}
	return fmt.Errorf("max turns exceeded (%d)", maxTurns)
}

// notSentError reports a request that wasn't sent because it wouldn't fit in the context window.
type notSentError struct{ err error }

func (e *notSentError) Error() string { return e.err.Error() }
func (e *notSentError) Unwrap() error { return e.err }

// dropMessage removes message i, which hasn't been recorded, keeping the compaction markers after it
// pointing at the same messages.
func (a *Agent) dropMessage(i int) {
	a.Messages = append(a.Messages[:i:i], a.Messages[i+1:]...)
	for j := i; j < len(a.Messages); j++ {
		if isMarker(a.Messages[j]) {
			if c := a.Messages[j].Blocks[0].(chat.Compaction); c.KeepFrom > i {
				c.KeepFrom--
				a.Messages[j].Blocks = []chat.Block{c}
			}
		}
	}
}

// streamStop records why the model stopped.
type streamStop struct {
	reason provider.StopReason
	detail string
}

// stream runs one inference call. Deltas are reported as they arrive; the returned message holds the
// blocks the provider emitted for the finished response.
func (a *Agent) stream(ctx context.Context, specs []provider.ToolSpec) (chat.Message, streamStop, error) {
	msg := chat.Message{
		Role:     chat.RoleAssistant,
		Provider: a.Provider.Name(),
		Model:    a.Provider.Model(),
	}
	var stop streamStop

	// A request that doesn't fit would fail, or worse, be silently cut short by the provider.
	msgs := a.requestMessages(currentTurnStart(a.window()))
	reqBytes := requestBytes(a.System, specs, msgs)
	if err := a.checkFits(reqBytes); err != nil {
		return msg, stop, &notSentError{err}
	}

	events, err := a.Provider.Stream(ctx, provider.Request{
		System:   a.System,
		Messages: msgs,
		Tools:    specs,
	})
	if err != nil {
		return msg, stop, fmt.Errorf("failed to start stream: %w", err)
	}

	// Text the user has seen. If the stream dies before the provider emits the finished blocks, this is
	// kept so the history matches what was displayed.
	var shown strings.Builder
	var usage *provider.Usage

	// range over channel receives until closed
	for ev := range events {
		switch ev.Kind {
		case provider.EventTextDelta:
			shown.WriteString(ev.Text)
			a.emitText(EventText, ev.Text)
		case provider.EventThinkingDelta:
			a.emitText(EventThinking, ev.Text)
		case provider.EventBlock:
			msg.Blocks = append(msg.Blocks, ev.Block)
		case provider.EventUsage:
			usage = ev.Usage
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
		case provider.EventWarning:
			a.emitText(EventWarning, ev.Text)
		}
	}

	if usage != nil {
		a.pendingUsage = append(a.pendingUsage, UsageRecord{Provider: msg.Provider, Model: msg.Model, Usage: *usage})
		a.meter.observe(reqBytes, *usage)
	}

	if err == nil {
		err = ctx.Err() // surface early cancellation
	}
	if err != nil && len(msg.Blocks) == 0 && shown.Len() > 0 {
		msg.Blocks = append(msg.Blocks, chat.Text{Text: shown.String()})
	}
	return msg, stop, err
}

// execute prepares, authorizes, and runs one tool call, reporting it and its outcome as events.
// Failures are reported to the model in the returned block; a non-nil error means the turn should stop
// (the permission prompt was interrupted, or the decision couldn't be written to the audit log).
func (a *Agent) execute(ctx context.Context, call chat.ToolUse) (chat.Block, error) {
	a.emit(Event{Kind: EventToolCall, Call: call})
	result, denied, err := a.runCall(ctx, call)
	// Errors too: their text can come from outside the harness, such as an MCP server, at any length.
	result.Content = tool.Truncate(result.Content, a.MaxResultBytes)
	a.emit(Event{Kind: EventToolResult, Call: call, Result: result, Denied: denied})
	return result, err
}

// runCall does the work of execute. denied reports that the user or the policy refused the call.
func (a *Agent) runCall(ctx context.Context, call chat.ToolUse) (result chat.ToolResult, denied bool, err error) {
	t, ok := a.Tools.Get(call.Name)
	if !ok {
		return errorResult(call, fmt.Sprintf("tool %s not found in %s", call.Name, a.toolNames())), false, nil
	}

	prepared, err := t.Prepare(call.Input)
	if err != nil {
		return errorResult(call, fmt.Sprintf("tool %s rejected input: %v", call.Name, err)), false, nil
	}

	if a.Permissions == nil {
		return errorResult(call, "no permissions engine configured; tool calls are disabled"), true, nil
	}
	accesses := prepared.Accesses()
	verdict, authErr := a.Permissions.Authorize(ctx, call.Name, accesses)
	if a.Auditor != nil {
		// Logged even when the prompt was interrupted, so ctx may already be cancelled.
		rec := AuditRecord{ToolUseID: call.ID, Tool: call.Name, Input: call.Input, Accesses: accesses, Verdict: verdict}
		if err := a.Auditor.Audit(context.WithoutCancel(ctx), rec); err != nil {
			return errorResult(call, "the permission decision could not be written to the audit log, so the call was not run"),
				false, errors.Join(authErr, fmt.Errorf("%w: %w", ErrNotAudited, err))
		}
	}
	if verdict.Warning != "" {
		a.emitText(EventWarning, verdict.Warning)
	}
	if authErr != nil {
		return errorResult(call, "cancelled while awaiting permission"), false, authErr
	}
	if !verdict.Allowed {
		return errorResult(call, verdict.Message), true, nil
	}

	out, err := prepared.Run(tool.WithCallID(ctx, call.ID))
	if err != nil {
		result := errorResult(call, fmt.Sprintf("tool %s execution failed: %v", call.Name, err))
		// A tool that runs an agent of its own (a subagent) passes on what would stop that agent's turn:
		// the user interrupting a permission prompt, or an audit log that can't be written. Those stop
		// this turn too.
		if errors.Is(err, context.Canceled) || errors.Is(err, ErrNotAudited) {
			return result, false, err
		}
		return result, false, nil
	}

	return chat.ToolResult{
		ID:      call.ID,
		Name:    call.Name,
		Content: out,
	}, false, nil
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

func (a *Agent) toolSpecs() []provider.ToolSpec {
	var specs []provider.ToolSpec
	for _, t := range a.Tools.All() {
		specs = append(specs, provider.ToolSpec{
			Name:        t.Name(),
			Description: t.Description(),
			Schema:      t.Schema(),
		})
	}
	return specs
}

func (a *Agent) toolNames() string {
	var names []string
	for _, t := range a.Tools.All() {
		names = append(names, t.Name())
	}
	return strings.Join(names, ", ")
}
