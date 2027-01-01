package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
)

// The streams follow the format of Loom's source (loom/serve/service/text/http.c and tool_calls.c): a role
// event, deltas, all tool calls in one event, the finish reason, usage, then [DONE].

const (
	role  = `data: {"id":"chatcmpl-7","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n"
	usage = `data: {"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107,"prompt_tokens_details":{"cached_tokens":60}},"timings":{"prompt_n":40}}` + "\n\n"
	done  = "data: [DONE]\n\n"
)

func delta(fields string) string {
	return `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{` + fields + `},"finish_reason":null}]}` + "\n\n"
}

func finish(reason string) string {
	return `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"` + reason + `"}]}` + "\n\n"
}

func call(index int, name, args string) string {
	q, _ := json.Marshal(args)
	return fmt.Sprintf(`{"index":%d,"id":"call_7_%d","type":"function","function":{"name":"%s","arguments":%s}}`, index, index, name, q)
}

func calls(cs ...string) string { return delta(`"tool_calls":[` + strings.Join(cs, ",") + `]`) }

// serve answers every request with status and body, recording the last request and its headers.
func serve(t *testing.T, status int, body string, got *wireRequest, header *http.Header) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			if err := json.NewDecoder(r.Body).Decode(got); err != nil {
				t.Errorf("decode request: %v", err)
			}
		}
		if header != nil {
			*header = r.Header.Clone()
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

var hello = provider.Request{
	System:   "be brief",
	Messages: []chat.Message{{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "hi"}}}},
}

type result struct {
	text, thinking string
	blocks         []chat.Block
	usage          *provider.Usage
	done           *provider.Event
	err            error
}

func collect(t *testing.T, c *Client) result {
	t.Helper()
	ch, err := c.Stream(context.Background(), hello)
	if err != nil {
		return result{err: err}
	}
	var r result
	for ev := range ch {
		switch ev.Kind {
		case provider.EventTextDelta:
			r.text += ev.Text
		case provider.EventThinkingDelta:
			r.thinking += ev.Text
		case provider.EventBlock:
			r.blocks = append(r.blocks, ev.Block)
		case provider.EventUsage:
			r.usage = ev.Usage
		case provider.EventDone:
			r.done = &ev
		case provider.EventError:
			r.err = ev.Err
		}
	}
	return r
}

func stream(t *testing.T, body string) result {
	t.Helper()
	return collect(t, New(serve(t, 200, body, nil, nil).URL, "m", Options{MaxTokens: 100}))
}

func TestTextThinkingAndUsage(t *testing.T) {
	r := stream(t, role+": keep-alive\n\n"+delta(`"reasoning_content":"hmm"`)+delta(`"content":"Hel"`)+delta(`"content":"lo"`)+
		finish("stop")+usage+done)
	if r.err != nil || r.text != "Hello" || r.thinking != "hmm" {
		t.Fatalf("result = %+v", r)
	}
	if len(r.blocks) != 2 || r.blocks[0].(chat.Thinking).Text != "hmm" || r.blocks[1].(chat.Text).Text != "Hello" {
		t.Errorf("blocks = %+v", r.blocks)
	}
	if want := (provider.Usage{InputTokens: 40, CacheReadTokens: 60, OutputTokens: 7}); r.usage == nil || *r.usage != want {
		t.Errorf("usage = %+v, want %+v", r.usage, want)
	}
	if r.done == nil || r.done.Stop != provider.StopEndTurn {
		t.Errorf("done = %+v", r.done)
	}
}

func TestRequest(t *testing.T) {
	var req wireRequest
	var header http.Header
	srv := serve(t, 200, role+finish("stop")+done, &req, &header)
	collect(t, New(srv.URL+"/v1/", "m", Options{MaxTokens: 100, ReasoningEffort: "low", APIKey: "k"}))
	if req.Model != "m" || !req.Stream || !req.StreamOptions.IncludeUsage || req.MaxTokens != 100 || req.ReasoningEffort != "low" {
		t.Errorf("request = %+v", req)
	}
	if len(req.Messages) != 2 || req.Messages[0].Role != "system" || req.Messages[1].Content != "hi" {
		t.Errorf("messages = %+v", req.Messages)
	}
	if got := header.Get("Authorization"); got != "Bearer k" {
		t.Errorf("Authorization = %q", got)
	}
	collect(t, New(srv.URL, "m", Options{MaxTokens: 100}))
	if got, ok := header["Authorization"]; ok {
		t.Errorf("Authorization = %q without a key", got)
	}
}

// Loom numbers calls from a counter that restarts with the server, so the same IDs come back.
func TestToolCallsGetTheirOwnIDs(t *testing.T) {
	body := role + calls(call(0, "read_file", `{"path":"a"}`), call(1, "grep", "")) + finish("tool_calls") + done
	seen := map[string]bool{}
	for range 2 {
		r := stream(t, body)
		if r.err != nil || len(r.blocks) != 2 || r.done.Stop != provider.StopToolUse {
			t.Fatalf("result = %+v", r)
		}
		a, b := r.blocks[0].(chat.ToolUse), r.blocks[1].(chat.ToolUse)
		if a.Name != "read_file" || string(a.Input) != `{"path":"a"}` || b.Name != "grep" || string(b.Input) != "{}" {
			t.Errorf("calls = %+v %+v", a, b)
		}
		for _, id := range []string{a.ID, b.ID} {
			if seen[id] || len(id) != 9 {
				t.Errorf("ID %q is repeated or not nine characters", id)
			}
			seen[id] = true
		}
	}
}

func TestToolCallInPieces(t *testing.T) {
	r := stream(t, role+calls(call(0, "a", `{"x"`))+calls(call(1, "b", `{}`))+
		calls(`{"index":0,"function":{"arguments":":1}"}}`)+finish("tool_calls")+done)
	if r.err != nil || len(r.blocks) != 2 {
		t.Fatalf("result = %+v", r)
	}
	if c := r.blocks[0].(chat.ToolUse); c.Name != "a" || string(c.Input) != `{"x":1}` {
		t.Errorf("call = %s %s", c.Name, c.Input)
	}
}

func TestLargeToolCall(t *testing.T) {
	args := `{"content":"` + strings.Repeat("x", 1<<20) + `"}`
	r := stream(t, role+calls(call(0, "create_file", args))+finish("tool_calls")+done)
	if r.err != nil || len(r.blocks) != 1 || string(r.blocks[0].(chat.ToolUse).Input) != args {
		t.Fatalf("err = %v, %d blocks", r.err, len(r.blocks))
	}
}

// Arguments that aren't JSON must still be storable, be rejected by the tool, and go back as an object.
func TestInvalidArguments(t *testing.T) {
	r := stream(t, role+calls(call(0, "read_file", `{"path": oops`))+finish("tool_calls")+done)
	if r.err != nil || len(r.blocks) != 1 {
		t.Fatalf("result = %+v", r)
	}
	use := r.blocks[0].(chat.ToolUse)
	if _, err := json.Marshal(use); err != nil {
		t.Errorf("the call can't be stored: %v", err)
	}
	var in struct{ Path string }
	if json.Unmarshal(use.Input, &in) == nil {
		t.Errorf("a tool would accept the input %s", use.Input)
	}
	for _, input := range []string{string(use.Input), "null", "[1]", "not json"} {
		var fields map[string]any
		if err := json.Unmarshal([]byte(historyArgs(json.RawMessage(input))), &fields); err != nil || fields["invalid_arguments"] == nil && input != "null" {
			t.Errorf("historyArgs(%s) = %s", input, historyArgs(json.RawMessage(input)))
		}
	}
	if got := historyArgs(json.RawMessage(`{"a": 1}`)); got != `{"a": 1}` {
		t.Errorf("valid input changed to %s", got)
	}
}

func TestIncompleteOrBadStreamsAreErrors(t *testing.T) {
	tool := calls(call(0, "bash", `{"command":"ls"}`))
	for name, tc := range map[string]struct{ body, want string }{
		"cut off":               {role + tool, "ended before"},
		"no DONE":               {role + tool + finish("tool_calls"), "ended before"},
		"no finish reason":      {role + tool + done, "without saying why"},
		"unknown finish reason": {role + tool + finish("error") + done, "unknown reason"},
		"error, then DONE":      {role + tool + `data: {"error":{"message":"bad framing","code":"INTERNAL","type":"loom_output_error"}}` + "\n\n" + done, "bad framing (INTERNAL)"},
		"error, no DONE":        {role + `data: {"error":{"message":"gone"}}` + "\n\n", "gone"},
		"error as a string":     {role + `data: {"error":"gone"}` + "\n\n", "gone"},
		"not JSON":              {role + "data: {oops\n\n" + done, "can't be read"},
		"unnamed call":          {role + calls(call(0, "", "{}")) + finish("tool_calls") + done, "without naming"},
		"line too long":         {role + "data: " + strings.Repeat("x", maxLine+1), "too long"},
		"not a stream":          {`{"choices":[]}`, "ended before"},
	} {
		r := stream(t, tc.body)
		if r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
			t.Errorf("%s: err = %.200v, want %q", name, r.err, tc.want)
		}
		if r.done != nil || len(r.blocks) > 0 {
			t.Errorf("%s: reported complete, with %d blocks", name, len(r.blocks))
		}
	}
}

func TestStopReasons(t *testing.T) {
	tool := calls(call(0, "bash", `{}`))
	for _, tc := range []struct {
		body   string
		want   provider.StopReason
		blocks int
	}{
		{tool + finish("length"), provider.StopMaxTokens, 1}, // the loop doesn't run these calls
		{tool + finish("stop"), provider.StopToolUse, 1},
		{delta(`"content":"no"`) + finish("content_filter"), provider.StopRefusal, 0},
	} {
		r := stream(t, role+tc.body+done)
		if r.err != nil || r.done == nil || r.done.Stop != tc.want || len(r.blocks) != tc.blocks {
			t.Errorf("%s: result = %+v", tc.want, r)
		}
	}
}

func TestContextOverflow(t *testing.T) {
	for _, tc := range []struct {
		code, msg string
		want      bool
	}{
		{`"OUT_OF_RANGE"`, "20000 input tokens exceed the available context size of 16384 tokens; compact history or shorten the prompt", true},
		{`"OUT_OF_RANGE"`, "request exceeds the available context size of 16384 tokens: 9000 input tokens and max_tokens=8192 require 17191 stored tokens", true},
		{`"context_length_exceeded"`, "too long", true},
		{`"OUT_OF_RANGE"`, "top_p is out of range", false},
		{`400`, "nope", false},
	} {
		body := fmt.Sprintf(`{"error":{"message":%q,"code":%s,"type":"loom_request_error"}}`, tc.msg, tc.code)
		r := collect(t, New(serve(t, 400, body, nil, nil).URL, "m", Options{}))
		if r.err == nil || errors.Is(r.err, provider.ErrContextWindow) != tc.want || !strings.Contains(r.err.Error(), tc.msg) {
			t.Errorf("%s %s: err = %v", tc.code, tc.msg, r.err)
		}
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	r := collect(t, New(srv.URL, "m", Options{APIKey: "k"}))
	if r.err == nil || !strings.Contains(r.err.Error(), "redirected") || reached {
		t.Errorf("err = %v, reached = %v", r.err, reached)
	}
}

func TestCancelClosesTheStream(t *testing.T) {
	gone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(role + delta(`"content":"a"`)))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := New(srv.URL, "m", Options{}).Stream(ctx, hello)
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	cancel()
	timeout := time.After(5 * time.Second)
	for ch != nil || gone != nil {
		select {
		case ev, ok := <-ch:
			if !ok {
				ch = nil
			} else if ev.Kind == provider.EventDone {
				t.Error("a cancelled response was reported complete")
			}
		case <-gone:
			gone = nil
		case <-timeout:
			t.Fatal("the stream or the request outlived the cancellation")
		}
	}
}

func TestToWire(t *testing.T) {
	got := toWire([]chat.Message{
		{Role: chat.RoleAssistant, Blocks: []chat.Block{
			chat.Thinking{Text: "hmm"}, chat.Text{Text: "one"}, chat.Text{}, chat.Text{Text: "two"},
			chat.ToolUse{ID: "c1", Name: "grep", Input: json.RawMessage(`{"q":1}`)},
			chat.Opaque{Provider: "anthropic"},
		}},
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "go on"}, chat.ToolResult{ID: "c1", Name: "grep", Content: "found"}}},
		{Role: chat.RoleAssistant, Blocks: []chat.Block{chat.Opaque{Provider: "anthropic"}}}, // nothing to send
	})
	b, _ := json.Marshal(got)
	want := `[{"role":"assistant","content":"one\ntwo","reasoning_content":"hmm","tool_calls":[{"id":"c1","type":"function","function":{"name":"grep","arguments":"{\"q\":1}"}}]},` +
		`{"role":"tool","content":"found","tool_call_id":"c1"},{"role":"user","content":"go on"}]`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
}

func TestLoadLimits(t *testing.T) {
	list := `{"data":[{"id":"other","context_length":5},{"id":"m","context_length":32768,"limits":{"max_output_tokens":9000}},{"id":"plain"}]}`
	for name, tc := range map[string]struct {
		model         string
		opts          Options
		input, output int
		warnings      int
		err           string
	}{
		"fits":                  {"m", Options{MaxTokens: 8000}, 24768, 8000, 0, ""},
		"output limited":        {"m", Options{MaxTokens: 20000}, 23768, 9000, 1, ""},
		"smaller window chosen": {"m", Options{MaxTokens: 8000, ContextWindow: 10000}, 5000, 5000, 1, ""},
		"larger window chosen":  {"m", Options{MaxTokens: 8000, ContextWindow: 99999}, 24768, 8000, 1, ""},
		"not reported":          {"plain", Options{MaxTokens: 8000}, 0, 8000, 0, ""},
		"not reported, set":     {"plain", Options{MaxTokens: 8000, ContextWindow: 20000}, 12000, 8000, 0, ""},
		"unknown model":         {"x", Options{MaxTokens: 8000, ContextWindow: 20000}, 12000, 8000, 0, "it has: other, m, plain"},
	} {
		c := New(serve(t, 200, list, nil, nil).URL, tc.model, tc.opts)
		warnings, err := c.LoadLimits(context.Background())
		if c.Capabilities().MaxInputTokens != tc.input || c.maxTokens != tc.output || len(warnings) != tc.warnings {
			t.Errorf("%s: input %d, output %d, warnings %q", name, c.Capabilities().MaxInputTokens, c.maxTokens, warnings)
		}
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := New(serve(t, 500, "broken", nil, nil).URL, "m", Options{}).LoadLimits(context.Background()); err == nil {
		t.Error("a failed lookup gave no error")
	}
}
