package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/tuning"
)

// Trimming old tool output. Once a request would fill most of the context window, the output of older
// tool calls is replaced with a short note, oldest first, until the conversation is well under the
// limit again; the stored history keeps everything. Trimming in large steps, rather than a little
// before every request, keeps the start of the conversation the same from one request to the next,
// which the providers' prompt caches depend on. The settings are in package tuning.

// trimmedString replaces a long string input of a trimmed tool call.
func trimmedString(n int) string {
	return fmt.Sprintf("[%d bytes removed to save room in the context window]", n)
}

// trim marks the output of older tool calls as trimmed if the request for the turn starting at message
// start of the window would fill tuning.TrimAt percent of it. It returns the IDs of the calls it trimmed.
func (a *Agent) trim(start int, specs []provider.ToolSpec) []string {
	limit := a.Provider.Capabilities().MaxInputTokens
	if limit <= 0 {
		return nil
	}
	size := requestBytes(a.System, specs, a.requestMessages(start))
	if a.meter.estimate(size)*100 < limit*tuning.TrimAt {
		return nil
	}

	// The calls, in order, with whether a later call repeats one exactly (e.g. reads the same file
	// again), which makes its output the first to go.
	type callInfo struct {
		use      chat.ToolUse
		signed   bool // its message has to be sent back unmodified
		repeated bool
	}
	msgs := a.window()
	calls := make(map[string]*callInfo)
	lastWithKey := make(map[string]*callInfo)
	for _, m := range msgs {
		if m.Role != chat.RoleAssistant {
			continue
		}
		signed := hasSignedBlocks(m)
		for _, b := range m.Blocks {
			if u, ok := b.(chat.ToolUse); ok {
				c := &callInfo{use: u, signed: signed}
				key := callKey(u)
				if prev := lastWithKey[key]; prev != nil {
					prev.repeated = true
				}
				lastWithKey[key] = c
				calls[u.ID] = c
			}
		}
	}

	type candidate struct {
		id       string
		saving   int // bytes
		repeated bool
	}
	var cands []candidate
	for _, m := range msgs[:protectedFrom(msgs)] {
		for _, b := range m.Blocks {
			r, ok := b.(chat.ToolResult)
			if !ok || a.trimmed[r.ID] || len(r.Content) < tuning.MinTrimBytes {
				continue
			}
			c := candidate{id: r.ID, saving: len(r.Content) - len(tuning.TrimmedResult)}
			if call := calls[r.ID]; call != nil {
				c.repeated = call.repeated
				if !call.signed {
					c.saving += len(call.use.Input) - len(shortenInput(call.use.Input))
				}
			}
			cands = append(cands, c)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].repeated && !cands[j].repeated })

	var ids []string
	for _, c := range cands {
		if a.meter.estimate(size)*100 <= limit*tuning.TrimTo {
			break
		}
		if c.saving <= 0 {
			continue
		}
		if a.trimmed == nil {
			a.trimmed = make(map[string]bool)
		}
		if a.trimmedAt == nil {
			a.trimmedAt = make(map[string]int)
		}
		a.trimmed[c.id] = true
		if call := calls[c.id]; call != nil {
			if _, seen := a.trimmedAt[callKey(call.use)]; !seen {
				a.trimmedAt[callKey(call.use)] = len(a.Messages)
			}
		}
		ids = append(ids, c.id)
		size -= c.saving
	}
	return ids
}

// trimmedRepeats counts the calls since the last compaction that re-run a call after its output was
// trimmed: the same tool with the same input, made after the trim. A few of these mean trimming is
// being undone, e.g. the model reads files, they are trimmed, and it reads them again.
func (a *Agent) trimmedRepeats() int {
	if len(a.trimmedAt) == 0 {
		return 0
	}
	n := 0
	for i := a.liveFrom(); i < len(a.Messages); i++ {
		if a.Messages[i].Role != chat.RoleAssistant {
			continue
		}
		for _, u := range a.Messages[i].ToolUses() {
			if at, ok := a.trimmedAt[callKey(u)]; ok && i >= at {
				n++
			}
		}
	}
	return n
}

// protectedFrom returns the index of the first message whose tool results may not be trimmed: those of
// the latest tuning.KeepRecentSteps steps, which the model is most likely still working from.
func protectedFrom(msgs []chat.Message) int {
	steps := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		for _, b := range msgs[i].Blocks {
			if _, ok := b.(chat.ToolResult); ok {
				steps++
				break
			}
		}
		if steps == tuning.KeepRecentSteps {
			return i
		}
	}
	return 0
}

// callKey identifies a call by its tool and exact input.
func callKey(u chat.ToolUse) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, u.Input); err != nil {
		return u.Name + "\x00" + string(u.Input)
	}
	return u.Name + "\x00" + buf.String()
}

// hasSignedBlocks reports whether a message carries blocks the provider signed (thinking with a
// signature, or opaque blocks such as redacted thinking). Such a message must be sent back as it was.
func hasSignedBlocks(m chat.Message) bool {
	for _, b := range m.Blocks {
		switch b := b.(type) {
		case chat.Thinking:
			if len(b.Raw) > 0 {
				return true
			}
		case chat.Opaque:
			return true
		}
	}
	return false
}

// shortenInput replaces the long string fields of a tool call's input (e.g. a file's contents) with a
// note. It returns the input unchanged if there are none or it isn't a JSON object.
func shortenInput(input json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input, &fields); err != nil {
		return input
	}
	changed := false
	for k, v := range fields {
		var s string
		if json.Unmarshal(v, &s) != nil || len(s) <= tuning.MaxInputString {
			continue
		}
		note, _ := json.Marshal(trimmedString(len(s)))
		fields[k] = note
		changed = true
	}
	if !changed {
		return input
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return input
	}
	return out
}
