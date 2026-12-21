package ollama

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
)

// serve answers every request with body and records the last request it received.
func serve(t *testing.T, body string, got *wireRequest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			if err := json.NewDecoder(r.Body).Decode(got); err != nil {
				t.Errorf("decode request: %v", err)
			}
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func line(v map[string]any) string {
	b, _ := json.Marshal(v)
	return string(b) + "\n"
}

// collect runs one request and returns its events.
func collect(t *testing.T, c *Client) []provider.Event {
	t.Helper()
	ch, err := c.Stream(context.Background(), provider.Request{
		Messages: []chat.Message{{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var evs []provider.Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	return evs
}

func find(evs []provider.Event, kind provider.EventKind) *provider.Event {
	for i := range evs {
		if evs[i].Kind == kind {
			return &evs[i]
		}
	}
	return nil
}

func TestStreamEndingEarlyIsAnError(t *testing.T) {
	srv := serve(t, line(map[string]any{"message": map[string]any{"content": "partial"}, "done": false}), nil)
	evs := collect(t, New(srv.URL, "m"))
	if e := find(evs, provider.EventError); e == nil || !strings.Contains(e.Err.Error(), "ended before") {
		t.Fatalf("events = %+v, want an error", evs)
	}
	if find(evs, provider.EventDone) != nil || find(evs, provider.EventBlock) != nil {
		t.Errorf("a cut-off response was reported complete: %+v", evs)
	}
}

func TestLengthDoneReasonIsMaxTokens(t *testing.T) {
	srv := serve(t, line(map[string]any{"message": map[string]any{"content": "cut"}, "done": true, "done_reason": "length"}), nil)
	done := find(collect(t, New(srv.URL, "m")), provider.EventDone)
	if done == nil || done.Stop != provider.StopMaxTokens {
		t.Fatalf("done = %+v", done)
	}
}

func TestNumCtxIsSentAndNearlyFullWindowWarns(t *testing.T) {
	var req wireRequest
	srv := serve(t, line(map[string]any{"message": map[string]any{"content": "ok"}, "done": true, "done_reason": "stop",
		"prompt_eval_count": 7900, "eval_count": 100}), &req)
	c := New(srv.URL, "m")
	c.NumCtx = 8192
	evs := collect(t, c)
	if got := req.Options["num_ctx"]; got != float64(8192) {
		t.Errorf("num_ctx = %v", got)
	}
	if w := find(evs, provider.EventWarning); w == nil || !strings.Contains(w.Text, "8192") {
		t.Errorf("no warning for a full window: %+v", evs)
	}

	// Plenty of room: no warning. No NumCtx: the option is left to the server.
	srv = serve(t, line(map[string]any{"message": map[string]any{"content": "ok"}, "done": true,
		"prompt_eval_count": 100, "eval_count": 10}), &req)
	req = wireRequest{}
	c = New(srv.URL, "m")
	if evs := collect(t, c); find(evs, provider.EventWarning) != nil {
		t.Error("unexpected warning")
	}
	if req.Options != nil {
		t.Errorf("options sent without NumCtx: %v", req.Options)
	}
}

func TestToWireJoinsTextBlocks(t *testing.T) {
	msgs := toWire([]chat.Message{{Role: chat.RoleAssistant, Blocks: []chat.Block{
		chat.Text{Text: "first"}, chat.Text{Text: ""}, chat.Text{Text: "second"},
	}}})
	if len(msgs) != 1 || msgs[0].Content != "first\nsecond" {
		t.Errorf("got %+v", msgs)
	}
}
