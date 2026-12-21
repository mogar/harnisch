package agent

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/provider/ollama"
)

func TestMeterCalibratesFromUsage(t *testing.T) {
	var m contextMeter
	if got := m.estimate(3000); got != 1000 {
		t.Errorf("uncalibrated estimate = %d, want %d at the default rate", got, 1000)
	}

	m.observe(4000, provider.Usage{InputTokens: 1000})
	if got := m.estimate(6000); got != 1500 {
		t.Errorf("estimate = %d, want 1500 at the measured 4 bytes per token", got)
	}

	// Cached tokens are part of the prompt.
	m.observe(5000, provider.Usage{InputTokens: 100, CacheReadTokens: 800, CacheWriteTokens: 100})
	if got := m.estimate(5000); got != 1000 {
		t.Errorf("estimate = %d, want 1000 counting cached tokens", got)
	}

	// Reports that can't be the whole prompt are ignored.
	for _, u := range []provider.Usage{{}, {InputTokens: 10}, {InputTokens: 100000}} {
		m.observe(5000, u)
		if got := m.estimate(5000); got != 1000 {
			t.Errorf("after %+v: estimate = %d, want the earlier rate kept", u, got)
		}
	}
}

func TestRequestBytesCountsEverythingSent(t *testing.T) {
	msgs := []chat.Message{
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "abcd"}}},
		{Role: chat.RoleAssistant, Blocks: []chat.Block{
			chat.Thinking{Text: "hm", Raw: json.RawMessage(`{"signature":"xxxxxxxxxxxxxxxx"}`)},
			chat.ToolUse{ID: "1", Name: "ls", Input: json.RawMessage(`{}`)},
		}},
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: "1", Name: "ls", Content: "a.go"}}},
	}
	tools := []provider.ToolSpec{{Name: "ls", Description: "list", Schema: json.RawMessage(`{}`)}}
	want := len("sys") + (2 + 4 + 2) + 3*messageOverhead + 4 + 2 + (1 + 2 + 2) + (1 + 2 + 4)
	if got := requestBytes("sys", tools, msgs); got != want {
		t.Errorf("requestBytes = %d, want %d", got, want)
	}
}

func TestOversizedRequestIsNotSent(t *testing.T) {
	srv := fakeOllama(t) // any request fails the test
	defer srv.Close()
	a := newTestAgent(t, srv, t.TempDir())
	c := a.Provider.(*ollama.Client)
	c.NumCtx, c.NumPredict = 2000, 1000 // room for about 3000 bytes before calibration

	err := a.Turn(t.Context(), strings.Repeat("x", 4000), io.Discard)
	if !errors.Is(err, provider.ErrContextWindow) || !strings.Contains(err.Error(), "not sent") {
		t.Fatalf("err = %v", err)
	}
	if len(a.Messages) != 0 {
		t.Errorf("the unsent message was kept: %d messages", len(a.Messages))
	}
	if use := a.ContextUse(); use.Limit != 1000 || use.Tokens >= use.Limit {
		t.Errorf("ContextUse = %+v", use)
	}
}

func TestContextUseFollowsReportedTokens(t *testing.T) {
	// The provider reports 4 bytes per token for the request the agent will send.
	idle := fakeOllama(t)
	defer idle.Close()
	sizer := &Agent{System: "test", Tools: newTestAgent(t, idle, t.TempDir()).Tools}
	first := []chat.Message{{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "hi"}}}}
	reqBytes := requestBytes(sizer.System, sizer.toolSpecs(), first)
	reply, _ := json.Marshal(map[string]any{
		"message": map[string]any{"role": "assistant", "content": "ok"}, "done": true,
		"prompt_eval_count": reqBytes / 4, "eval_count": 1,
	})
	srv := fakeOllama(t, string(reply)+"\n")
	defer srv.Close()
	a := newTestAgent(t, srv, t.TempDir())
	a.Provider.(*ollama.Client).NumCtx = 4096

	if err := a.Turn(t.Context(), "hi", io.Discard); err != nil {
		t.Fatal(err)
	}
	if r := a.meter.bytesPerToken; r < 3.99 || r > 4.01 {
		t.Errorf("bytes per token = %v, want 4 from the report", r)
	}
	use := a.ContextUse()
	wantTokens := (requestBytes(a.System, a.toolSpecs(), a.Messages) + 3) / 4
	if use.Limit != 4096 || use.Tokens != wantTokens {
		t.Errorf("ContextUse = %+v, want %d tokens of 4096", use, wantTokens)
	}
	if s := use.String(); !strings.Contains(s, "of 4.1k tokens") {
		t.Errorf("String = %q", s)
	}
	if s := (ContextUse{Tokens: 1234}).String(); !strings.Contains(s, "1.2k") || !strings.Contains(s, "unknown") {
		t.Errorf("String without a limit = %q", s)
	}
}
