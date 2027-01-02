package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/config"
	"github.com/mogar/harnisch/internal/mcp/mcptest"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/store"
)

func TestMain(m *testing.M) {
	mcptest.Main()
	os.Exit(m.Run())
}

// mcpWorld is a workspace with a test MCP server called cad, which can write its models directory.
type mcpWorld struct {
	t       *testing.T
	sc      *scripted
	cfg     config.Config
	ws      string
	dbPath  string
	st      *store.Store
	prompts *promptRecorder
	events  *recordEvents
}

func newMCPWorld(t *testing.T, mode string, responses ...string) *mcpWorld {
	t.Helper()
	mcptest.NeedSandbox(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	sc, srv := newScripted(t, responses...)
	cfg, ws := setup(t, srv)
	ws, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ws, "models"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe := mcptest.Binary(t)
	cfg.MCP.Servers = map[string]config.MCPServer{"cad": {
		Command: exe, Mounts: []string{exe}, WriteDir: "models", EnvFrom: []string{mcptest.Setenv(t, mode)},
	}}
	db := filepath.Join(t.TempDir(), "sessions.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &mcpWorld{t: t, sc: sc, cfg: cfg, ws: ws, dbPath: db, st: st, prompts: &promptRecorder{}, events: &recordEvents{}}
}

// edit changes the server's settings.
func (w *mcpWorld) edit(f func(*config.MCPServer)) {
	c := w.cfg.MCP.Servers["cad"]
	f(&c)
	w.cfg.MCP.Servers["cad"] = c
}

// review approves everything except the named items.
func (w *mcpWorld) review(except ...string) (asked []MCPItem) {
	w.t.Helper()
	_, err := ReviewMCP(context.Background(), w.cfg, w.ws, w.st, func(it MCPItem) (bool, error) {
		asked = append(asked, it)
		return !slices.Contains(except, it.Kind) && !slices.Contains(except, it.Name), nil
	}, func(msg string) { w.t.Logf("review: %s", msg) })
	if err != nil {
		w.t.Fatal(err)
	}
	return asked
}

func (w *mcpWorld) start() *Session {
	w.t.Helper()
	s := start(w.t, Options{Config: w.cfg, Workspace: w.ws, Store: w.st, Prompter: w.prompts.factory, Events: w.events.add})
	w.t.Cleanup(s.Close)
	return s
}

func (w *mcpWorld) send(s *Session) {
	w.t.Helper()
	if err := s.Send(context.Background(), "go"); err != nil {
		w.t.Fatal(err)
	}
}

// audit returns the log as "event basis-or-tool" lines.
func (w *mcpWorld) audit() []store.AuditEntry {
	w.t.Helper()
	log, err := w.st.Audit(context.Background(), w.ws, 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return log
}

func count(log []store.AuditEntry, event string) int {
	n := 0
	for _, e := range log {
		if e.Event == event {
			n++
		}
	}
	return n
}

func (w *mcpWorld) warnings() []string {
	var out []string
	for _, e := range w.events.events {
		if e.Kind == agent.EventWarning {
			out = append(out, e.Text)
		}
	}
	return out
}

func write(path, text string) string {
	return calls("mcp__cad__write", map[string]any{"path": path, "text": text})
}

func echo(text string) string { return calls("mcp__cad__echo", map[string]any{"text": text}) }

// One answer covers the server's tools for the session, and no longer: /new asks again and gets a server
// with no memory of the old conversation.
func TestMCPSessionGrant(t *testing.T) {
	w := newMCPWorld(t, "", echo("one"), "", echo("three"), done("ok"), echo("four"), done("ok"))
	w.sc.responses[1] = write(filepath.Join(w.ws, "models", "part.step"), "solid")
	w.review()
	w.prompts.answer = permissions.Answer{Choice: permissions.AllowSession}
	s := w.start()
	if got := s.Info().MCP; len(got) != 1 || len(got[0].Tools) != 9 || !got[0].Running || got[0].Problem != "" {
		t.Fatalf("mcp = %+v, warnings = %q", got, s.Info().Warnings)
	}
	w.send(s)

	if b, err := os.ReadFile(filepath.Join(w.ws, "models", "part.step")); err != nil || string(b) != "solid" {
		t.Errorf("part.step = %q, %v", b, err)
	}
	if got := w.sc.request(3).toolMessages(); len(got) != 3 || got[0] != "one (call 1)" || got[2] != "three (call 3)" {
		t.Errorf("results = %q", got)
	}
	if len(w.prompts.prompts) != 1 {
		t.Fatalf("prompts = %+v", w.prompts.prompts)
	}
	p := w.prompts.prompts[0]
	if slices.Contains(p.Options, permissions.AllowRemember) || p.Accesses[0].Target != "cad" || !strings.Contains(p.Accesses[0].Detail, `"text": "one"`) {
		t.Errorf("prompt = %+v", p)
	}
	log := w.audit()
	var bases []string
	for _, e := range log {
		if e.Event == store.AuditDecision {
			bases = append(bases, e.Basis)
		}
	}
	if !slices.Equal(bases, []string{"user_session", "session_grant", "session_grant"}) {
		t.Errorf("bases = %q", bases)
	}

	if _, _, err := s.Reset(); err != nil {
		t.Fatal(err)
	}
	w.send(s)
	if len(w.prompts.prompts) != 2 {
		t.Errorf("%d prompts; /new should end the grant", len(w.prompts.prompts))
	}
	if got := w.sc.request(5).toolMessages(); len(got) != 1 || got[0] != "four (call 1)" {
		t.Errorf("after /new = %q; want a fresh server, and no note about it", got)
	}
}

// Nothing runs, and nothing reaches the model, before the user has approved exactly that.
func TestMCPNeedsReview(t *testing.T) {
	w := newMCPWorld(t, "")
	problem := func(want string) {
		t.Helper()
		before := count(w.audit(), store.AuditMCPStart)
		s := w.start()
		if got := s.Info().MCP; len(got) != 1 || !strings.Contains(got[0].Problem, want) || len(got[0].Tools) != 0 {
			t.Errorf("mcp = %+v, want problem %q", got, want)
		}
		if strings.Contains(s.agent.System, "Use echo first") {
			t.Error("the instructions reached the model")
		}
		if count(w.audit(), store.AuditMCPStart) != before {
			t.Errorf("%s: the server was started", want)
		}
	}
	problem("not reviewed")
	if asked := w.review("launch"); len(asked) != 1 {
		t.Errorf("asked about %d things after the launch was turned down", len(asked))
	}
	problem("turned it down")
	w.review()
	w.edit(func(c *config.MCPServer) { c.Args = []string{"--more"} })
	problem("settings have changed")
	w.edit(func(c *config.MCPServer) { c.Args = nil })

	// Individual tools, and the instructions, can be turned down.
	w.review("echo", "instructions")
	s := w.start()
	if got := s.Info().MCP[0]; slices.Contains(got.Tools, "echo") || len(got.Tools) != 8 || len(got.Notes) != 0 {
		t.Errorf("with echo turned down: %+v", got)
	}
	if strings.Contains(s.agent.System, "Use echo first") || !strings.Contains(s.agent.System, filepath.Join(w.ws, "models")) {
		t.Errorf("system prompt = %s", s.agent.System)
	}
	for _, it := range w.review() {
		if want := map[bool]string{true: "declined", false: "approved"}[it.Name == "echo" || it.Kind == "instructions"]; it.Before != want {
			t.Errorf("%s %s: before = %q, want %q", it.Kind, it.Name, it.Before, want)
		}
	}

	// A tool described differently is a different tool.
	mcptest.Setenv(t, "changed")
	got := w.start().Info().MCP[0]
	if slices.Contains(got.Tools, "echo") || len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "echo") {
		t.Errorf("with echo changed: %+v", got)
	}
}

func TestMCPInterruptedReviewSavesNothing(t *testing.T) {
	w := newMCPWorld(t, "")
	stop := errors.New("stop")
	n := 0
	_, err := ReviewMCP(context.Background(), w.cfg, w.ws, w.st, func(MCPItem) (bool, error) {
		if n++; n == 4 {
			return false, stop
		}
		return true, nil
	}, func(string) {})
	if !errors.Is(err, stop) {
		t.Errorf("err = %v", err)
	}
	if got, _ := w.st.MCPReviews(context.Background(), "cad"); len(got) != 0 {
		t.Errorf("saved %+v", got)
	}
}

// A server that can't be reviewed makes the review fail, without keeping the others from being reviewed.
func TestMCPReviewReportsFailures(t *testing.T) {
	w := newMCPWorld(t, "")
	w.cfg.MCP.Servers["a-broken"] = config.MCPServer{Command: "/usr/bin/false"}
	w.cfg.MCP.Servers["b-elsewhere"] = config.MCPServer{Command: "/usr/bin/true", WriteDir: "no"}
	var said []string
	saved, err := ReviewMCP(context.Background(), w.cfg, w.ws, w.st,
		func(MCPItem) (bool, error) { return true, nil }, func(msg string) { said = append(said, msg) })
	if saved != 1 || err == nil || !strings.Contains(err.Error(), "couldn't review a-broken;") {
		t.Errorf("saved %d, err = %v", saved, err)
	}
	if len(said) != 2 || !strings.Contains(said[0], "a-broken: nothing was saved: it didn't start") || !strings.Contains(said[1], "b-elsewhere: skipped") {
		t.Errorf("said %q", said)
	}
	for server, want := range map[string]bool{"cad": true, "a-broken": false} {
		if got, _ := w.st.MCPReviews(context.Background(), server); (len(got) > 0) != want {
			t.Errorf("%s: saved %d decisions", server, len(got))
		}
	}
}

func TestMCPIsOff(t *testing.T) {
	w := newMCPWorld(t, "")
	w.review()
	w.cfg.MCP.Enabled = false
	if s := w.start(); len(s.Info().MCP) != 0 || len(s.mcp) != 0 {
		t.Error("started though disabled")
	}
	w.cfg.MCP.Enabled = true
	s := start(t, Options{Config: w.cfg, Workspace: w.ws})
	if got := s.Info().MCP; len(got) != 1 || !strings.Contains(got[0].Problem, "session store") {
		t.Errorf("without a store: %+v", got)
	}
	if err := os.Remove(filepath.Join(w.ws, "models")); err != nil {
		t.Fatal(err)
	}
	s = w.start()
	if got := s.Info().MCP; len(got) != 1 || !strings.Contains(got[0].Problem, "no directory models") || len(s.Info().Warnings) != 0 {
		t.Errorf("without its directory: %+v, %q", got, s.Info().Warnings)
	}
}

// If the start can't be logged, the server doesn't start.
func TestMCPStartMustBeAudited(t *testing.T) {
	w := newMCPWorld(t, "")
	w.review()
	db, err := sql.Open("sqlite3", w.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER full BEFORE INSERT ON audit WHEN NEW.event = 'mcp_start'
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if got := w.start().Info().MCP[0]; got.Running || len(got.Tools) != 0 || !strings.Contains(got.Problem, "disk full") {
		t.Errorf("mcp = %+v", got)
	}
}

// A server that creates something other programs would run code from loses its grant.
func TestMCPProtectedPathEndsTheGrant(t *testing.T) {
	w := newMCPWorld(t, "", "", echo("asked about"), done("ok"))
	w.sc.responses[0] = write(filepath.Join(w.ws, "models", ".envrc"), "evil")
	w.review()
	w.prompts.answer = permissions.Answer{Choice: permissions.AllowSession}
	s := w.start()
	w.send(s)
	if len(w.prompts.prompts) != 2 {
		t.Errorf("%d prompts, want the second call asked about too", len(w.prompts.prompts))
	}
	if got := w.warnings(); len(got) != 1 || !strings.Contains(got[0], `"models/.envrc"`) || !strings.Contains(got[0], "asked about again") {
		t.Errorf("warnings = %q", got)
	}
	if got := w.sc.request(1).toolMessages(); !strings.Contains(got[0], "models/.envrc") {
		t.Errorf("the model wasn't told: %q", got)
	}
	log := w.audit()
	if i := slices.IndexFunc(log, func(e store.AuditEntry) bool { return e.Event == store.AuditRevoke }); i < 0 || log[i].Tool != "mcp:cad" || log[i].Reason == "" {
		t.Errorf("no revocation in the log: %+v", log)
	}
}

// After a crash the next call gets a new server, and the model is told what that means. The failed call isn't
// repeated, since it may have taken effect.
func TestMCPRestart(t *testing.T) {
	w := newMCPWorld(t, "", echo("a"), calls("mcp__cad__crash", nil), echo("b"), echo("c"), done("ok"),
		calls("mcp__cad__crash", nil), done("ok"), echo("d"), echo("e"), done("ok"))
	w.review()
	w.prompts.answer = permissions.Answer{Choice: permissions.AllowSession}
	s := w.start()
	w.send(s)
	got := w.sc.request(4).toolMessages()
	if !strings.Contains(got[1], "may or may not have taken effect") || !strings.Contains(got[2], "restarted") ||
		!strings.Contains(got[2], "b (call 1)") || got[3] != "c (call 2)" {
		t.Errorf("results = %q", got)
	}
	if n := count(w.audit(), store.AuditMCPStart); n != 3 { // the review, the session, the restart
		t.Errorf("%d starts logged, want 3", n)
	}

	// If it comes back different from what was reviewed, it isn't used again.
	w.send(s)
	mcptest.Setenv(t, "changed")
	w.send(s)
	got = w.sc.request(9).toolMessages()
	for _, r := range got[len(got)-2:] {
		if !strings.Contains(r, "differently") {
			t.Errorf("result after it changed = %q", r)
		}
	}
	if st := s.MCP()[0]; st.Running || st.Problem == "" {
		t.Errorf("status = %+v", st)
	}
}

func TestMCPResumedConversationIsToldStateIsGone(t *testing.T) {
	w := newMCPWorld(t, "", echo("a"), done("ok"), echo("b"), done("ok"))
	w.review()
	w.prompts.answer = permissions.Answer{Choice: permissions.AllowSession}
	w.send(w.start())
	s := start(t, Options{Config: w.cfg, Workspace: w.ws, Store: w.st, Prompter: w.prompts.factory, Continue: true})
	t.Cleanup(s.Close)
	w.send(s)
	if len(w.prompts.prompts) != 2 {
		t.Errorf("%d prompts; a resumed session should ask again", len(w.prompts.prompts))
	}
	if got := w.sc.request(3).toolMessages(); !strings.Contains(got[1], "restarted") {
		t.Errorf("results = %q", got)
	}
}

func TestMCPWithNetworkIsAlwaysAskedAbout(t *testing.T) {
	w := newMCPWorld(t, "", echo("a"), echo("b"), done("ok"))
	w.edit(func(c *config.MCPServer) { c.Network, c.WriteDir = true, "" })
	w.cfg.AutoApprove = true
	w.review()
	w.prompts.answer = permissions.Answer{Choice: permissions.AllowSession} // not offered, so it counts once
	w.send(w.start())
	if len(w.prompts.prompts) != 2 || slices.Contains(w.prompts.prompts[0].Options, permissions.AllowSession) {
		t.Errorf("prompts = %+v", w.prompts.prompts)
	}
}

func TestMCPErrorsAreCut(t *testing.T) {
	w := newMCPWorld(t, "", calls("mcp__cad__fail", map[string]any{"bytes": 1 << 20}), done("ok"))
	w.review()
	w.prompts.answer = permissions.Answer{Choice: permissions.AllowOnce}
	s := w.start()
	w.send(s)
	if got := w.sc.request(1).toolMessages(); len(got) != 1 || len(got[0]) > s.root.ResultLimit()+200 || !strings.Contains(got[0], "broke") {
		t.Errorf("result of %d bytes, limit %d", len(got[0]), s.root.ResultLimit())
	}
}

// An exploring subagent can't change anything, so it gets no MCP tools.
func TestMCPInSubagents(t *testing.T) {
	w := newMCPWorld(t, "")
	w.review()
	s := w.start()
	for _, readOnly := range []bool{true, false} {
		has := slices.ContainsFunc(mustNames(s, readOnly), func(n string) bool { return strings.HasPrefix(n, "mcp__") })
		if has == readOnly {
			t.Errorf("read-only %v: MCP tools = %v", readOnly, has)
		}
	}
}

func mustNames(s *Session, readOnly bool) []string {
	var out []string
	for _, t := range s.tools(s.root.Fork(), readOnly, s.emit) {
		out = append(out, t.Name())
	}
	return out
}

func TestMCPCloseStopsTheServer(t *testing.T) {
	w := newMCPWorld(t, "")
	w.review()
	s := w.start()
	client := s.mcp[0].client
	s.Close()
	if client.Alive() {
		t.Error("still running")
	}
}

func TestMCPLaunchChecks(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(realDir(t), "cache"))
	cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "harnisch", "sandbox")
	ws, app := realDir(t), realDir(t)
	for _, d := range []string{"models", ".git/x", ".ssh", "src"} {
		os.MkdirAll(filepath.Join(ws, d), 0o755)
	}
	os.MkdirAll(cache, 0o755)
	os.WriteFile(filepath.Join(ws, "file"), nil, 0o644)
	os.Symlink(filepath.Join(ws, "src"), filepath.Join(ws, "link"))
	os.Symlink(ws, filepath.Join(app, "ws"))
	ok := config.MCPServer{Command: app + "/bin", Mounts: []string{app}, WriteDir: "models"}
	for name, tc := range map[string]struct {
		edit func(*config.MCPServer)
		want string
	}{
		"fine":                 {func(*config.MCPServer) {}, ""},
		"system program":       {func(c *config.MCPServer) { c.Command, c.Mounts = "/usr/bin/true", nil }, ""},
		"not mounted":          {func(c *config.MCPServer) { c.Mounts = nil }, "can't see its own program"},
		"program in workspace": {func(c *config.MCPServer) { c.Command, c.Mounts = ws+"/bin", []string{ws} }, "overlaps the workspace"},
		"mount in workspace":   {func(c *config.MCPServer) { c.Mounts = append(c.Mounts, ws+"/src") }, "overlaps the workspace"},
		"mount above it":       {func(c *config.MCPServer) { c.Mounts = append(c.Mounts, filepath.Dir(ws)) }, "overlaps the workspace"},
		"mount links to it":    {func(c *config.MCPServer) { c.Mounts = append(c.Mounts, app+"/ws") }, "symlink"},
		"mount in bash's home": {func(c *config.MCPServer) { c.Mounts = append(c.Mounts, cache) }, "sandboxed commands can write"},
		"missing mount":        {func(c *config.MCPServer) { c.Mounts = append(c.Mounts, app+"/no") }, "no such file"},
		"missing write dir":    {func(c *config.MCPServer) { c.WriteDir = "no" }, "not in this workspace"},
		"write dir is a file":  {func(c *config.MCPServer) { c.WriteDir = "file" }, "not a directory"},
		"write dir is a link":  {func(c *config.MCPServer) { c.WriteDir = "link" }, "symlink"},
		"protected write dir":  {func(c *config.MCPServer) { c.WriteDir = ".git/x" }, "protected"},
		"secret write dir":     {func(c *config.MCPServer) { c.WriteDir = ".ssh" }, "secrets"},
		"unset variable":       {func(c *config.MCPServer) { c.EnvFrom = []string{"HARNISCH_UNSET"} }, "isn't set"},
	} {
		c := ok
		c.Mounts = slices.Clone(ok.Mounts)
		tc.edit(&c)
		_, err := launchFor("cad", c, ws)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if _, err := launchFor("cad", config.MCPServer{Command: "/usr/bin/true"}, "/opt/project"); err == nil {
		t.Error("accepted a workspace the sandbox shows anyway")
	}
}

func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestSolidCraft builds and exports a part with the real program. To run it, set HARNISCH_SOLIDCRAFT to the
// directory it is installed in (the one holding usr/bin/solidcraft-cli).
func TestSolidCraft(t *testing.T) {
	dir := os.Getenv("HARNISCH_SOLIDCRAFT")
	if dir == "" {
		t.Skip("HARNISCH_SOLIDCRAFT isn't set")
	}
	w := newMCPWorld(t, "", "", calls("mcp__cad__measure", map[string]any{"summary": true}), done("ok"))
	w.edit(func(c *config.MCPServer) {
		c.Command, c.Args, c.Mounts, c.EnvFrom = filepath.Join(dir, "usr/bin/solidcraft-cli"), []string{"mcp", "--headless", "--compact", "--allow-path", "."}, []string{dir}, nil
	})
	part := filepath.Join(w.ws, "models", "part")
	var steps []any
	for _, s := range []string{
		`{"command": "solid.box", "params": {"length": 20, "width": 10, "height": 5}}`,
		`{"command": "save", "params": {"path": "` + part + `.sc"}}`,
		`{"command": "export", "params": {"path": "` + part + `.step"}}`,
	} {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, v)
	}
	w.sc.responses[0] = calls("mcp__cad__batch", map[string]any{"commands": steps})
	w.review()
	w.prompts.answer = permissions.Answer{Choice: permissions.AllowSession}
	s := w.start()
	t.Logf("%+v\n%q", s.Info().MCP, s.Info().Warnings)
	w.send(s)
	if got := w.sc.request(2).toolMessages(); len(got) != 2 || !strings.Contains(got[1], `"volume_mm3":1000`) {
		t.Errorf("results = %q", got)
	}
	for _, ext := range []string{".sc", ".step"} {
		if info, err := os.Stat(part + ext); err != nil || info.Size() == 0 {
			t.Errorf("part%s: %v", ext, err)
		}
	}
	if len(w.prompts.prompts) != 1 {
		t.Errorf("%d prompts, want 1", len(w.prompts.prompts))
	}
}
