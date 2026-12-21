package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
)

// SSE fixture helpers. These mirror the Messages API wire format; real captures can replace them.

func sse(events ...string) string { return strings.Join(events, "") }

func event(typ string, data map[string]any) string {
	data["type"] = typ
	b, _ := json.Marshal(data)
	return fmt.Sprintf("event: %s\ndata: %s\n\n", typ, b)
}

func messageStart(model string) string {
	return event("message_start", map[string]any{"message": map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": model,
		"content": []any{}, "stop_reason": nil,
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 1, "cache_read_input_tokens": 500, "cache_creation_input_tokens": 30},
	}})
}

func blockStart(i int, block map[string]any) string {
	return event("content_block_start", map[string]any{"index": i, "content_block": block})
}

func delta(i int, d map[string]any) string {
	return event("content_block_delta", map[string]any{"index": i, "delta": d})
}

func blockStop(i int) string { return event("content_block_stop", map[string]any{"index": i}) }

func messageDelta(stop string, details map[string]any) string {
	d := map[string]any{"stop_reason": stop, "stop_sequence": nil, "stop_details": details}
	return event("message_delta", map[string]any{"delta": d, "usage": map[string]any{"output_tokens": 42}})
}

func messageStop() string { return event("message_stop", map[string]any{}) }

func thinkingBlock(i int, text, sig string) string {
	return blockStart(i, map[string]any{"type": "thinking", "thinking": "", "signature": ""}) +
		delta(i, map[string]any{"type": "thinking_delta", "thinking": text}) +
		delta(i, map[string]any{"type": "signature_delta", "signature": sig}) +
		blockStop(i)
}

func textBlock(i int, text string) string {
	return blockStart(i, map[string]any{"type": "text", "text": ""}) +
		delta(i, map[string]any{"type": "text_delta", "text": text}) +
		blockStop(i)
}

func toolBlock(i int, id, name, input string) string {
	return blockStart(i, map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}) +
		delta(i, map[string]any{"type": "input_json_delta", "partial_json": input}) +
		blockStop(i)
}

// fakeAPI serves canned SSE responses in order and records each request.
type fakeAPI struct {
	t         *testing.T
	responses []string
	bodies    [][]byte
	headers   []http.Header
}

func newFake(t *testing.T, responses ...string) (*fakeAPI, *Client) {
	t.Helper()
	f := &fakeAPI{t: t, responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.bodies = append(f.bodies, body)
		f.headers = append(f.headers, r.Header.Clone())
		n := len(f.bodies) - 1
		if n >= len(f.responses) {
			t.Errorf("unexpected request %d", n+1)
			http.Error(w, `{"type":"error","error":{"type":"api_error","message":"no more responses"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, f.responses[n])
	}))
	t.Cleanup(srv.Close)
	c := New("", Options{Effort: "high", ClientOptions: []option.RequestOption{
		option.WithBaseURL(srv.URL),
		option.WithAPIKey("test-key"),
		option.WithMaxRetries(0),
	}})
	return f, c
}

// body decodes request n as generic JSON.
func (f *fakeAPI) body(n int) map[string]any {
	f.t.Helper()
	var m map[string]any
	if err := json.Unmarshal(f.bodies[n], &m); err != nil {
		f.t.Fatalf("request %d is not JSON: %v", n, err)
	}
	return m
}

type result struct {
	text, thinking string
	blocks         []chat.Block
	usage          provider.Usage
	done           provider.Event
	err            error
}

func collect(t *testing.T, c *Client, req provider.Request) result {
	t.Helper()
	events, err := c.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var r result
	for ev := range events {
		switch ev.Kind {
		case provider.EventTextDelta:
			r.text += ev.Text
		case provider.EventThinkingDelta:
			r.thinking += ev.Text
		case provider.EventBlock:
			r.blocks = append(r.blocks, ev.Block)
		case provider.EventUsage:
			r.usage = *ev.Usage
		case provider.EventDone:
			r.done = ev
		case provider.EventError:
			r.err = ev.Err
		}
	}
	return r
}

func userMsg(text string) chat.Message {
	return chat.Message{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: text}}}
}

var testTools = []provider.ToolSpec{
	{Name: "grep", Description: "search", Schema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}},"required":["pattern"],"additionalProperties":false}`)},
	{Name: "read_file", Description: "read", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
}

func TestThinkingSignatureRoundTrips(t *testing.T) {
	f, c := newFake(t,
		sse(messageStart("claude-opus-5-5"), thinkingBlock(0, "pondering", "sig-abc"), textBlock(1, "Hello"), messageDelta("end_turn", nil), messageStop()),
		sse(messageStart("claude-opus-5-5"), textBlock(0, "Again"), messageDelta("end_turn", nil), messageStop()),
	)

	r := collect(t, c, provider.Request{System: "sys", Messages: []chat.Message{userMsg("hi")}})
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.text != "Hello" || r.thinking != "pondering" {
		t.Errorf("deltas: text %q thinking %q", r.text, r.thinking)
	}
	if r.done.Stop != provider.StopEndTurn || r.done.Model != "claude-opus-5-5" {
		t.Errorf("done = %+v", r.done)
	}
	want := provider.Usage{InputTokens: 10, OutputTokens: 42, CacheReadTokens: 500, CacheWriteTokens: 30}
	if r.usage != want {
		t.Errorf("usage = %+v, want %+v", r.usage, want)
	}
	if len(r.blocks) != 2 {
		t.Fatalf("blocks = %#v", r.blocks)
	}
	th, ok := r.blocks[0].(chat.Thinking)
	if !ok || th.Text != "pondering" || !bytes.Contains(th.Raw, []byte(`"sig-abc"`)) {
		t.Fatalf("thinking block = %#v", r.blocks[0])
	}

	// Persist and reload the message, as the session store will, then send it back.
	assistant := chat.Message{Role: chat.RoleAssistant, Blocks: r.blocks, Provider: Name, Model: r.done.Model}
	saved, err := json.Marshal(assistant)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded chat.Message
	if err := json.Unmarshal(saved, &reloaded); err != nil {
		t.Fatal(err)
	}

	collect(t, c, provider.Request{System: "sys", Messages: []chat.Message{userMsg("hi"), reloaded, userMsg("again")}})
	msgs := f.body(1)["messages"].([]any)
	first := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	if first["type"] != "thinking" || first["signature"] != "sig-abc" || first["thinking"] != "pondering" {
		t.Errorf("replayed thinking block = %v", first)
	}
}

func TestRequestShape(t *testing.T) {
	f, c := newFake(t, sse(messageStart("claude-opus-5-5"), textBlock(0, "ok"), messageDelta("end_turn", nil), messageStop()))
	collect(t, c, provider.Request{System: "be terse", Messages: []chat.Message{userMsg("hi")}, Tools: testTools})
	b := f.body(0)

	if b["model"] != DefaultModel || b["max_tokens"] != float64(defaultMaxTokens) || b["stream"] != true {
		t.Errorf("model/max_tokens/stream = %v %v %v", b["model"], b["max_tokens"], b["stream"])
	}
	if cc, ok := b["cache_control"].(map[string]any); !ok || cc["type"] != "ephemeral" {
		t.Errorf("top-level cache_control = %v", b["cache_control"])
	}
	sys := b["system"].([]any)[0].(map[string]any)
	if sys["text"] != "be terse" || sys["cache_control"] == nil {
		t.Errorf("system = %v", sys)
	}
	tools := b["tools"].([]any)
	if len(tools) != 2 || tools[0].(map[string]any)["name"] != "grep" {
		t.Fatalf("tools = %v", tools)
	}
	schema := tools[0].(map[string]any)["input_schema"].(map[string]any)
	if schema["type"] != "object" || schema["additionalProperties"] != false || schema["properties"] == nil {
		t.Errorf("schema = %v", schema)
	}
	if th := b["thinking"].(map[string]any); th["type"] != "adaptive" || th["display"] != "summarized" {
		t.Errorf("thinking = %v", th)
	}
	if oc := b["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Errorf("output_config = %v", oc)
	}
	if b["fallbacks"] != "default" {
		t.Errorf("fallbacks = %v", b["fallbacks"])
	}
	if !strings.Contains(f.headers[0].Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") {
		t.Errorf("anthropic-beta = %q", f.headers[0].Get("Anthropic-Beta"))
	}
}

func TestNoSystemPutsBreakpointOnLastTool(t *testing.T) {
	f, c := newFake(t, sse(messageStart("m"), textBlock(0, "ok"), messageDelta("end_turn", nil), messageStop()))
	collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi")}, Tools: testTools})
	tools := f.body(0)["tools"].([]any)
	if tools[0].(map[string]any)["cache_control"] != nil || tools[1].(map[string]any)["cache_control"] == nil {
		t.Errorf("breakpoint should be on the last tool only: %v", tools)
	}
}

// The cached prefix must serialize identically every time, or every request pays a cache write.
func TestRequestIsByteStable(t *testing.T) {
	c := New("", Options{})
	req := provider.Request{System: "sys", Tools: testTools, Messages: []chat.Message{
		userMsg("hi"),
		{Role: chat.RoleAssistant, Provider: Name, Blocks: []chat.Block{
			chat.ToolUse{ID: "t1", Name: "grep", Input: json.RawMessage(`{"pattern":"x","path":"."}`)},
		}},
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: "t1", Name: "grep", Content: "a:1: x"}}},
	}}
	var first []byte
	for i := 0; i < 20; i++ {
		p, err := c.params(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = b
		} else if !bytes.Equal(first, b) {
			t.Fatalf("serialization differs between runs:\n%s\n%s", first, b)
		}
	}
}

func TestToolUse(t *testing.T) {
	_, c := newFake(t, sse(messageStart("m"),
		textBlock(0, "Looking."),
		toolBlock(1, "toolu_1", "read_file", `{"path":"a.go"}`),
		toolBlock(2, "toolu_2", "grep", `{"pattern":"x"}`),
		messageDelta("tool_use", nil), messageStop()))
	r := collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi")}, Tools: testTools})
	if r.done.Stop != provider.StopToolUse {
		t.Errorf("stop = %v", r.done.Stop)
	}
	msg := chat.Message{Blocks: r.blocks}
	calls := msg.ToolUses()
	if len(calls) != 2 || calls[0].ID != "toolu_1" || calls[1].Name != "grep" {
		t.Fatalf("calls = %#v", calls)
	}
	var in struct{ Path string }
	if err := json.Unmarshal(calls[0].Input, &in); err != nil || in.Path != "a.go" {
		t.Errorf("input = %s (%v)", calls[0].Input, err)
	}
}

func TestRefusalEmitsNoBlocks(t *testing.T) {
	_, c := newFake(t, sse(messageStart("m"), textBlock(0, "Sure, here is"),
		messageDelta("refusal", map[string]any{"type": "refusal", "category": "cyber", "explanation": "declined"}), messageStop()))
	r := collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi")}})
	if r.done.Stop != provider.StopRefusal {
		t.Fatalf("stop = %v", r.done.Stop)
	}
	if len(r.blocks) != 0 {
		t.Errorf("refusal emitted blocks: %#v", r.blocks)
	}
	if !strings.Contains(r.done.Text, "cyber") {
		t.Errorf("detail = %q", r.done.Text)
	}
}

// After a mid-stream fallback, the declined attempt's thinking and tool calls are dropped (they must
// not run or be echoed), its text is kept, and the fallback marker stays in place.
func TestMidStreamFallback(t *testing.T) {
	fallback := map[string]any{"type": "fallback",
		"from":    map[string]any{"model": "claude-opus-5-5"},
		"to":      map[string]any{"model": "claude-opus-4-8"},
		"trigger": map[string]any{"type": "refusal", "category": "cyber"}}
	f, c := newFake(t,
		sse(messageStart("claude-opus-5-5"),
			thinkingBlock(0, "declined thinking", "sig-old"),
			textBlock(1, "Partial "),
			toolBlock(2, "toolu_bad", "read_file", `{"path":"x"}`),
			blockStart(3, fallback), blockStop(3),
			thinkingBlock(4, "fallback thinking", "sig-new"),
			textBlock(5, "answer"),
			messageDelta("end_turn", nil), messageStop()),
		sse(messageStart("claude-opus-4-8"), textBlock(0, "ok"), messageDelta("end_turn", nil), messageStop()),
	)
	r := collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi")}})
	if r.done.Model != "claude-opus-4-8" {
		t.Errorf("model = %q, want the fallback model", r.done.Model)
	}
	var kinds []string
	for _, b := range r.blocks {
		kinds = append(kinds, string(b.Kind()))
	}
	if got := strings.Join(kinds, ","); got != "text,opaque,thinking,text" {
		t.Fatalf("blocks = %s: %#v", got, r.blocks)
	}
	if calls := (chat.Message{Blocks: r.blocks}).ToolUses(); len(calls) != 0 {
		t.Errorf("declined attempt's tool call survived: %#v", calls)
	}

	assistant := chat.Message{Role: chat.RoleAssistant, Provider: Name, Blocks: r.blocks}
	collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi"), assistant, userMsg("more")}})
	content := f.body(1)["messages"].([]any)[1].(map[string]any)["content"].([]any)
	var types []string
	for _, b := range content {
		types = append(types, b.(map[string]any)["type"].(string))
	}
	if got := strings.Join(types, ","); got != "text,fallback,thinking,text" {
		t.Errorf("echoed content = %s", got)
	}
	if fb := content[1].(map[string]any); fb["to"].(map[string]any)["model"] != "claude-opus-4-8" {
		t.Errorf("fallback block = %v", fb)
	}
}

func TestOtherProvidersBlocksAreDowngraded(t *testing.T) {
	f, c := newFake(t, sse(messageStart("m"), textBlock(0, "ok"), messageDelta("end_turn", nil), messageStop()))
	msgs := []chat.Message{
		userMsg("hi"),
		{Role: chat.RoleAssistant, Provider: "ollama", Blocks: []chat.Block{
			chat.Thinking{Text: "local reasoning"},
			chat.Text{Text: ""},
			chat.ToolUse{ID: "call_1", Name: "read_file", Input: json.RawMessage(`{"path":"a"`)}, // truncated JSON
		}},
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: "call_1", Name: "read_file", IsError: true}}},
		{Role: chat.RoleAssistant, Provider: "ollama", Blocks: []chat.Block{chat.Thinking{Text: "only thinking"}}},
		userMsg("next"),
	}
	r := collect(t, c, provider.Request{Messages: msgs})
	if r.err != nil {
		t.Fatalf("request failed: %v", r.err)
	}
	sent := f.body(0)["messages"].([]any)
	if len(sent) != 4 {
		t.Fatalf("want the thinking-only message dropped, got %d messages: %s", len(sent), f.bodies[0])
	}
	asst := sent[1].(map[string]any)["content"].([]any)
	if len(asst) != 1 || asst[0].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("assistant content = %v", asst)
	}
	if in := asst[0].(map[string]any)["input"].(map[string]any); len(in) != 0 {
		t.Errorf("invalid tool input should be sent as {}, got %v", in)
	}
	res := sent[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if res["is_error"] != true || res["content"] == "" {
		t.Errorf("tool result = %v", res)
	}
}

func TestStreamErrorIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	}))
	defer srv.Close()
	c := New("", Options{ClientOptions: []option.RequestOption{
		option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMaxRetries(0),
	}})
	r := collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi")}})
	if r.err == nil || !strings.Contains(r.err.Error(), "429") {
		t.Errorf("err = %v, want a 429", r.err)
	}
}

func TestPromptTooLongIsAContextWindowError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`)
	}))
	defer srv.Close()
	c := New("", Options{ClientOptions: []option.RequestOption{
		option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMaxRetries(0),
	}})
	r := collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi")}})
	if !errors.Is(r.err, provider.ErrContextWindow) || !strings.Contains(r.err.Error(), "210000 tokens") {
		t.Errorf("err = %v, want a context window error", r.err)
	}
}

func TestLoadLimits(t *testing.T) {
	var streamBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models/claude-test":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"type":"model","id":"claude-test","display_name":"Test","created_at":"2026-01-01T00:00:00Z",`+
				`"max_input_tokens":200000,"max_tokens":32000}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
			streamBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sse(messageStart("claude-test"), textBlock(0, "ok"), messageDelta("end_turn", nil), messageStop()))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := New("claude-test", Options{ClientOptions: []option.RequestOption{
		option.WithBaseURL(srv.URL), option.WithAPIKey("test-key"), option.WithMaxRetries(0),
	}})

	if got := c.Capabilities().MaxInputTokens; got != 0 {
		t.Errorf("MaxInputTokens before lookup = %d, want 0 (unknown)", got)
	}
	if err := c.LoadLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.Capabilities().MaxInputTokens; got != 200000 {
		t.Errorf("MaxInputTokens = %d", got)
	}

	// The default response limit is lowered to the model's maximum.
	collect(t, c, provider.Request{Messages: []chat.Message{userMsg("hi")}})
	var b map[string]any
	if err := json.Unmarshal(streamBody, &b); err != nil {
		t.Fatal(err)
	}
	if b["max_tokens"] != float64(32000) {
		t.Errorf("max_tokens = %v, want the model's 32000", b["max_tokens"])
	}
}
