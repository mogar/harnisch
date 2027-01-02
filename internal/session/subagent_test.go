package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/store"
)

// wireRequest is the part of an Ollama chat request the tests look at.
type wireRequest struct {
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"function"`
	} `json:"tools"`
}

func (r wireRequest) system() string {
	if len(r.Messages) > 0 && r.Messages[0].Role == "system" {
		return r.Messages[0].Content
	}
	return ""
}

func (r wireRequest) toolNames() []string {
	var names []string
	for _, t := range r.Tools {
		names = append(names, t.Function.Name)
	}
	slices.Sort(names)
	return names
}

// toolMessages returns the contents of the request's tool results.
func (r wireRequest) toolMessages() []string {
	var out []string
	for _, m := range r.Messages {
		if m.Role == "tool" {
			out = append(out, m.Content)
		}
	}
	return out
}

// scripted is a fake Ollama server that answers requests with the given responses in order, and keeps
// the requests.
type scripted struct {
	t         *testing.T
	responses []string
	mu        sync.Mutex
	requests  []wireRequest
}

func newScripted(t *testing.T, responses ...string) (*scripted, *httptest.Server) {
	t.Helper()
	sc := &scripted{t: t, responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req wireRequest
		json.Unmarshal(body, &req)
		sc.mu.Lock()
		defer sc.mu.Unlock()
		n := len(sc.requests)
		sc.requests = append(sc.requests, req)
		if n >= len(sc.responses) {
			t.Errorf("unexpected request %d", n+1)
			http.Error(w, "no more responses", http.StatusInternalServerError)
			return
		}
		w.Write([]byte(sc.responses[n]))
	}))
	t.Cleanup(srv.Close)
	return sc, srv
}

func (sc *scripted) request(i int) wireRequest {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if i >= len(sc.requests) {
		sc.t.Fatalf("no request %d (have %d)", i+1, len(sc.requests))
	}
	return sc.requests[i]
}

// done is a complete text response that used 10 input and 2 output tokens.
func done(text string) string {
	b, _ := json.Marshal(map[string]any{
		"message": map[string]any{"role": "assistant", "content": text},
		"done":    true, "prompt_eval_count": 10, "eval_count": 2,
	})
	return string(b) + "\n"
}

// calls is a complete response holding one tool call.
func calls(name string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{
		"message": map[string]any{"role": "assistant", "tool_calls": []map[string]any{
			{"function": map[string]any{"name": name, "arguments": args}},
		}},
		"done": false,
	})
	return string(b) + "\n" + done("")
}

func delegate(description, mode, prompt string) string {
	args := map[string]any{"description": description, "prompt": prompt}
	if mode != "" {
		args["mode"] = mode
	}
	return calls(SubagentTool, args)
}

// recordEvents collects a session's events.
type recordEvents struct {
	mu     sync.Mutex
	events []agent.Event
}

func (r *recordEvents) add(e agent.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recordEvents) toolCalls() []agent.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []agent.Event
	for _, e := range r.events {
		if e.Kind == agent.EventToolCall {
			out = append(out, e)
		}
	}
	return out
}

// promptRecorder answers every permission prompt with answer, or fails it with err.
type promptRecorder struct {
	answer  permissions.Answer
	err     error
	prompts []permissions.Prompt
}

func (p *promptRecorder) Ask(ctx context.Context, pr permissions.Prompt) (permissions.Answer, error) {
	p.prompts = append(p.prompts, pr)
	return p.answer, p.err
}

func (p *promptRecorder) factory(permissions.Workspace) permissions.Prompter { return p }

func TestSubagentExplores(t *testing.T) {
	sc, srv := newScripted(t,
		delegate("find the answer", "", "Read notes.txt and report the answer."),
		calls("read_file", map[string]any{"path": "notes.txt"}),
		done("The answer is 42 (notes.txt:1)."),
		done("It's 42."),
	)
	cfg, ws := setup(t, srv)
	if err := os.WriteFile(filepath.Join(ws, "notes.txt"), []byte("the answer is 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("PROJECT RULE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var events recordEvents
	s := start(t, Options{Config: cfg, Workspace: ws, Store: st, Events: events.add})
	if err := s.Send(context.Background(), "What's the answer?"); err != nil {
		t.Fatal(err)
	}

	// The main agent is offered the subagent tool.
	main := sc.request(0)
	if !slices.Contains(main.toolNames(), SubagentTool) {
		t.Errorf("main agent's tools = %v", main.toolNames())
	}
	// The subagent starts fresh, with the task alone, read-only tools and the project's instructions.
	sub := sc.request(1)
	if got := sub.toolNames(); !slices.Equal(got, []string{"grep", "list_dir", "read_file"}) {
		t.Errorf("explore subagent's tools = %v", got)
	}
	if sys := sub.system(); !strings.HasPrefix(sys, subagentPrompt) || !strings.Contains(sys, modeLine[ModeExplore]) ||
		!strings.Contains(sys, "PROJECT RULE") {
		t.Errorf("subagent's system prompt:\n%s", sys)
	}
	if len(sub.Messages) != 2 || sub.Messages[1].Content != "Read notes.txt and report the answer." {
		t.Errorf("subagent's messages = %+v", sub.Messages)
	}
	// Its reply, and nothing else it saw, comes back to the main agent.
	if got := sc.request(3).toolMessages(); len(got) != 1 || got[0] != "The answer is 42 (notes.txt:1)." {
		t.Errorf("main agent got tool results %q", got)
	}

	// The subagent's events are labeled with its description.
	tc := events.toolCalls()
	if len(tc) != 2 || tc[0].Call.Name != SubagentTool || tc[0].Agent != "" ||
		tc[1].Call.Name != "read_file" || tc[1].Agent != "find the answer" {
		t.Errorf("tool call events = %+v", tc)
	}
	if u := s.Usage(); u.InputTokens != 40 || u.OutputTokens != 8 {
		t.Errorf("usage = %+v, want both agents' 40 in and 8 out", u)
	}

	// Its conversation is saved as a session of its own, linked to the call that started it; its tool
	// calls are audited in it.
	ctx := context.Background()
	db, err := sql.Open("sqlite3", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var children, input int
	var childID string
	if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(id), '') FROM sessions WHERE parent_id = ?`, s.ID()).Scan(&children, &childID); err != nil || children != 1 {
		t.Fatalf("%d child sessions, %v; want 1", children, err)
	}
	child, err := st.Get(ctx, childID)
	if err != nil {
		t.Fatal(err)
	}
	if child.ParentToolUseID != tc[0].Call.ID || child.Messages != 4 {
		t.Errorf("child session = %+v, want 4 messages from call %s", child, tc[0].Call.ID)
	}
	audit, err := st.Audit(ctx, s.Info().Workspace, 10)
	if err != nil {
		t.Fatal(err)
	}
	bySession := map[string]string{}
	for _, e := range audit {
		bySession[e.Tool] = e.SessionID
		if !e.Allowed || e.Basis != string(permissions.BasisPolicy) {
			t.Errorf("audit entry %+v", e)
		}
	}
	if len(audit) != 2 || bySession[SubagentTool] != s.ID() || bySession["read_file"] != child.ID {
		t.Errorf("audit = %+v", audit)
	}
	if err := db.QueryRow(`SELECT SUM(input_tokens) FROM usage WHERE session_id = ?`, child.ID).Scan(&input); err != nil || input != 20 {
		t.Errorf("child's saved usage = %d input tokens, %v; want 20", input, err)
	}

	// -continue picks up the main conversation, and the subagent's can't be resumed on its own.
	r := start(t, Options{Config: cfg, Workspace: ws, Store: st, Continue: true})
	if r.ID() != s.ID() {
		t.Errorf("continued %q, want %q", r.ID(), s.ID())
	}
	if _, err := New(ctx, Options{Config: cfg, Workspace: ws, Store: st, Resume: child.ID}); err == nil ||
		!strings.Contains(err.Error(), "subagent") || !strings.Contains(err.Error(), s.ID()) {
		t.Errorf("resuming the subagent's session: %v", err)
	}
}

// A general subagent has the main agent's tools but not its own, and its calls need the same approval,
// with the prompt naming it.
func TestGeneralSubagentAsks(t *testing.T) {
	sc, srv := newScripted(t,
		delegate("write the file", ModeGeneral, "Create out.txt holding hi."),
		calls("create_file", map[string]any{"path": "out.txt", "contents": "hi\n"}),
		done("I wasn't allowed to create out.txt."),
		done("The user declined."),
	)
	cfg, ws := setup(t, srv)
	p := &promptRecorder{answer: permissions.Answer{Choice: permissions.Deny, Reason: "not now"}}
	s := start(t, Options{Config: cfg, Workspace: ws, Prompter: p.factory})
	if err := s.Send(context.Background(), "make out.txt"); err != nil {
		t.Fatal(err)
	}
	if got := sc.request(1).toolNames(); !slices.Equal(got, []string{"create_file", "find_replace_in_file", "grep", "list_dir", "read_file"}) {
		t.Errorf("general subagent's tools = %v", got)
	}
	if len(p.prompts) != 1 || p.prompts[0].Tool != "create_file" || p.prompts[0].Agent != "write the file" {
		t.Errorf("prompts = %+v", p.prompts)
	}
	if _, err := os.Stat(filepath.Join(ws, "out.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("out.txt exists after the denial: %v", err)
	}
	if got := sc.request(2).toolMessages(); len(got) != 1 || !strings.Contains(got[0], "not now") {
		t.Errorf("subagent got %q, want the user's reason", got)
	}
}

// Ctrl-C at a subagent's prompt stops the whole turn, as it would at the main agent's.
func TestInterruptedSubagentStopsTheTurn(t *testing.T) {
	_, srv := newScripted(t,
		delegate("write the file", ModeGeneral, "Create out.txt."),
		calls("create_file", map[string]any{"path": "out.txt", "contents": "hi\n"}),
		// No more: neither agent may ask the model anything after the interruption.
	)
	cfg, ws := setup(t, srv)
	p := &promptRecorder{err: permissions.ErrInterrupted}
	s := start(t, Options{Config: cfg, Workspace: ws, Prompter: p.factory, Store: openStore(t)})
	err := s.Send(context.Background(), "make out.txt")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Send = %v, want the interruption", err)
	}
	// The main agent's call still has a result, so the history stays valid.
	msgs := s.agent.Messages
	if len(msgs) != 3 || len(msgs[2].Blocks) != 1 {
		t.Fatalf("main agent's messages = %+v", msgs)
	}
	if r, ok := msgs[2].Blocks[0].(chat.ToolResult); !ok || !r.IsError {
		t.Errorf("result of the subagent call = %+v", msgs[2].Blocks[0])
	}
}

func TestSubagentStoppedEarly(t *testing.T) {
	sc, srv := newScripted(t,
		delegate("look around", "", "List the files."),
		calls("list_dir", map[string]any{"path": "."}),
		done("The subagent ran out of turns."),
	)
	cfg, ws := setup(t, srv)
	cfg.Subagents.MaxTurns = 1
	s := start(t, Options{Config: cfg, Workspace: ws})
	if err := s.Send(context.Background(), "what's here?"); err != nil {
		t.Fatal(err)
	}
	got := sc.request(2).toolMessages()
	if len(got) != 1 || !strings.Contains(got[0], "max turns exceeded") {
		t.Errorf("main agent got %q, want the reason the subagent stopped", got)
	}
}

func TestSubagentsCanBeTurnedOff(t *testing.T) {
	sc, srv := newScripted(t, done("ok"))
	cfg, ws := setup(t, srv)
	cfg.Subagents.Enabled = false
	s := start(t, Options{Config: cfg, Workspace: ws})
	if err := s.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(sc.request(0).toolNames(), SubagentTool) {
		t.Errorf("subagent tool offered although off: %v", sc.request(0).toolNames())
	}
}

func TestSubagentInputIsChecked(t *testing.T) {
	cases := map[string]string{
		`{"prompt": "do it"}`:                                               "description is required",
		`{"description": "a\nb", "prompt": "do it"}`:                        "one line",
		`{"description": "` + strings.Repeat("x", 81) + `", "prompt": "p"}`: "longer than 80",
		`{"description": "d", "prompt": "  "}`:                              "prompt is required",
		`{"description": "d", "prompt": "p", "mode": "admin"}`:              "not \"explore\" or \"general\"",
		`[]`: "invalid input",
	}
	for input, want := range cases {
		if _, err := (subagentTool{}).Prepare(json.RawMessage(input)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", input, err, want)
		}
	}
	call, err := (subagentTool{}).Prepare(json.RawMessage(`{"description": " find it ", "prompt": "p"}`))
	if err != nil {
		t.Fatal(err)
	}
	acc := call.Accesses()
	if len(acc) != 1 || acc[0].Op != permissions.OpDelegate || acc[0].Path != "" || acc[0].Detail != "explore: find it" {
		t.Errorf("accesses = %+v", acc)
	}
}
