package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/provider/ollama"
	"github.com/mogar/harnisch/internal/tool"
)

// fakeOllama replays canned NDJSON responses in order. This is the seed of the
// record/replay harness: capture real chunks from a live server into files,
// then run the loop against them deterministically in CI.
func fakeOllama(t *testing.T, responses ...string) *httptest.Server {
	t.Helper()
	var n int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n >= len(responses) {
			t.Errorf("unexpected request %d", n+1)
			http.Error(w, "no more canned responses", http.StatusInternalServerError)
			return
		}
		body := responses[n]
		n++
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write([]byte(body))
	}))
}

func chunk(content string, done bool) string {
	b, _ := json.Marshal(map[string]any{
		"message": map[string]any{"role": "assistant", "content": content},
		"done":    done,
	})
	return string(b) + "\n"
}

func toolChunk(name string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{
		"message": map[string]any{
			"role": "assistant",
			"tool_calls": []map[string]any{
				{"function": map[string]any{"name": name, "arguments": args}},
			},
		},
		"done": false,
	})
	return string(b) + "\n"
}

// newTestAgent builds an agent whose permissions engine has the given prompter; nil allows only reads
// inside the workspace.
func newTestAgent(t *testing.T, srv *httptest.Server, root string, prompter ...permissions.Prompter) *Agent {
	t.Helper()
	r, err := tool.NewRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	for _, tl := range []tool.Tool{tool.ReadFile{Root: r}, tool.ListDir{Root: r}, tool.CreateFile{Root: r}} {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	var p permissions.Prompter
	if len(prompter) > 0 {
		p = prompter[0]
	}
	return &Agent{
		Provider:    ollama.New(srv.URL, "test-model"),
		Tools:       reg,
		Permissions: permissions.NewEngine(r, p),
		System:      "test",
	}
}

// scriptedPrompter answers permission prompts from a queue, or fails every prompt with err.
type scriptedPrompter struct {
	answers []permissions.Answer
	err     error
	prompts []permissions.Prompt
}

func (p *scriptedPrompter) Ask(ctx context.Context, pr permissions.Prompt) (permissions.Answer, error) {
	p.prompts = append(p.prompts, pr)
	if p.err != nil || len(p.answers) == 0 {
		return permissions.Answer{}, p.err
	}
	a := p.answers[0]
	p.answers = p.answers[1:]
	return a, nil
}

// toolResults returns the tool results in message i.
func toolResults(t *testing.T, a *Agent, i int) []chat.ToolResult {
	t.Helper()
	if i >= len(a.Messages) {
		t.Fatalf("no message %d (have %d)", i, len(a.Messages))
	}
	var res []chat.ToolResult
	for _, b := range a.Messages[i].Blocks {
		if r, ok := b.(chat.ToolResult); ok {
			res = append(res, r)
		}
	}
	return res
}

func TestPlainTextTurn(t *testing.T) {
	srv := fakeOllama(t, chunk("Hello ", false)+chunk("world.", true))
	defer srv.Close()

	a := newTestAgent(t, srv, t.TempDir())
	events := record(a)
	if err := a.Turn(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if got := events.joined(EventText); got != "Hello world." {
		t.Errorf("streamed output = %q", got)
	}
	if len(a.Messages) != 2 {
		t.Fatalf("expected user+assistant, got %d messages", len(a.Messages))
	}
	if got := a.Messages[1].TextContent(); got != "Hello world." {
		t.Errorf("assistant text = %q", got)
	}
}

func TestPromptForwardedToOllama(t *testing.T) {
	type requestMessage struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	type requestBody struct {
		Messages []requestMessage `json:"messages"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body requestBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		found := false
		for _, message := range body.Messages {
			if message.Role == "user" && message.Content == "Tell me a joke" {
				found = true
			}
		}
		if !found {
			t.Errorf("request messages do not contain the user prompt: %+v", body.Messages)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(chunk("A small joke.", true)))
	}))
	defer srv.Close()

	a := newTestAgent(t, srv, t.TempDir())
	if err := a.Turn(context.Background(), "Tell me a joke"); err != nil {
		t.Fatal(err)
	}
}

func TestToolCallRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line one\nline two"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := fakeOllama(t,
		toolChunk("read_file", map[string]any{"path": "hello.txt"})+chunk("", true),
		chunk("The file has two lines.", true),
	)
	defer srv.Close()

	a := newTestAgent(t, srv, dir)
	events := record(a)
	if err := a.Turn(context.Background(), "what's in hello.txt?"); err != nil {
		t.Fatal(err)
	}
	// The call is reported before it runs and its outcome after, with what the model is sent.
	if got := events.kinds(); len(got) != 2 || got[0] != EventToolCall || got[1] != EventToolResult {
		t.Fatalf("event kinds = %v, want a tool call then its result", got)
	}
	if call, res := events.events[0], events.events[1]; call.Call.Name != "read_file" || res.Call.ID != call.Call.ID ||
		res.Denied || res.Result.IsError || !strings.Contains(res.Result.Content, "line one") {
		t.Errorf("tool events = %+v", events.events)
	}

	// user, assistant(tool_use), user(tool_result), assistant(text)
	if len(a.Messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(a.Messages))
	}
	res, ok := a.Messages[2].Blocks[0].(chat.ToolResult)
	if !ok {
		t.Fatalf("message 2 block 0 is %T, want ToolResult", a.Messages[2].Blocks[0])
	}
	if res.IsError {
		t.Fatalf("tool errored: %s", res.Content)
	}
	if !strings.Contains(res.Content, "line two") {
		t.Errorf("tool result missing file content: %q", res.Content)
	}
	// Every tool_use must have a result carrying the same ID.
	if res.ID != a.Messages[1].ToolUses()[0].ID {
		t.Error("tool result ID does not match tool use ID")
	}
}

func TestUnknownToolIsReportedNotFatal(t *testing.T) {
	srv := fakeOllama(t,
		toolChunk("delete_everything", map[string]any{})+chunk("", true),
		chunk("Sorry, I'll use the real tools.", true),
	)
	defer srv.Close()

	a := newTestAgent(t, srv, t.TempDir())
	if err := a.Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	res := a.Messages[2].Blocks[0].(chat.ToolResult)
	if !res.IsError || !strings.Contains(res.Content, "read_file") {
		t.Errorf("expected error result listing available tools, got %q", res.Content)
	}
}

func TestRootConfinement(t *testing.T) {
	dir := t.TempDir()
	srv := fakeOllama(t,
		toolChunk("read_file", map[string]any{"path": "../../../etc/passwd"})+chunk("", true),
		chunk("Blocked.", true),
	)
	defer srv.Close()

	a := newTestAgent(t, srv, dir)
	if err := a.Turn(context.Background(), "read passwd"); err != nil {
		t.Fatal(err)
	}
	res := a.Messages[2].Blocks[0].(chat.ToolResult)
	if !res.IsError || !strings.Contains(res.Content, "permission denied") {
		t.Errorf("escape was not blocked: %q", res.Content)
	}
}

func TestWriteApproved(t *testing.T) {
	dir := t.TempDir()
	srv := fakeOllama(t,
		toolChunk("create_file", map[string]any{"path": "new.txt", "contents": "hi"})+chunk("", true),
		chunk("Created.", true),
	)
	defer srv.Close()

	p := &scriptedPrompter{answers: []permissions.Answer{{Choice: permissions.AllowOnce}}}
	a := newTestAgent(t, srv, dir, p)
	if err := a.Turn(context.Background(), "make a file"); err != nil {
		t.Fatal(err)
	}
	if len(p.prompts) != 1 || p.prompts[0].Tool != "create_file" {
		t.Errorf("prompts = %+v, want one for create_file", p.prompts)
	}
	if res := toolResults(t, a, 2); len(res) != 1 || res[0].IsError {
		t.Errorf("tool results = %+v, want one success", res)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "new.txt")); err != nil || string(data) != "hi" {
		t.Errorf("file not written: %q, %v", data, err)
	}
}

func TestWriteDeniedIsReportedNotFatal(t *testing.T) {
	dir := t.TempDir()
	srv := fakeOllama(t,
		toolChunk("create_file", map[string]any{"path": "new.txt"})+chunk("", true),
		chunk("OK, I won't.", true),
	)
	defer srv.Close()

	p := &scriptedPrompter{answers: []permissions.Answer{{Choice: permissions.Deny, Reason: "not now"}}}
	a := newTestAgent(t, srv, dir, p)
	if err := a.Turn(context.Background(), "make a file"); err != nil {
		t.Fatal(err)
	}
	res := toolResults(t, a, 2)
	if len(res) != 1 || !res[0].IsError || !strings.Contains(res[0].Content, "not now") {
		t.Errorf("tool results = %+v, want one denial carrying the reason", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("denied write ran (stat err: %v)", err)
	}
	if got := a.Messages[len(a.Messages)-1].TextContent(); got != "OK, I won't." {
		t.Errorf("turn did not continue after denial: last message %q", got)
	}
}

func TestInterruptedPromptStopsTurn(t *testing.T) {
	dir := t.TempDir()
	// Two calls in one response: the first prompt is interrupted, so the second never runs.
	srv := fakeOllama(t,
		toolChunk("create_file", map[string]any{"path": "a.txt"})+
			toolChunk("create_file", map[string]any{"path": "b.txt"})+chunk("", true),
	)
	defer srv.Close()

	p := &scriptedPrompter{err: permissions.ErrInterrupted}
	a := newTestAgent(t, srv, dir, p)
	err := a.Turn(context.Background(), "make files")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Turn error = %v, want one wrapping context.Canceled", err)
	}
	if len(p.prompts) != 1 {
		t.Errorf("got %d prompts, want 1", len(p.prompts))
	}
	res := toolResults(t, a, 2)
	if len(res) != 2 || !res[0].IsError || !res[1].IsError {
		t.Fatalf("tool results = %+v, want two errors", res)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s was written after an interrupt (stat err: %v)", name, err)
		}
	}
}

func TestNilPermissionsDeniesTools(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := fakeOllama(t,
		toolChunk("read_file", map[string]any{"path": "hello.txt"})+chunk("", true),
		chunk("Can't.", true),
	)
	defer srv.Close()

	a := newTestAgent(t, srv, dir)
	a.Permissions = nil
	if err := a.Turn(context.Background(), "read it"); err != nil {
		t.Fatal(err)
	}
	if res := toolResults(t, a, 2); len(res) != 1 || !res[0].IsError {
		t.Errorf("tool results = %+v, want one error", res)
	}
}

func TestMessageJSONRoundTrip(t *testing.T) {
	orig := chat.Message{
		Role:     chat.RoleAssistant,
		Provider: "ollama",
		Model:    "test-model",
		Blocks: []chat.Block{
			chat.Thinking{Text: "hmm"},
			chat.Text{Text: "here goes"},
			chat.ToolUse{ID: "call_1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
		},
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var back chat.Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Blocks) != 3 {
		t.Fatalf("got %d blocks", len(back.Blocks))
	}
	if _, ok := back.Blocks[2].(chat.ToolUse); !ok {
		t.Errorf("block 2 decoded as %T", back.Blocks[2])
	}
	if back.Model != "test-model" {
		t.Errorf("model lost in round trip")
	}
}

func TestCancellationSettlesToolUses(t *testing.T) {
	srv := fakeOllama(t, toolChunk("read_file", map[string]any{"path": "x"})+chunk("", true))
	defer srv.Close()

	a := newTestAgent(t, srv, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancelled before the turn even starts

	_ = a.Turn(ctx, "go")

	// Whatever happened, no tool_use may be left without a matching result.
	uses, results := 0, 0
	for _, m := range a.Messages {
		for _, b := range m.Blocks {
			switch b.(type) {
			case chat.ToolUse:
				uses++
			case chat.ToolResult:
				results++
			}
		}
	}
	if uses != results {
		t.Errorf("%d tool uses but %d results: transcript is invalid", uses, results)
	}
}

// scriptedProvider replays one scripted event sequence per Stream call.
type scriptedProvider struct {
	scripts [][]provider.Event
	calls   int
	caps    provider.Capabilities
	reqs    []provider.Request // the requests received, in order
}

func (p *scriptedProvider) Name() string                        { return "scripted" }
func (p *scriptedProvider) Model() string                       { return "scripted-model" }
func (p *scriptedProvider) Capabilities() provider.Capabilities { return p.caps }
func (p *scriptedProvider) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	p.reqs = append(p.reqs, req)
	if p.calls >= len(p.scripts) {
		return nil, fmt.Errorf("unscripted request %d", p.calls+1)
	}
	script := p.scripts[p.calls]
	p.calls++
	ch := make(chan provider.Event, len(script))
	for _, ev := range script {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func scriptedAgent(t *testing.T, scripts ...[]provider.Event) *Agent {
	t.Helper()
	a := newTestAgent(t, fakeOllama(t), t.TempDir())
	a.Provider = &scriptedProvider{scripts: scripts}
	return a
}

func TestRefusalStoresNothing(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventTextDelta, Text: "Sure, "},
		{Kind: provider.EventDone, Stop: provider.StopRefusal, Text: "category cyber"},
	})
	err := a.Turn(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "declined") || !strings.Contains(err.Error(), "cyber") {
		t.Fatalf("err = %v", err)
	}
	if len(a.Messages) != 1 {
		t.Errorf("refused output was stored: %#v", a.Messages)
	}
}

func TestMaxTokensDoesNotRunToolCall(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventBlock, Block: chat.ToolUse{ID: "t1", Name: "create_file", Input: json.RawMessage(`{"path":"x.txt"}`)}},
		{Kind: provider.EventDone, Stop: provider.StopMaxTokens},
	})
	err := a.Turn(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "token limit") {
		t.Fatalf("err = %v", err)
	}
	res := toolResults(t, a, 2)
	if len(res) != 1 || !res[0].IsError || !strings.Contains(res[0].Content, "not run") {
		t.Errorf("tool results = %#v", res)
	}
}

func TestFallbackModelIsRecorded(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventBlock, Block: chat.Text{Text: "hi"}},
		{Kind: provider.EventDone, Stop: provider.StopEndTurn, Model: "other-model"},
	})
	if err := a.Turn(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if got := a.Messages[1].Model; got != "other-model" {
		t.Errorf("model = %q", got)
	}
}

// If the stream dies before the provider emits blocks, the text the user saw is kept.
func TestInterruptedStreamKeepsShownText(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventTextDelta, Text: "partial "},
		{Kind: provider.EventTextDelta, Text: "answer"},
		{Kind: provider.EventError, Err: errors.New("connection reset")},
	})
	if err := a.Turn(context.Background(), "hi"); err == nil {
		t.Fatal("want error")
	}
	if len(a.Messages) != 2 || a.Messages[1].TextContent() != "partial answer" {
		t.Errorf("messages = %#v", a.Messages)
	}
}

// memRecorder records what the agent saves, optionally failing.
type memRecorder struct {
	msgs  []chat.Message
	usage []UsageRecord
	calls int
	fail  error
}

func (r *memRecorder) Record(ctx context.Context, firstSeq int, msgs []chat.Message, usage []UsageRecord) error {
	r.calls++
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if r.fail != nil {
		return r.fail
	}
	if firstSeq != len(r.msgs) {
		return errors.New("non-contiguous append")
	}
	r.msgs = append(r.msgs, msgs...)
	r.usage = append(r.usage, usage...)
	return nil
}

func TestRecorderSavesEachStep(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi\n"), 0644)
	srv := fakeOllama(t,
		toolChunk("read_file", map[string]any{"path": "hello.txt"})+chunk("", true),
		chunk("it says hi", true),
	)
	a := newTestAgent(t, srv, root)
	rec := &memRecorder{}
	a.Recorder = rec
	if err := a.Turn(context.Background(), "read it"); err != nil {
		t.Fatal(err)
	}
	// user, assistant(tool call), user(result), assistant(answer)
	if len(rec.msgs) != 4 || rec.calls != 2 {
		t.Fatalf("recorded %d messages in %d calls", len(rec.msgs), rec.calls)
	}
	if len(rec.usage) != 2 || rec.usage[0].Provider != "ollama" {
		t.Errorf("usage = %+v", rec.usage)
	}
	// Nothing new: no extra save.
	if err := a.flush(context.Background()); err != nil || rec.calls != 2 {
		t.Errorf("idle flush: calls=%d err=%v", rec.calls, err)
	}
}

func TestRecorderSavesInterruptedTurn(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventTextDelta, Text: "partial"},
		{Kind: provider.EventError, Err: errors.New("connection reset")},
	})
	rec := &memRecorder{}
	a.Recorder = rec
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // even with ctx cancelled, the turn so far is saved
	a.Turn(ctx, "hi")
	if len(rec.msgs) != 2 {
		t.Errorf("recorded %d messages, want 2", len(rec.msgs))
	}
}

func TestRecorderFailureIsReportedAndRetried(t *testing.T) {
	a := scriptedAgent(t,
		[]provider.Event{{Kind: provider.EventBlock, Block: chat.Text{Text: "one"}}, {Kind: provider.EventDone, Stop: provider.StopEndTurn}},
		[]provider.Event{{Kind: provider.EventBlock, Block: chat.Text{Text: "two"}}, {Kind: provider.EventDone, Stop: provider.StopEndTurn}},
	)
	rec := &memRecorder{fail: errors.New("disk full")}
	a.Recorder = rec
	if err := a.Turn(context.Background(), "a"); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v", err)
	}
	rec.fail = nil
	if err := a.Turn(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	if len(rec.msgs) != 4 {
		t.Errorf("unsaved messages were not retried: recorded %d, want 4", len(rec.msgs))
	}
}

func TestResumeDoesNotReRecord(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{{Kind: provider.EventBlock, Block: chat.Text{Text: "back"}}, {Kind: provider.EventDone, Stop: provider.StopEndTurn}})
	prior := []chat.Message{
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "earlier"}}},
		{Role: chat.RoleAssistant, Blocks: []chat.Block{chat.Text{Text: "reply"}}},
	}
	rec := &memRecorder{msgs: append([]chat.Message(nil), prior...)}
	a.Recorder = rec
	a.Resume(prior)
	if err := a.Turn(context.Background(), "again"); err != nil {
		t.Fatal(err)
	}
	if len(rec.msgs) != 4 {
		t.Errorf("recorded %d messages, want 4", len(rec.msgs))
	}
}

// memAuditor records audit entries, optionally failing.
type memAuditor struct {
	records []AuditRecord
	fail    error
}

func (m *memAuditor) Audit(ctx context.Context, r AuditRecord) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if m.fail != nil {
		return m.fail
	}
	m.records = append(m.records, r)
	return nil
}

func TestAuditRecordsEveryDecision(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0644)
	srv := fakeOllama(t,
		toolChunk("read_file", map[string]any{"path": "a.txt"})+
			toolChunk("create_file", map[string]any{"path": "b.txt", "contents": "x"})+chunk("", true),
		chunk("done", true),
	)
	defer srv.Close()
	p := &scriptedPrompter{answers: []permissions.Answer{{Choice: permissions.Deny, Reason: "no"}}}
	a := newTestAgent(t, srv, dir, p)
	aud := &memAuditor{}
	a.Auditor = aud
	if err := a.Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if len(aud.records) != 2 {
		t.Fatalf("audited %d decisions, want 2", len(aud.records))
	}
	r0, r1 := aud.records[0], aud.records[1]
	if r0.Tool != "read_file" || !r0.Verdict.Allowed || r0.Verdict.Basis != permissions.BasisPolicy || len(r0.Accesses) != 1 {
		t.Errorf("read record = %+v", r0)
	}
	if r1.Tool != "create_file" || r1.Verdict.Allowed || r1.Verdict.Basis != permissions.BasisUserDeny || r1.Verdict.Reason != "no" {
		t.Errorf("create record = %+v", r1)
	}
	calls := a.Messages[1].ToolUses()
	if r0.ToolUseID != calls[0].ID || string(r1.Input) != string(calls[1].Input) {
		t.Errorf("records don't match the tool calls: %+v / %+v", aud.records, calls)
	}
}

func TestAuditFailureBlocksToolAndStopsTurn(t *testing.T) {
	dir := t.TempDir()
	srv := fakeOllama(t,
		toolChunk("create_file", map[string]any{"path": "b.txt", "contents": "x"})+chunk("", true),
	)
	defer srv.Close()
	p := &scriptedPrompter{answers: []permissions.Answer{{Choice: permissions.AllowOnce}}}
	a := newTestAgent(t, srv, dir, p)
	a.Auditor = &memAuditor{fail: errors.New("disk full")}
	err := a.Turn(context.Background(), "go")
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v, want audit failure", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); !os.IsNotExist(err) {
		t.Errorf("tool ran without an audit record (stat err: %v)", err)
	}
	if res := toolResults(t, a, 2); len(res) != 1 || !res[0].IsError || !strings.Contains(res[0].Content, "audit log") {
		t.Errorf("tool results = %+v", res)
	}
}

func TestAuditRecordsInterruptedPrompt(t *testing.T) {
	dir := t.TempDir()
	srv := fakeOllama(t,
		toolChunk("create_file", map[string]any{"path": "b.txt", "contents": "x"})+chunk("", true),
	)
	defer srv.Close()
	a := newTestAgent(t, srv, dir, &scriptedPrompter{err: permissions.ErrInterrupted})
	aud := &memAuditor{}
	a.Auditor = aud
	if err := a.Turn(context.Background(), "go"); !errors.Is(err, permissions.ErrInterrupted) {
		t.Fatalf("err = %v", err)
	}
	if len(aud.records) != 1 || aud.records[0].Verdict.Basis != permissions.BasisPromptFailed {
		t.Errorf("records = %+v", aud.records)
	}
}

// Events carry text exactly as the model and provider sent it; escaping it for display is the
// frontend's job (see the terminal renderer), and the history keeps it as sent too.
func TestEventsCarryRawText(t *testing.T) {
	const text = "hi \x1b]52;c;cGF5bG9hZA==\x07 there\n"
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventTextDelta, Text: text},
		{Kind: provider.EventThinkingDelta, Text: "hmm"},
		{Kind: provider.EventWarning, Text: "careful\x1b[2J"},
		{Kind: provider.EventBlock, Block: chat.Text{Text: text}},
		{Kind: provider.EventDone, Stop: provider.StopEndTurn},
	})
	events := record(a)
	if err := a.Turn(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if got := events.joined(EventText); got != text {
		t.Errorf("text = %q, want %q", got, text)
	}
	if got := events.joined(EventThinking); got != "hmm" {
		t.Errorf("thinking = %q", got)
	}
	if got := events.joined(EventWarning); got != "careful\x1b[2J" {
		t.Errorf("warning = %q", got)
	}
	if got := a.Messages[1].TextContent(); got != text {
		t.Errorf("history was altered: %q", got)
	}
}

func TestContextWindowStopsTurn(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventBlock, Block: chat.ToolUse{ID: "t1", Name: "create_file", Input: json.RawMessage(`{"path":"x.txt"`)}},
		{Kind: provider.EventDone, Stop: provider.StopContextWindow},
	})
	err := a.Turn(context.Background(), "hi")
	if !errors.Is(err, provider.ErrContextWindow) {
		t.Fatalf("err = %v", err)
	}
	if res := toolResults(t, a, 2); len(res) != 1 || !res[0].IsError || !strings.Contains(res[0].Content, "context window") {
		t.Errorf("tool results = %#v", res)
	}
}

func TestStreamErrorOrphanReason(t *testing.T) {
	a := scriptedAgent(t, []provider.Event{
		{Kind: provider.EventBlock, Block: chat.ToolUse{ID: "t1", Name: "read_file", Input: json.RawMessage(`{"path":"x"}`)}},
		{Kind: provider.EventError, Err: errors.New("connection reset")},
	})
	if err := a.Turn(context.Background(), "hi"); err == nil {
		t.Fatal("want error")
	}
	res := toolResults(t, a, 2)
	if len(res) != 1 || strings.Contains(res[0].Content, "interrupted by user") {
		t.Errorf("tool results = %#v", res)
	}
}

func TestResetStartsOver(t *testing.T) {
	rec := &memRecorder{}
	a := scriptedAgent(t,
		[]provider.Event{{Kind: provider.EventBlock, Block: chat.Text{Text: "one"}}, {Kind: provider.EventDone, Stop: provider.StopEndTurn}},
		[]provider.Event{{Kind: provider.EventBlock, Block: chat.Text{Text: "two"}}, {Kind: provider.EventDone, Stop: provider.StopEndTurn}},
	)
	a.Recorder = rec
	if err := a.Turn(context.Background(), "first"); err != nil {
		t.Fatal(err)
	}
	a.Reset()
	next := &memRecorder{} // main points the recorder at a new session, which starts at message 0
	a.Recorder = next
	if err := a.Turn(context.Background(), "second"); err != nil {
		t.Fatal(err)
	}
	if len(a.Messages) != 2 || a.Messages[0].TextContent() != "second" {
		t.Errorf("messages after reset = %#v", a.Messages)
	}
	if len(rec.msgs) != 2 || len(next.msgs) != 2 {
		t.Errorf("recorded %d then %d messages, want 2 and 2", len(rec.msgs), len(next.msgs))
	}
}
