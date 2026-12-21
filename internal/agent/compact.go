package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/termsafe"
	"github.com/mogar/harnisch/internal/tuning"
)

// Compaction. When trimming old tool output (see trim) can't keep a request well within the context
// window, the earlier part of the conversation is replaced with a summary the model writes, and only the
// latest messages are kept as they were. The summary is recorded as a marker message (chat.Compaction)
// appended to the history, so the stored session stays append-only and a resumed session picks up the
// compacted view. The model then sees the summary, followed by the messages from the marker's KeepFrom.
// The settings are in package tuning.

const (
	latestTextMax = 8 * 1024 // the user's latest message is carried over in full up to this size
	// unknownWindow is the window, in tokens, assumed for sizing a compaction when the model's isn't known.
	unknownWindow = 32 * 1024
)

var errNothingToCompact = errors.New("there is nothing earlier in the conversation to summarize")

// summaryPreface introduces the summary where it replaces the earlier conversation.
const summaryPreface = "[The earlier part of this conversation was replaced by the summary below, to save room in the " +
	"context window. Files read before this point are no longer in view, so read them again before editing them.]\n\n"

const summarySystem = `You write summaries of conversations between a user and an AI coding assistant. ` +
	`The assistant will continue the conversation from your summary alone, without the original messages, ` +
	`so the summary must carry everything it needs to carry on the work.`

const summaryInstructions = `The transcript above is the earlier part of a conversation between a user and a coding assistant working in a software project. It is being removed to make room in the assistant's context window, and your summary will replace it. The latest messages are kept, and follow the summary.

Write the summary as notes for the assistant, covering:
- What the user asked for, in their words where it matters, and every requirement, constraint or preference they stated.
- What has been done: the files read, created or changed (with their paths), and what was learned about the code (the names of functions, types and files, and how they fit together).
- Decisions made and why, and approaches that failed and why.
- Errors met, and how they were resolved or that they remain.
- What remains to be done, and the next step.

Be specific: keep the paths, names, commands and short pieces of code that will be needed again. Leave out file contents and tool output that can be read again. Don't add anything that isn't in the transcript. Keep the summary under about %d words, and write only the summary, with no preamble.`

// isMarker reports whether m records a compaction.
func isMarker(m chat.Message) bool {
	return len(m.Blocks) == 1 && m.Blocks[0].Kind() == chat.KindCompaction
}

// lastCompaction returns the latest compaction in the history, if any.
func (a *Agent) lastCompaction() (chat.Compaction, bool) {
	for i := len(a.Messages) - 1; i >= 0; i-- {
		if isMarker(a.Messages[i]) {
			return a.Messages[i].Blocks[0].(chat.Compaction), true
		}
	}
	return chat.Compaction{}, false
}

// window returns the conversation as the model sees it: after a compaction, its summary followed by
// the messages it kept and those since.
func (a *Agent) window() []chat.Message {
	c, ok := a.lastCompaction()
	if !ok {
		return a.Messages
	}
	first := chat.Message{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: summaryPreface + c.Summary}}}
	out := []chat.Message{first}
	for _, m := range a.Messages[min(c.KeepFrom, len(a.Messages)):] {
		if isMarker(m) {
			continue
		}
		if len(out) == 1 && m.Role == chat.RoleUser {
			// Kept from the start of a turn: the summary and the user's message go in one message, so
			// the roles still alternate.
			out[0].Blocks = append(out[0].Blocks, m.Blocks...)
			continue
		}
		out = append(out, m)
	}
	return out
}

// liveFrom returns the index of the first message the window shows as it was.
func (a *Agent) liveFrom() int {
	if c, ok := a.lastCompaction(); ok {
		return c.KeepFrom
	}
	return 0
}

// windowTokens returns the context window to size a compaction by.
func (a *Agent) windowTokens() int {
	if limit := a.Provider.Capabilities().MaxInputTokens; limit > 0 {
		return limit
	}
	return unknownWindow
}

// tokenBytes converts a number of tokens to bytes at the meter's rate.
func (a *Agent) tokenBytes(tokens int) int {
	rate := a.meter.bytesPerToken
	if rate == 0 {
		rate = tuning.DefaultBytesPerToken
	}
	return int(float64(tokens) * rate)
}

// planCompaction picks where a compaction would start keeping messages: as far back as fits within
// tuning.KeepRecentPct of the window, but at least the latest step, and always at a message a conversation can
// continue from (an assistant message, or a user message with text). It returns that index and the size
// in bytes of what would be summarized.
func (a *Agent) planCompaction() (keepFrom, oldBytes int, err error) {
	from := a.liveFrom()
	budget := a.tokenBytes(a.windowTokens() * tuning.KeepRecentPct / 100)
	keepFrom = -1
	kept := 0
	for i := len(a.Messages) - 1; i >= from; i-- {
		m := a.Messages[i]
		if isMarker(m) {
			continue
		}
		kept += messageBytes(m)
		if m.Role != chat.RoleAssistant && !hasText(m) {
			continue // tool results can't start what is kept: their calls would be summarized away
		}
		if keepFrom >= 0 && kept > budget {
			break
		}
		keepFrom = i
	}
	if keepFrom < 0 {
		return 0, 0, errNothingToCompact
	}
	if c, ok := a.lastCompaction(); ok {
		oldBytes = len(c.Summary)
	}
	summarized := false
	for _, m := range a.Messages[from:keepFrom] {
		if !isMarker(m) {
			summarized = true
			oldBytes += messageBytes(m)
		}
	}
	if !summarized {
		return 0, 0, errNothingToCompact
	}
	return keepFrom, oldBytes, nil
}

func hasText(m chat.Message) bool {
	for _, b := range m.Blocks {
		if _, ok := b.(chat.Text); ok {
			return true
		}
	}
	return false
}

// Compact replaces the conversation so far with a summary, keeping the latest messages, and records the
// compaction. focus, if not empty, tells the model what the summary should pay most attention to.
func (a *Agent) Compact(ctx context.Context, focus string, out io.Writer) error {
	keepFrom, _, err := a.planCompaction()
	if err != nil {
		return err
	}
	if err := a.summarize(ctx, out, keepFrom, focus); err != nil {
		return err
	}
	if err := a.flush(ctx); err != nil {
		return fmt.Errorf("saving session: %w", err)
	}
	return nil
}

// makeRoom keeps the next request well within the context window: it trims old tool output, and if that
// isn't enough, summarizes the earlier conversation. If the model has been re-running calls whose output
// was trimmed, it summarizes straight away, since trimming more would only be undone again. A request
// that still doesn't fit is caught by the check before sending. The only error is ctx's.
func (a *Agent) makeRoom(ctx context.Context, out io.Writer, specs []provider.ToolSpec) error {
	limit := a.Provider.Capabilities().MaxInputTokens
	if limit > 0 && tuning.TrimmedRepeatsToCompact > 0 && a.wouldFill(specs, limit, tuning.TrimAt) {
		if n := a.trimmedRepeats(); n >= tuning.TrimmedRepeatsToCompact {
			if keepFrom, _, err := a.planCompaction(); err == nil {
				fmt.Fprintf(out, "\n[context: %d tool call(s) were run again after their output was removed; summarizing instead of removing more]\n", n)
				if err := a.summarize(ctx, out, keepFrom, ""); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					fmt.Fprintf(out, "[context: could not summarize the conversation: %s]\n", termsafe.Text(err.Error()))
				}
			}
		}
	}

	start := currentTurnStart(a.window())
	if ids := a.trim(start, specs); len(ids) > 0 {
		fmt.Fprintf(out, "\n[context: removed the output of %d earlier tool call(s) to make room]\n", len(ids))
		if a.ForgetOutputs != nil {
			a.ForgetOutputs(ids)
		}
	}
	if limit <= 0 || !a.wouldFill(specs, limit, tuning.TrimAt) {
		return nil
	}
	keepFrom, oldBytes, err := a.planCompaction()
	if err != nil || oldBytes*100 < a.tokenBytes(limit)*tuning.CompactWorthPct {
		return nil // too little to summarize to be worth a call
	}
	if err := a.summarize(ctx, out, keepFrom, ""); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(out, "[context: could not summarize the conversation: %s]\n", termsafe.Text(err.Error()))
	}
	return nil
}

// wouldFill reports whether the next request would fill pct percent of a window of limit tokens.
func (a *Agent) wouldFill(specs []provider.ToolSpec, limit, pct int) bool {
	size := requestBytes(a.System, specs, a.requestMessages(currentTurnStart(a.window())))
	return a.meter.estimate(size)*100 >= limit*pct
}

// compactToRetry compacts after a request didn't fit, so it can be sent again. It reports whether it
// compacted.
func (a *Agent) compactToRetry(ctx context.Context, out io.Writer) bool {
	keepFrom, _, err := a.planCompaction()
	if err == nil {
		err = a.summarize(ctx, out, keepFrom, "")
	}
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(out, "\n[context: could not summarize the conversation: %s]\n", termsafe.Text(err.Error()))
		}
		return false
	}
	return true
}

// summarize asks the model for a summary of the conversation before message keepFrom and appends the
// compaction marker. It doesn't record it: the caller's next flush does.
func (a *Agent) summarize(ctx context.Context, out io.Writer, keepFrom int, focus string) error {
	from := a.liveFrom()
	prev, _ := a.lastCompaction()
	var old []chat.Message
	for _, m := range a.Messages[from:keepFrom] {
		if !isMarker(m) {
			old = append(old, m)
		}
	}

	// The user's latest request is carried over word for word if it is being summarized, so the model
	// doesn't lose track of what it is doing.
	var latest string
	for i := len(a.Messages) - 1; i >= from; i-- {
		if m := a.Messages[i]; m.Role == chat.RoleUser && hasText(m) {
			if i < keepFrom {
				latest = clip(m.TextContent(), latestTextMax)
			}
			break
		}
	}

	window := a.windowTokens()
	words := min(window*tuning.SummaryShareMax/100*3/4, tuning.SummaryWordsMax)
	instructions := fmt.Sprintf(summaryInstructions, words)
	if focus != "" {
		instructions += "\n\nThe user asked the summary to pay particular attention to: " + focus
	}
	budget := a.tokenBytes(window*tuning.SummaryInputPct/100) - len(summarySystem) - len(instructions)
	prompt := "<transcript>\n" + transcript(prev.Summary, old, budget) + "</transcript>\n\n" + instructions
	req := provider.Request{
		System:   summarySystem,
		Messages: []chat.Message{{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: prompt}}}},
	}

	fmt.Fprint(out, "\n[context: summarizing the earlier conversation to make room...]\n")
	summary, err := a.complete(ctx, req)
	if err != nil {
		return err
	}
	if latest != "" {
		summary += "\n\nThe user's latest message, which you were working on when the conversation was summarized:\n\n" + latest
	}

	a.Messages = append(a.Messages, chat.Message{
		Role:     chat.RoleUser,
		Provider: a.Provider.Name(),
		Model:    a.Provider.Model(),
		Blocks:   []chat.Block{chat.Compaction{Summary: summary, KeepFrom: keepFrom}},
	})
	// Trimming starts afresh: re-runs from before are summarized, or kept, and no longer count.
	a.trimmedAt = nil
	// What the summarized calls showed is no longer in view.
	var ids []string
	for _, m := range old {
		for _, u := range m.ToolUses() {
			ids = append(ids, u.ID)
			delete(a.trimmed, u.ID)
		}
	}
	if len(ids) > 0 && a.ForgetOutputs != nil {
		a.ForgetOutputs(ids)
	}
	fmt.Fprintf(out, "[context: replaced %d earlier message(s) with a summary; now %s]\n", len(old), a.ContextUse())
	return nil
}

// complete runs one inference call without tools and returns the text of its answer. The call's usage
// is accounted for like any other.
func (a *Agent) complete(ctx context.Context, req provider.Request) (string, error) {
	reqBytes := requestBytes(req.System, nil, req.Messages)
	if err := a.checkFits(reqBytes); err != nil {
		return "", err
	}
	events, err := a.Provider.Stream(ctx, req)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	var stop provider.StopReason
	for ev := range events {
		switch ev.Kind {
		case provider.EventBlock:
			if t, ok := ev.Block.(chat.Text); ok {
				text.WriteString(t.Text)
			}
		case provider.EventUsage:
			u := *ev.Usage
			a.Usage.InputTokens += u.InputTokens
			a.Usage.OutputTokens += u.OutputTokens
			a.Usage.CacheReadTokens += u.CacheReadTokens
			a.Usage.CacheWriteTokens += u.CacheWriteTokens
			a.pendingUsage = append(a.pendingUsage, UsageRecord{Provider: a.Provider.Name(), Model: a.Provider.Model(), Usage: u})
			a.meter.observe(reqBytes, u)
		case provider.EventDone:
			stop = ev.Stop
		case provider.EventError:
			err = ev.Err
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	switch {
	case err != nil:
		return "", err
	case stop == provider.StopMaxTokens || stop == provider.StopContextWindow:
		return "", errors.New("the summary was cut off")
	case stop == provider.StopRefusal:
		return "", errors.New("the model declined to write a summary")
	}
	s := strings.TrimSpace(text.String())
	if s == "" {
		return "", errors.New("the summary was empty")
	}
	return s, nil
}

// transcript renders the conversation to be summarized as text, within budget bytes: tool output is
// shortened as much as needed, and if that isn't enough, the middle of the conversation is left out.
func transcript(prevSummary string, msgs []chat.Message, budget int) string {
	var s string
	for _, c := range []struct{ result, input int }{{2000, 1000}, {500, 300}, {0, 100}} {
		if s = render(prevSummary, msgs, c.result, c.input); len(s) <= budget {
			return s
		}
	}
	// Keep the start, where the task is usually set out, and as much of the end as fits.
	const note = "\n[... part of the conversation was left out here ...]\n\n"
	head := max(budget/4, 0)
	tail := max(budget-head-len(note), 0)
	return clip(s, head) + note + clipStart(s, tail)
}

// render writes a conversation as text, clipping tool results and inputs to the given sizes.
func render(prevSummary string, msgs []chat.Message, resultMax, inputMax int) string {
	var b strings.Builder
	if prevSummary != "" {
		fmt.Fprintf(&b, "[Summary of the conversation before this point]\n%s\n\n", prevSummary)
	}
	for _, m := range msgs {
		for _, blk := range m.Blocks {
			switch blk := blk.(type) {
			case chat.Text:
				if m.Role == chat.RoleAssistant {
					fmt.Fprintf(&b, "[Assistant]\n%s\n\n", blk.Text)
				} else {
					fmt.Fprintf(&b, "[User]\n%s\n\n", blk.Text)
				}
			case chat.ToolUse:
				fmt.Fprintf(&b, "[Assistant called %s with %s]\n\n", blk.Name, clip(compactJSON(blk.Input), inputMax))
			case chat.ToolResult:
				label := "Result"
				if blk.IsError {
					label = "Error"
				}
				if resultMax == 0 {
					fmt.Fprintf(&b, "[%s of %s: %d bytes, left out]\n\n", label, blk.Name, len(blk.Content))
				} else {
					fmt.Fprintf(&b, "[%s of %s]\n%s\n\n", label, blk.Name, clip(blk.Content, resultMax))
				}
			}
		}
	}
	return b.String()
}

// clip shortens s to at most n bytes, cutting at a character boundary and saying how much was cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	note := fmt.Sprintf(" [... %d more bytes]", len(s)-n)
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + note
}

// clipStart returns the last n bytes of s, starting at a character boundary.
func clipStart(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := len(s) - n
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}

func compactJSON(raw []byte) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}
