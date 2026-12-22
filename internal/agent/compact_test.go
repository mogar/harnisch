package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/tool"
	"github.com/mogar/harnisch/internal/tuning"
)

func say(role chat.Role, text string) chat.Message {
	return chat.Message{Role: role, Blocks: []chat.Block{chat.Text{Text: text}}}
}

func marker(summary string, keepFrom int) chat.Message {
	return chat.Message{Role: chat.RoleUser, Blocks: []chat.Block{chat.Compaction{Summary: summary, KeepFrom: keepFrom}}}
}

// turns builds n exchanges of a question and an answer, each message holding size bytes of text.
func turns(n, size int) []chat.Message {
	var msgs []chat.Message
	for i := range n {
		msgs = append(msgs,
			say(chat.RoleUser, fmt.Sprintf("q%d", i)+strings.Repeat("q", size-2)),
			say(chat.RoleAssistant, fmt.Sprintf("a%d", i)+strings.Repeat("a", size-2)))
	}
	return msgs
}

func answer(text string) []provider.Event {
	return []provider.Event{
		{Kind: provider.EventBlock, Block: chat.Text{Text: text}},
		{Kind: provider.EventDone, Stop: provider.StopEndTurn},
	}
}

// compactAgent returns an agent holding msgs, with a scripted provider whose window holds limit tokens,
// counting one byte per token.
func compactAgent(msgs []chat.Message, limit int, scripts ...[]provider.Event) (*Agent, *scriptedProvider) {
	p := &scriptedProvider{scripts: scripts, caps: provider.Capabilities{MaxInputTokens: limit}}
	a := &Agent{Provider: p, Tools: tool.NewRegistry()}
	a.Resume(msgs)
	a.meter.bytesPerToken = 1
	return a, p
}

func texts(msgs []chat.Message) []string {
	var out []string
	for _, m := range msgs {
		var parts []string
		for _, b := range m.Blocks {
			if t, ok := b.(chat.Text); ok {
				parts = append(parts, t.Text)
			}
		}
		out = append(out, string(m.Role)+":"+strings.Join(parts, "|"))
	}
	return out
}

func TestWindowShowsSummaryThenKeptMessages(t *testing.T) {
	base := []chat.Message{
		say(chat.RoleUser, "q0"), say(chat.RoleAssistant, "a0"),
		say(chat.RoleUser, "q1"), say(chat.RoleAssistant, "a1"),
	}
	cases := []struct {
		name string
		msgs []chat.Message
		want []string
	}{
		{"no compaction", base, []string{"user:q0", "assistant:a0", "user:q1", "assistant:a1"}},
		{"kept from an answer", append(base[:4:4], marker("S", 3), say(chat.RoleUser, "q2")),
			[]string{"user:" + summaryPreface + "S", "assistant:a1", "user:q2"}},
		// Kept from a question, the summary and the question make one message, so the roles alternate.
		{"kept from a question", append(base[:4:4], marker("S", 2), say(chat.RoleUser, "q2")),
			[]string{"user:" + summaryPreface + "S|q1", "assistant:a1", "user:q2"}},
		{"compacted twice", append(base[:4:4], marker("S", 2), say(chat.RoleUser, "q2"), marker("S2", 3)),
			[]string{"user:" + summaryPreface + "S2", "assistant:a1", "user:q2"}},
	}
	for _, c := range cases {
		a, _ := compactAgent(c.msgs, 0)
		if got := texts(a.window()); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: window = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestPlanKeepsLatestMessagesWithinBudget(t *testing.T) {
	// Each message is 116 bytes; 20% of 2000 keeps three of them.
	a, _ := compactAgent(turns(5, 100), 2000)
	keepFrom, old, err := a.planCompaction()
	if err != nil || keepFrom != 7 || old != 7*116 {
		t.Errorf("plan = %d, %d, %v; want 7, %d", keepFrom, old, err, 7*116)
	}

	// The latest step is kept even when it alone is over the budget.
	a, _ = compactAgent(append(turns(2, 100), say(chat.RoleUser, strings.Repeat("x", 5000))), 2000)
	if keepFrom, _, err := a.planCompaction(); err != nil || keepFrom != 4 {
		t.Errorf("plan with a large last message = %d, %v; want 4", keepFrom, err)
	}

	// Tool results can't start what is kept, since their call would be summarized.
	a, _ = compactAgent([]chat.Message{
		say(chat.RoleUser, strings.Repeat("q", 100)),
		{Role: chat.RoleAssistant, Blocks: []chat.Block{chat.ToolUse{ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)}}},
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: "c1", Name: "read_file", Content: strings.Repeat("r", 100)}}},
		say(chat.RoleAssistant, strings.Repeat("a", 100)),
	}, 1250)
	if keepFrom, _, err := a.planCompaction(); err != nil || keepFrom != 3 {
		t.Errorf("plan around tool results = %d, %v; want 3", keepFrom, err)
	}

	for name, msgs := range map[string][]chat.Message{
		"one message":         {say(chat.RoleUser, "hi")},
		"nothing new to fold": {say(chat.RoleUser, "q0"), say(chat.RoleAssistant, "a0"), marker("S", 1)},
	} {
		a, _ := compactAgent(msgs, 2000)
		if _, _, err := a.planCompaction(); !errors.Is(err, errNothingToCompact) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestCompactReplacesEarlierConversation(t *testing.T) {
	msgs := []chat.Message{
		say(chat.RoleUser, "first question"),
		{Role: chat.RoleAssistant, Blocks: []chat.Block{chat.ToolUse{ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: "c1", Name: "read_file", Content: "package a"}}},
		say(chat.RoleAssistant, "answer one"),
		say(chat.RoleUser, "latest "+strings.Repeat("q", 393)),
		say(chat.RoleAssistant, strings.Repeat("a", 400)),
	}
	// 20% of the window keeps just the last answer.
	a, p := compactAgent(msgs, 4000, []provider.Event{
		{Kind: provider.EventBlock, Block: chat.Thinking{Text: "hmm"}},
		{Kind: provider.EventBlock, Block: chat.Text{Text: "SUMMARY"}},
		{Kind: provider.EventUsage, Usage: &provider.Usage{InputTokens: 300, OutputTokens: 5}},
		{Kind: provider.EventDone, Stop: provider.StopEndTurn},
	})
	rec := &memRecorder{}
	a.Recorder = rec
	a.saved = 0 // record the whole history, as a new session would
	a.trimmed = map[string]bool{"c1": true}
	var forgotten []string
	a.ForgetOutputs = func(ids []string) { forgotten = append(forgotten, ids...) }

	events := record(a)
	if err := a.Compact(context.Background(), "the tests"); err != nil {
		t.Fatal(err)
	}

	if len(p.reqs) != 1 {
		t.Fatalf("%d requests", len(p.reqs))
	}
	req := p.reqs[0]
	prompt := req.Messages[0].TextContent()
	if req.System != summarySystem || req.Tools != nil || len(req.Messages) != 1 {
		t.Errorf("summary request = %+v", req)
	}
	for _, want := range []string{"first question", `read_file with {"path":"a.go"}`, "package a", "answer one", "latest q", "the tests"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("summary prompt is missing %q", want)
		}
	}
	if strings.Contains(prompt, strings.Repeat("a", 400)) {
		t.Error("the kept answer was sent to be summarized")
	}

	c, ok := a.lastCompaction()
	if !ok || c.KeepFrom != 5 || !strings.HasPrefix(c.Summary, "SUMMARY") || !strings.Contains(c.Summary, "latest q") {
		t.Errorf("compaction = %+v", c)
	}
	if w := a.window(); len(w) != 2 || w[0].Role != chat.RoleUser || w[1].Role != chat.RoleAssistant {
		t.Errorf("window = %q", texts(w))
	}
	if len(forgotten) != 1 || forgotten[0] != "c1" || len(a.trimmed) != 0 {
		t.Errorf("forgotten = %v, trimmed = %v", forgotten, a.trimmed)
	}
	if len(rec.msgs) != 7 || len(rec.usage) != 1 || a.Usage.OutputTokens != 5 {
		t.Errorf("recorded %d messages and %d usage rows; usage %+v", len(rec.msgs), len(rec.usage), a.Usage)
	}
	if !strings.Contains(events.joined(EventContext), "replaced 5 earlier message(s)") {
		t.Errorf("output = %q", events.joined(EventContext))
	}

	// The marker survives the store's JSON round trip, so a resumed session sees the same window.
	data, err := json.Marshal(a.Messages)
	if err != nil {
		t.Fatal(err)
	}
	var back []chat.Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	resumed, _ := compactAgent(back, 4000)
	if !reflect.DeepEqual(texts(resumed.window()), texts(a.window())) {
		t.Errorf("resumed window = %q", texts(resumed.window()))
	}
}

func TestTurnCompactsWhenTrimmingIsNotEnough(t *testing.T) {
	msgs := turns(6, 1000) // text, which trimming can't remove
	limit := (requestBytes("", nil, msgs) + 20) * 100 / 80
	a, p := compactAgent(msgs, limit, answer("SUMMARY"), answer("done"))

	events := record(a)
	if err := a.Turn(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	if len(p.reqs) != 2 || p.reqs[0].System != summarySystem {
		t.Fatalf("requests = %d, first system %q", len(p.reqs), p.reqs[0].System)
	}
	sent := p.reqs[1].Messages
	if !strings.HasPrefix(sent[0].TextContent(), summaryPreface+"SUMMARY") || len(sent) >= len(msgs) {
		t.Errorf("sent after compacting = %q", texts(sent))
	}
	if last := sent[len(sent)-1]; last.TextContent() != "next" {
		t.Errorf("last message sent = %q", last.TextContent())
	}
	if got := a.Messages[len(a.Messages)-1].TextContent(); got != "done" {
		t.Errorf("last message = %q", got)
	}
	if !strings.Contains(events.joined(EventContext), "summarizing the earlier conversation") {
		t.Errorf("output = %q", events.joined(EventContext))
	}
	if use := a.ContextUse(); use.Tokens*100 >= use.Limit*tuning.TrimTo {
		t.Errorf("after compacting the context is %s", use)
	}
}

func TestOverflowCompactsAndRetries(t *testing.T) {
	msgs := turns(4, 1000)
	limit := requestBytes("", nil, msgs) * 100 / 50 // too little for trimming or compaction to start
	a, p := compactAgent(msgs, limit,
		[]provider.Event{
			{Kind: provider.EventBlock, Block: chat.Text{Text: "partial"}},
			{Kind: provider.EventDone, Stop: provider.StopContextWindow},
		},
		answer("SUMMARY"),
		answer("done"),
	)

	events := record(a)
	if err := a.Turn(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	if p.calls != 3 || p.reqs[1].System != summarySystem {
		t.Fatalf("calls = %d", p.calls)
	}
	for _, m := range a.Messages {
		if m.TextContent() == "partial" {
			t.Error("the cut-off response was kept")
		}
	}
	if got := a.Messages[len(a.Messages)-1].TextContent(); got != "done" {
		t.Errorf("last message = %q", got)
	}
	if !strings.Contains(events.joined(EventContext), "doesn't fit") {
		t.Errorf("output = %q", events.joined(EventContext))
	}

	// With nothing to summarize, the overflow is reported as before.
	a, _ = compactAgent(nil, limit, []provider.Event{{Kind: provider.EventDone, Stop: provider.StopContextWindow}})
	if err := a.Turn(context.Background(), "hi"); !errors.Is(err, provider.ErrContextWindow) {
		t.Errorf("err = %v", err)
	}
}

func TestDroppedMessageKeepsMarkersInPlace(t *testing.T) {
	a, _ := compactAgent([]chat.Message{
		say(chat.RoleUser, "q0"),
		say(chat.RoleUser, "unsent"),
		say(chat.RoleAssistant, "a0"),
		marker("S", 2),
	}, 0)
	a.saved = 0
	a.dropMessage(1)
	want := []string{"user:" + summaryPreface + "S", "assistant:a0"}
	if got := texts(a.window()); !reflect.DeepEqual(got, want) {
		t.Errorf("window = %q, want %q", got, want)
	}
}

func TestTranscriptFitsBudget(t *testing.T) {
	msgs := []chat.Message{say(chat.RoleUser, "the task")}
	for i := range 10 {
		id := fmt.Sprint("c", i)
		msgs = append(msgs,
			chat.Message{Role: chat.RoleAssistant, Blocks: []chat.Block{chat.ToolUse{ID: id, Name: "read_file", Input: json.RawMessage(`{"path":"f"}`)}}},
			chat.Message{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: id, Name: "read_file", Content: strings.Repeat("r", 10_000)}}})
	}
	msgs = append(msgs, say(chat.RoleAssistant, "the end"))

	roomy := transcript("", msgs, 100_000)
	if !strings.Contains(roomy, strings.Repeat("r", 2000)+" [... 8000 more bytes]") {
		t.Error("results weren't clipped to 2000 bytes")
	}
	for _, budget := range []int{3000, 600} {
		s := transcript("earlier summary", msgs, budget)
		if len(s) > budget+64 {
			t.Errorf("budget %d: transcript is %d bytes", budget, len(s))
		}
		if !strings.Contains(s, "the end") || !strings.Contains(s, "earlier summary") {
			t.Errorf("budget %d: transcript lost its start or end:\n%s", budget, s)
		}
	}
}
