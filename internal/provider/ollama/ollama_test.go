package ollama

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func TestOptionsAndInputBudget(t *testing.T) {
	var req wireRequest
	srv := serve(t, line(map[string]any{"message": map[string]any{"content": "ok"}, "done": true}), &req)
	c := New(srv.URL, "m")
	c.NumCtx, c.NumPredict = 8192, 1024
	collect(t, c)
	if req.Options["num_ctx"] != float64(8192) || req.Options["num_predict"] != float64(1024) {
		t.Errorf("options = %v", req.Options)
	}
	if got := c.Capabilities().MaxInputTokens; got != 8192-1024 {
		t.Errorf("MaxInputTokens = %d, want the window less the response reserve", got)
	}

	// Unset, the options are left to the server and the budget is unknown.
	req = wireRequest{}
	c = New(srv.URL, "m")
	collect(t, c)
	if req.Options != nil {
		t.Errorf("options sent without NumCtx or NumPredict: %v", req.Options)
	}
	for _, tc := range []struct{ ctx, predict, want int }{
		{0, 0, 0}, {0, 512, 0}, {4096, 0, 4096}, {4096, 4096, 0},
	} {
		c.NumCtx, c.NumPredict = tc.ctx, tc.predict
		if got := c.Capabilities().MaxInputTokens; got != tc.want {
			t.Errorf("NumCtx %d NumPredict %d: MaxInputTokens = %d, want %d", tc.ctx, tc.predict, got, tc.want)
		}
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

// The conversation goes only where the user said.
func TestRedirectIsNotFollowed(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	_, err := New(srv.URL, "m").Stream(context.Background(), provider.Request{})
	if err == nil || !strings.Contains(err.Error(), "redirected") || reached {
		t.Errorf("err = %v, reached = %v", err, reached)
	}
}

// Ollama sends nothing until the model is loaded, which takes minutes for a large one on a slow disk.
func TestWaitsForTheModelToLoad(t *testing.T) {
	c := New("http://localhost:11434", "m")
	if got := c.HTTP.Transport.(*http.Transport).ResponseHeaderTimeout; got < 5*time.Minute {
		t.Errorf("gives up after %s", got)
	}
}
