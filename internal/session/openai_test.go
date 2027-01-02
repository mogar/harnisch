package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeOpenAI serves a model "m" and answers chat requests with the given streams, in order. It returns
// the Authorization headers it received.
func fakeOpenAI(t *testing.T, streams ...string) (*httptest.Server, *[]string) {
	t.Helper()
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Authorization"))
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"m","context_length":65536}]}`))
			return
		}
		if r.URL.Path != "/v1/chat/completions" || len(streams) == 0 {
			t.Errorf("unexpected request for %s", r.URL.Path)
			return
		}
		w.Write([]byte(streams[0]))
		streams = streams[1:]
	}))
	t.Cleanup(srv.Close)
	return srv, &keys
}

func openAIOptions(t *testing.T, srv *httptest.Server) Options {
	t.Helper()
	cfg, ws := setup(t, srv)
	cfg.Provider = "openai"
	cfg.OpenAI.Host, cfg.OpenAI.Model = srv.URL, "m"
	return Options{Config: cfg, Workspace: ws}
}

// A call whose arguments aren't JSON must reach the model as an error and the store intact, rather than
// stop the session.
func TestOpenAIInvalidToolArguments(t *testing.T) {
	srv, _ := fakeOpenAI(t,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1_0","function":{"name":"read_file","arguments":"{\"path\": oops"}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n",
		`data: {"choices":[{"delta":{"content":"Sorry."},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	opts := openAIOptions(t, srv)
	opts.Store = openStore(t)
	s := start(t, opts)
	if info := s.Info(); info.Provider != "openai" || info.Model != "m" || len(info.Warnings) != 0 {
		t.Errorf("info = %+v", info)
	}
	if got, want := s.ContextUse().Limit, 65536-opts.Config.OpenAI.MaxTokens; got != want {
		t.Errorf("limit = %d, want %d", got, want)
	}
	if err := s.Send(context.Background(), "read it"); err != nil {
		t.Fatal(err)
	}
	msgs, err := opts.Store.Messages(context.Background(), s.ID())
	if err != nil || len(msgs) != 4 {
		t.Fatalf("stored %d messages, err %v", len(msgs), err)
	}
}

func TestOpenAIKeyAndWarnings(t *testing.T) {
	srv, keys := fakeOpenAI(t)
	opts := openAIOptions(t, srv)
	t.Setenv("OPENAI_API_KEY", "must-not-be-sent")
	start(t, opts)
	opts.Config.OpenAI.APIKeyEnv = "HARNISCH_TEST_KEY"
	t.Setenv("HARNISCH_TEST_KEY", "secret")
	start(t, opts)
	if got := strings.Join(*keys, "|"); got != "|Bearer secret" {
		t.Errorf("keys sent = %q", got)
	}

	t.Setenv("HARNISCH_TEST_KEY", "")
	opts.Config.OpenAI.Model = "missing"
	warnings := strings.Join(start(t, opts).Info().Warnings, "\n")
	for _, want := range []string{"HARNISCH_TEST_KEY, which isn't set", `no model "missing"; it has: m`, "context window is unknown"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings lack %q:\n%s", want, warnings)
		}
	}
}

func TestExposed(t *testing.T) {
	for host, want := range map[string]bool{
		"http://localhost:8080":       false,
		"http://127.0.0.1:8080":       false,
		"http://[::1]:8080":           false,
		"https://box.lan":             false,
		"http://192.168.1.5:8080":     true,
		"http://box.lan:8080":         true,
		"http://localhost.evil.com":   true,
		"http://localhost@10.0.0.1/x": true,
	} {
		if got := exposed(host); got != want {
			t.Errorf("exposed(%q) = %v", host, got)
		}
	}
}

func TestUnencryptedOllamaWarns(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, ""))
	for host, want := range map[string]bool{cfg.Ollama.Host: false, "http://192.0.2.1:11434": true, "https://192.0.2.1": false} {
		cfg.Ollama.Host = host
		got := strings.Contains(strings.Join(start(t, Options{Config: cfg, Workspace: ws}).Info().Warnings, "\n"), "isn't encrypted")
		if got != want {
			t.Errorf("%s: warned = %v, want %v", host, got, want)
		}
	}
}
