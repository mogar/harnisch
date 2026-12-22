package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider/ollama"
	"github.com/mogar/harnisch/internal/tool"
	"github.com/mogar/harnisch/internal/tuning"
)

// step is one tool call and its result in a test history.
type step struct {
	id, name, input string
	result          int // bytes of output
}

// history builds a conversation of one user message followed by the steps.
func history(steps ...step) []chat.Message {
	msgs := []chat.Message{{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "go"}}}}
	for _, s := range steps {
		msgs = append(msgs,
			chat.Message{Role: chat.RoleAssistant, Blocks: []chat.Block{chat.ToolUse{ID: s.id, Name: s.name, Input: json.RawMessage(s.input)}}},
			chat.Message{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: s.id, Name: s.name, Content: strings.Repeat("x", s.result)}}},
		)
	}
	return msgs
}

// trimAgent returns an agent holding msgs whose window is sized so msgs fill pct percent of it, counting
// one byte per token.
func trimAgent(msgs []chat.Message, pct int) *Agent {
	c := ollama.New("http://unused", "m")
	a := &Agent{Provider: c, Tools: tool.NewRegistry(), Messages: msgs}
	a.meter.bytesPerToken = 1
	c.NumCtx = requestBytes("", nil, msgs) * 100 / pct
	return a
}

func (a *Agent) fill() int {
	return a.meter.estimate(requestBytes(a.System, nil, a.requestMessages(len(a.Messages)))) * 100 /
		a.Provider.Capabilities().MaxInputTokens
}

func TestTrimRemovesOldOutputUntilWellUnder(t *testing.T) {
	a := trimAgent(history(
		step{"c1", "read_file", `{"path":"a"}`, 1000},
		step{"c2", "read_file", `{"path":"b"}`, 1000},
		step{"c3", "read_file", `{"path":"a"}`, 1000}, // repeats c1
		step{"c4", "grep", `{"pattern":"x"}`, 100},    // too small to bother with
		step{"c5", "read_file", `{"path":"c"}`, 1000},
		step{"c6", "read_file", `{"path":"d"}`, 1000},
		step{"c7", "read_file", `{"path":"e"}`, 1000},
	), 75)

	ids := a.trim(len(a.Messages), nil)
	// c1 goes first, since c3 repeats it; then the oldest. The last three steps are kept.
	if len(ids) == 0 || ids[0] != "c1" {
		t.Fatalf("trimmed %v, want c1 first", ids)
	}
	for _, id := range ids {
		if id == "c4" || id == "c5" || id == "c6" || id == "c7" {
			t.Errorf("trimmed %s: %v", id, ids)
		}
	}
	if got := a.fill(); got > tuning.TrimTo && len(ids) < 3 {
		t.Errorf("stopped at %d%% with candidates left: %v", got, ids)
	}

	// The stored history is untouched; the request carries a note instead.
	if r := toolResults(t, a, 2); len(r[0].Content) != 1000 {
		t.Error("the stored output was changed")
	}
	sent := a.requestMessages(len(a.Messages))
	if r := sent[2].Blocks[0].(chat.ToolResult); r.Content != tuning.TrimmedResult || r.ID != "c1" {
		t.Errorf("sent result = %+v", r)
	}
	if r := sent[len(sent)-1].Blocks[0].(chat.ToolResult); len(r.Content) != 1000 {
		t.Error("the latest output was trimmed")
	}
}

func TestTrimStopsOnceUnderTarget(t *testing.T) {
	a := trimAgent(history(
		step{"c1", "read_file", `{"path":"a"}`, 300},
		step{"c2", "read_file", `{"path":"b"}`, 20000},
		step{"c3", "read_file", `{"path":"c"}`, 300},
		step{"c4", "read_file", `{"path":"d"}`, 300},
		step{"c5", "read_file", `{"path":"e"}`, 300},
	), 80)
	if ids := a.trim(len(a.Messages), nil); !slices.Equal(ids, []string{"c1", "c2"}) {
		t.Errorf("trimmed %v, want the oldest until under %d%%", ids, tuning.TrimTo)
	}
	if got := a.fill(); got > tuning.TrimTo {
		t.Errorf("fill after trimming = %d%%", got)
	}
	// Under the threshold now, so the next request trims nothing.
	if ids := a.trim(len(a.Messages), nil); ids != nil {
		t.Errorf("trimmed again: %v", ids)
	}
}

func TestNoTrimBelowThresholdOrWithoutALimit(t *testing.T) {
	steps := []step{{"c1", "read_file", `{"path":"a"}`, 5000}, {"c2", "x", `{}`, 1}, {"c3", "x", `{}`, 1}, {"c4", "x", `{}`, 1}}
	if ids := trimAgent(history(steps...), tuning.TrimAt-5).trim(0, nil); ids != nil {
		t.Errorf("trimmed below the threshold: %v", ids)
	}
	a := trimAgent(history(steps...), 95)
	a.Provider.(*ollama.Client).NumCtx = 0
	if ids := a.trim(0, nil); ids != nil {
		t.Errorf("trimmed without a known window: %v", ids)
	}
}

func TestTrimShortensLongInputsUnlessSigned(t *testing.T) {
	contents := strings.Repeat("y", 3000)
	input, _ := json.Marshal(map[string]any{"path": "a.txt", "contents": contents})
	msgs := history(
		step{"c1", "create_file", string(input), 300},
		step{"c2", "create_file", string(input), 300},
		step{"c3", "x", `{}`, 1}, step{"c4", "x", `{}`, 1}, step{"c5", "x", `{}`, 1},
	)
	// c2's response carries signed thinking, as Anthropic's do.
	msgs[3].Blocks = append([]chat.Block{chat.Thinking{Text: "hm", Raw: json.RawMessage(`{"signature":"s"}`)}}, msgs[3].Blocks...)
	a := trimAgent(msgs, 90)
	a.trimmed = map[string]bool{"c1": true, "c2": true}

	sent := a.requestMessages(0) // all one turn, so the Ollama provider keeps the thinking
	var c1 map[string]string
	if err := json.Unmarshal(sent[1].Blocks[0].(chat.ToolUse).Input, &c1); err != nil {
		t.Fatal(err)
	}
	if c1["path"] != "a.txt" || c1["contents"] != trimmedString(3000) {
		t.Errorf("c1 input = %v", c1)
	}
	if u := sent[3].Blocks[1].(chat.ToolUse); !bytes.Equal(u.Input, input) {
		t.Errorf("a signed message's input was changed: %s", u.Input)
	}
	if string(a.Messages[1].Blocks[0].(chat.ToolUse).Input) != string(input) {
		t.Error("the stored input was changed")
	}
	if got := shortenInput(json.RawMessage(`{"path":"short"}`)); string(got) != `{"path":"short"}` {
		t.Errorf("input without long strings changed to %s", got)
	}
}

func TestTurnTrimsBeforeSending(t *testing.T) {
	srv := fakeOllama(t, chunk("done", true))
	defer srv.Close()
	a := newTestAgent(t, srv, t.TempDir())
	var steps []step
	for i := 1; i <= 6; i++ {
		steps = append(steps, step{fmt.Sprintf("c%d", i), "read_file", fmt.Sprintf(`{"path":"f%d"}`, i), 3000})
	}
	a.Resume(history(steps...))
	var forgotten []string
	a.ForgetOutputs = func(ids []string) { forgotten = append(forgotten, ids...) }
	// Size the window so the next request would fill about 80% of it, at the default rate.
	size := requestBytes(a.System, a.toolSpecs(), a.Messages)
	a.Provider.(*ollama.Client).NumCtx = int(float64(size)/tuning.DefaultBytesPerToken) * 100 / 80

	events := record(a)
	if err := a.Turn(t.Context(), "next"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(events.joined(EventContext), "removed the output of") {
		t.Errorf("output = %q", events.joined(EventContext))
	}
	if len(forgotten) == 0 || forgotten[0] != "c1" || !slices.Equal(forgotten, keys(a.trimmed)) {
		t.Errorf("forgotten = %v, trimmed = %v", forgotten, a.trimmed)
	}

	a.Reset()
	if a.trimmed != nil {
		t.Error("Reset kept the trimmed calls")
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestOnlyCallsAfterATrimCountAsRepeats(t *testing.T) {
	a := trimAgent(history(
		step{"c1", "read_file", `{"path":"a"}`, 1000},
		step{"c2", "read_file", `{"path":"b"}`, 1000},
		step{"c3", "read_file", `{"path":"a"}`, 1000}, // repeats c1, but before anything was trimmed
		step{"c4", "read_file", `{"path":"c"}`, 1000},
		step{"c5", "read_file", `{"path":"d"}`, 1000},
		step{"c6", "read_file", `{"path":"e"}`, 1000},
	), 75)
	if ids := a.trim(len(a.Messages), nil); !slices.Contains(ids, "c1") {
		t.Fatalf("trimmed %v", ids)
	}
	if n := a.trimmedRepeats(); n != 0 {
		t.Errorf("repeats right after trimming = %d, want 0", n)
	}
	a.Messages = append(a.Messages, history(step{"c7", "read_file", `{"path":"a"}`, 1000})[1:]...)
	if n := a.trimmedRepeats(); n != 1 {
		t.Errorf("repeats after reading a again = %d, want 1", n)
	}
}

// rereadAgent returns an agent whose model read files f1 and f2, had their output trimmed, then read
// them again (or, with one repeat, f1 and another file), so the next request fills 80% of the window.
func rereadAgent(repeats int) (*Agent, *scriptedProvider) {
	second := `{"path":"f2"}`
	if repeats == 1 {
		second = `{"path":"f9"}`
	}
	msgs := history(
		step{"c1", "read_file", `{"path":"f1"}`, 3000},
		step{"c2", "read_file", `{"path":"f2"}`, 3000},
		step{"c3", "read_file", `{"path":"f3"}`, 3000},
		step{"c4", "read_file", `{"path":"f4"}`, 3000},
		step{"r1", "read_file", `{"path":"f1"}`, 3000},
		step{"r2", "read_file", second, 3000},
		step{"c7", "read_file", `{"path":"f7"}`, 3000},
		step{"c8", "read_file", `{"path":"f8"}`, 3000},
	)
	a, p := compactAgent(msgs, 0, answer("SUMMARY"))
	a.trimmed = map[string]bool{"c1": true, "c2": true}
	a.trimmedAt = map[string]int{}
	for _, m := range msgs[1:5] { // c1 and c2, trimmed before r1 was made
		for _, u := range m.ToolUses() {
			a.trimmedAt[callKey(u)] = 5
		}
	}
	p.caps.MaxInputTokens = requestBytes("", nil, a.requestMessages(len(msgs))) * 100 / 80
	return a, p
}

func TestReRunningTrimmedCallsCompacts(t *testing.T) {
	a, p := rereadAgent(2)
	events := record(a)
	if err := a.makeRoom(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(p.reqs) != 1 || p.reqs[0].System != summarySystem {
		t.Fatalf("requests = %d, want the summary request", len(p.reqs))
	}
	if !strings.Contains(events.joined(EventContext), "2 tool call(s) were run again") {
		t.Errorf("output = %q", events.joined(EventContext))
	}
	if _, ok := a.lastCompaction(); !ok || a.trimmedAt != nil {
		t.Errorf("no compaction, or repeats still counted (%v)", a.trimmedAt)
	}

	// One repeat isn't a loop yet: trimming goes on as usual.
	a, p = rereadAgent(1)
	events = record(a)
	if err := a.makeRoom(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(p.reqs) != 0 || !strings.Contains(events.joined(EventContext), "removed the output of") {
		t.Errorf("requests = %d, output = %q", len(p.reqs), events.joined(EventContext))
	}
}
