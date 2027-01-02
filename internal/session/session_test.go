package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/config"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/store"
)

// reply is a complete Ollama response holding text.
func reply(text string) string {
	b, _ := json.Marshal(map[string]any{"message": map[string]any{"role": "assistant", "content": text}, "done": true})
	return string(b) + "\n"
}

// fakeOllama answers every chat request with reply(text).
func fakeOllama(t *testing.T, text string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(reply(text)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// setup returns settings that use the server, a workspace, and keeps the user's own AGENTS.md out.
func setup(t *testing.T, srv *httptest.Server) (config.Config, string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Ollama.Host = srv.URL
	cfg.Bash.Enabled = false // the sandbox has its own tests
	return cfg, t.TempDir()
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func start(t *testing.T, opts Options) *Session {
	t.Helper()
	s, err := New(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSendRunsATurn(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, "Hello."))
	var text strings.Builder
	s := start(t, Options{Config: cfg, Workspace: ws, Events: func(e agent.Event) {
		if e.Kind == agent.EventText {
			text.WriteString(e.Text)
		}
	}})
	info := s.Info()
	real, _ := filepath.EvalSymlinks(ws)
	if info.Provider != "ollama" || info.Model != cfg.Ollama.Model || info.Workspace != real ||
		info.Saving || info.Approvals || info.Resumed != 0 || info.Bash.Enabled {
		t.Errorf("info = %+v", info)
	}
	if err := s.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if text.String() != "Hello." {
		t.Errorf("streamed text = %q", text.String())
	}
	if s.ID() != "" {
		t.Errorf("ID = %q without a store", s.ID())
	}
	if s.Usage().InputTokens < 0 || s.ContextUse().Tokens == 0 {
		t.Errorf("usage = %+v, context = %+v", s.Usage(), s.ContextUse())
	}
}

func TestSavesAndResumes(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, "Hello."))
	st := openStore(t)
	s := start(t, Options{Config: cfg, Workspace: ws, Store: st})
	if !s.Info().Saving {
		t.Error("not saving with a store")
	}
	if err := s.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	if id == "" {
		t.Fatal("no session ID after a saved turn")
	}

	for name, opts := range map[string]Options{
		"resume":   {Config: cfg, Workspace: ws, Store: st, Resume: id},
		"continue": {Config: cfg, Workspace: ws, Store: st, Continue: true},
	} {
		r := start(t, opts)
		if r.Info().Resumed != 2 || r.ID() != id {
			t.Errorf("%s: resumed %d messages of session %q, want 2 of %q", name, r.Info().Resumed, r.ID(), id)
		}
	}
}

func TestResumeIsChecked(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, "Hello."))
	st := openStore(t)
	s := start(t, Options{Config: cfg, Workspace: ws, Store: st})
	if err := s.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	cases := map[string]Options{
		"belongs to workspace":    {Config: cfg, Workspace: t.TempDir(), Store: st, Resume: s.ID()},
		"no saved sessions":       {Config: cfg, Workspace: t.TempDir(), Store: st, Continue: true},
		"needs the session store": {Config: cfg, Workspace: ws, Resume: s.ID()},
		"not found":               {Config: cfg, Workspace: ws, Store: st, Resume: "nope"},
	}
	for want, opts := range cases {
		if _, err := New(context.Background(), opts); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

func TestInvalidSettingsAreRefused(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, ""))
	cfg.Provider = "openai"
	if _, err := New(context.Background(), Options{Config: cfg, Workspace: ws}); err == nil {
		t.Error("New accepted an unknown provider")
	}
}

// A gateway may get a second message while a turn runs; it must be refused, not interleaved.
func TestOneTurnAtATime(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(arrived) })
		<-release
		w.Write([]byte(reply("done")))
	}))
	defer srv.Close()
	cfg, ws := setup(t, srv)
	s := start(t, Options{Config: cfg, Workspace: ws})

	first := make(chan error, 1)
	go func() { first <- s.Send(context.Background(), "one") }()
	<-arrived // the first turn is waiting for the model

	if err := s.Send(context.Background(), "two"); !errors.Is(err, ErrBusy) {
		t.Errorf("second Send: err = %v, want ErrBusy", err)
	}
	if err := s.Compact(context.Background(), ""); !errors.Is(err, ErrBusy) {
		t.Errorf("Compact: err = %v, want ErrBusy", err)
	}
	if _, _, err := s.Reset(); !errors.Is(err, ErrBusy) {
		t.Errorf("Reset: err = %v, want ErrBusy", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first Send: %v", err)
	}
	if err := s.Send(context.Background(), "three"); err != nil {
		t.Errorf("Send after the turn: %v", err)
	}
}

func TestResetReloadsInstructions(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, "ok"))
	agentsMD := filepath.Join(ws, "AGENTS.md")
	if err := os.WriteFile(agentsMD, []byte("FIRST RULE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := start(t, Options{Config: cfg, Workspace: ws, Store: openStore(t)})
	if got := s.Info().Instructions; got != "AGENTS.md (1 lines)" {
		t.Errorf("Info().Instructions = %q", got)
	}
	if !strings.HasPrefix(s.agent.System, DefaultSystemPrompt) || !strings.Contains(s.agent.System, "FIRST RULE") {
		t.Errorf("system prompt:\n%s", s.agent.System)
	}
	if err := s.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	id := s.ID()

	if err := os.WriteFile(agentsMD, []byte("SECOND RULE\nTHIRD RULE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	previous, reload, err := s.Reset()
	if err != nil {
		t.Fatal(err)
	}
	if previous != id || s.ID() != "" || len(s.agent.Messages) != 0 {
		t.Errorf("previous = %q (want %q), ID = %q, %d messages", previous, id, s.ID(), len(s.agent.Messages))
	}
	if reload.Instructions != "AGENTS.md (2 lines)" || len(reload.Warnings) != 0 {
		t.Errorf("reload = %+v", reload)
	}
	if strings.Contains(s.agent.System, "FIRST RULE") || !strings.Contains(s.agent.System, "SECOND RULE") {
		t.Errorf("system prompt not reloaded:\n%s", s.agent.System)
	}
}

func TestInstructionsCanBeTurnedOff(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, "ok"))
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("RULE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Instructions.AgentsMD = false
	s := start(t, Options{Config: cfg, Workspace: ws})
	if s.agent.System != DefaultSystemPrompt || s.Info().Instructions != "" {
		t.Errorf("instructions loaded although off: %q", s.Info().Instructions)
	}
}

func TestPrompterGetsTheWorkspace(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, "ok"))
	var got string
	s := start(t, Options{Config: cfg, Workspace: ws, Prompter: func(w permissions.Workspace) permissions.Prompter {
		got = w.Dir()
		return nil
	}})
	if got != s.Info().Workspace {
		t.Errorf("prompter got workspace %q, want %q", got, s.Info().Workspace)
	}
}

func TestOpenStore(t *testing.T) {
	cfg := config.Default()
	cfg.Sessions.DB = "off"
	if st, err := OpenStore(cfg); st != nil || err != nil {
		t.Errorf("off: store = %v, err = %v", st, err)
	}
	cfg.Sessions.DB = filepath.Join(t.TempDir(), "s.db")
	st, err := OpenStore(cfg)
	if err != nil || st == nil {
		t.Fatalf("store = %v, err = %v", st, err)
	}
	st.Close()
}

// The bash tool is offered only if the sandbox works here, and otherwise the reason is reported.
func TestBashState(t *testing.T) {
	cfg, ws := setup(t, fakeOllama(t, "ok"))
	cfg.Bash.Enabled, cfg.Bash.Network = true, false
	s := start(t, Options{Config: cfg, Workspace: ws})
	b := s.Info().Bash
	_, offered := s.agent.Tools.Get("bash")
	if offered != b.Enabled || b.Enabled == (b.Unavailable != "") || b.Network {
		t.Errorf("bash = %+v, offered = %v", b, offered)
	}
}

// A permission given for the session ends with it, on /new; the log says so, and also works with no log.
func TestResetEndsSessionGrants(t *testing.T) {
	for _, saving := range []bool{true, false} {
		_, srv := newScripted(t,
			calls("create_file", map[string]any{"path": "a", "contents": "x"}),
			calls("create_file", map[string]any{"path": "b", "contents": "x"}),
			done("ok"),
			calls("create_file", map[string]any{"path": "c", "contents": "x"}),
			done("ok"))
		cfg, ws := setup(t, srv)
		prompts := &promptRecorder{answer: permissions.Answer{Choice: permissions.AllowSession}}
		opts := Options{Config: cfg, Workspace: ws, Prompter: prompts.factory}
		if saving {
			opts.Store = openStore(t)
		}
		s := start(t, opts)
		if err := s.Send(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		if len(prompts.prompts) != 1 {
			t.Fatalf("%d prompts before /new, want 1", len(prompts.prompts))
		}
		id := s.ID()
		if _, _, err := s.Reset(); err != nil {
			t.Fatal(err)
		}
		if got := s.Grants(); len(got) != 0 {
			t.Errorf("grants after /new = %v", got)
		}
		if saving {
			log, err := opts.Store.Audit(context.Background(), s.Info().Workspace, 10)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(log, func(e store.AuditEntry) bool {
				return e.Event == store.AuditRevoke && e.Tool == "create_file" && e.SessionID == id
			}) {
				t.Errorf("the end of the grant isn't logged: %+v", log)
			}
		}
		if err := s.Send(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		if len(prompts.prompts) != 2 {
			t.Errorf("%d prompts after /new, want 2", len(prompts.prompts))
		}
	}
}
