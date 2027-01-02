package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/config"
	"github.com/mogar/harnisch/internal/mcp"
	"github.com/mogar/harnisch/internal/paths"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/sandbox"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/tool"
	"github.com/mogar/harnisch/internal/tuning"
)

// MCPStatus describes an MCP server, for a frontend to show. Problem, Notes and Stderr can hold the
// server's own text: escape them.
type MCPStatus struct {
	Name     string
	Tools    []string // offered to the model, by the server's names for them; none if the server is off
	Network  bool
	WriteDir string   // the directory it can write, relative to the workspace; "" for none
	Running  bool     // false if it stopped; the next call starts it again
	Problem  string   // why it is off, or can't be used any more; "" if it is fine
	Notes    []string // things left out, and why
	Stderr   string   // the end of what it wrote to stderr
}

// The parts of a server that are reviewed (store.MCPReview.Item), beside its tools.
const (
	itemLaunch       = "launch"
	itemInstructions = "instructions"
)

func itemTool(name string) string { return "tool:" + name }

// hashOf identifies exactly what the user reviewed.
func hashOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain structs and strings get here
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// launchHash covers every setting that decides what runs and what it can reach.
func launchHash(c config.MCPServer) string {
	return hashOf(struct {
		Command               string
		Args, Mounts, EnvFrom []string
		WriteDir              string
		Network               bool
	}{c.Command, slices.Concat(c.Args), slices.Concat(c.Mounts), slices.Concat(c.EnvFrom), c.WriteDir, c.Network})
}

// mcpServer is an MCP server whose tools the model is offered. The offer is fixed when the session starts:
// if the server later describes itself differently, it isn't used any more.
type mcpServer struct {
	s            *Session
	name         string
	cfg          config.MCPServer
	tools        []mcp.Tool
	instructions string
	notes        []string

	client  *mcp.Server // nil while it isn't running
	scan    sandbox.Protected
	writes  string // the resolved write directory, or ""
	problem string // why it can't be used any more
	// lost means the conversation may count on something the server held in memory and no longer has; the
	// next result says so.
	lost bool
}

// errNoWriteDir means the workspace doesn't have a server's write directory, so the server isn't meant to run
// here.
var errNoWriteDir = errors.New("not in this workspace")

// launchFor works out a server's sandbox, checking everything that depends on the workspace. It is called at
// every start, since a command may have changed the workspace in the meantime.
func launchFor(name string, c config.MCPServer, workspace string) (sandbox.Server, error) {
	fail := func(format string, args ...any) (sandbox.Server, error) {
		return sandbox.Server{}, fmt.Errorf(format, args...)
	}
	overlaps := func(a, b string) bool { return paths.Within(a, b) || paths.Within(b, a) }

	home, err := sandbox.ServerHomeFor(workspace, name)
	if err != nil {
		return sandbox.Server{}, err
	}
	// Commands can write to their home in the cache, so nothing a server runs may come from there.
	cache := filepath.Dir(filepath.Dir(filepath.Dir(home)))
	launch := sandbox.Server{Command: filepath.Clean(c.Command), Args: c.Args, HomeDir: home, Network: c.Network}

	// The sandbox shows all of these, so a workspace in one would be shown too.
	visible := []string{"/usr", "/opt"}
	for _, dir := range visible {
		if paths.Within(dir, workspace) {
			return fail("the workspace is in %s, which the server would see all of", dir)
		}
	}
	for _, m := range c.Mounts {
		real, err := filepath.EvalSymlinks(m)
		if err != nil {
			return fail("mount: %w", err)
		}
		switch {
		case real != filepath.Clean(m):
			return fail("mount %s is or goes through a symlink; give the real path, %s", m, real)
		case overlaps(real, workspace):
			return fail("mount %s overlaps the workspace, where the model could change what the server runs; use write_dir to share files", m)
		case overlaps(real, cache):
			return fail("mount %s overlaps %s, where sandboxed commands can write", m, cache)
		}
		launch.Mounts = append(launch.Mounts, real)
		visible = append(visible, real)
	}
	if !slices.ContainsFunc(visible, func(dir string) bool { return paths.Within(dir, launch.Command) }) {
		return fail("the server can't see its own program, %s; add the directory it is installed in to mounts", launch.Command)
	}

	if c.WriteDir != "" {
		dir := filepath.Join(workspace, c.WriteDir)
		real, err := filepath.EvalSymlinks(dir)
		if errors.Is(err, os.ErrNotExist) {
			return fail("%w: it has no directory %s", errNoWriteDir, c.WriteDir)
		}
		if err != nil {
			return fail("write_dir: %w", err)
		}
		// A repository could point it at something the user didn't mean.
		if real != dir {
			return fail("write_dir %s is or goes through a symlink, to %s", c.WriteDir, real)
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return fail("write_dir %s is not a directory", c.WriteDir)
		}
		if why := permissions.ProtectedReason(c.WriteDir); why != "" {
			return fail("write_dir %s is protected: %s", c.WriteDir, why)
		}
		// Protected paths are found by their names below write_dir, where this one would be just "workflows".
		if why := permissions.ProtectedReason(filepath.Join(c.WriteDir, "workflows")); why != "" {
			return fail("write_dir %s holds a protected directory, workflows: %s", c.WriteDir, why)
		}
		if permissions.IsSecret(c.WriteDir) || permissions.IsSecret(filepath.Join(c.WriteDir, "x")) {
			return fail("write_dir %s may hold secrets", c.WriteDir)
		}
		launch.WriteDir = dir
	}

	for _, v := range c.EnvFrom {
		val, ok := os.LookupEnv(v)
		if !ok {
			return fail("env_from names %s, which isn't set", v)
		}
		if launch.Env == nil {
			launch.Env = make(map[string]string)
		}
		launch.Env[v] = val
	}
	return launch, nil
}

// commandLine shows how a server is run.
func commandLine(c config.MCPServer) string {
	parts := []string{c.Command}
	for _, a := range c.Args {
		if a == "" || strings.ContainsAny(a, " \t\n\"'\\") {
			a = strconv.Quote(a)
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}

// launchServer logs that a server is about to start, and starts it. If that can't be logged it doesn't start.
func launchServer(ctx context.Context, rec *recorder, name string, c config.MCPServer, launch sandbox.Server) (*mcp.Server, error) {
	accesses, err := json.Marshal([]AuditAccess{{Op: permissions.OpExec.String(), Target: name, Detail: commandLine(c)}})
	if err != nil {
		return nil, err
	}
	if err := rec.store.AddAudit(context.WithoutCancel(ctx), store.AuditEntry{
		SessionID: rec.id, ProjectRoot: rec.root, Event: store.AuditMCPStart, Tool: name, Accesses: accesses,
		Allowed: true, Basis: "settings",
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrNotAudited, err)
	}
	return mcp.Start(ctx, name, launch)
}

// startMCP starts the servers in the settings that the user has reviewed and that are meant for this
// workspace. One that can't be used is a warning, not an error. maxInput is the model's input limit, or 0;
// resumed means the conversation is an older one.
func (s *Session) startMCP(ctx context.Context, maxInput int, resumed bool) {
	if !s.cfg.MCP.Enabled || len(s.cfg.MCP.Servers) == 0 {
		return
	}
	names := slices.Sorted(maps.Keys(s.cfg.MCP.Servers))
	servers := make([]*mcpServer, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		m := &mcpServer{s: s, name: name, cfg: s.cfg.MCP.Servers[name], lost: resumed}
		servers[i] = m
		wg.Go(func() { m.first(ctx) })
	}
	wg.Wait()

	size := 0
	for _, m := range servers {
		if m.problem != "" {
			s.mcpOff = append(s.mcpOff, m.status())
		} else {
			s.mcp = append(s.mcp, m)
		}
		for _, n := range m.notes {
			s.warn("MCP server " + m.name + ": " + n)
		}
		for _, t := range m.tools {
			size += len(t.Name) + len(t.Description) + len(t.Schema)
		}
		size += len(m.instructions)
	}
	if tokens := int(float64(size) / tuning.DefaultBytesPerToken); maxInput > 0 && tokens*100 > maxInput*tuning.MCPWarnPct {
		s.warn(fmt.Sprintf("the MCP servers' tools take about %d%% of the context window in every request; a larger window helps, or approving fewer tools in -mcp-review",
			tokens*100/maxInput))
	}
	s.info.MCP = s.mcpStatus()
}

// first starts the server for the first time and settles which of its tools the model gets. If it can't be
// used, problem says why.
func (m *mcpServer) first(ctx context.Context) {
	rec := m.s.recorder
	if rec.store == nil {
		m.problem = "it needs the session store, which keeps your review of it, and that is off"
		return
	}
	launch, err := launchFor(m.name, m.cfg, m.s.root.Dir())
	if err != nil {
		m.problem = err.Error()
		return
	}
	reviews, err := rec.store.MCPReviews(ctx, m.name)
	if err != nil {
		m.problem = err.Error()
		return
	}
	switch r, ok := reviews[itemLaunch]; {
	case !ok:
		m.problem = "not reviewed yet; run with -mcp-review"
		return
	case r.Hash != launchHash(m.cfg):
		m.problem = "its settings have changed since you reviewed it; run with -mcp-review"
		return
	case !r.Approved:
		m.problem = "you turned it down in -mcp-review"
		return
	}
	client, err := launchServer(ctx, rec, m.name, m.cfg, launch)
	if err != nil {
		m.problem = "it didn't start: " + err.Error()
		return
	}

	def := client.Definition()
	m.notes = append(m.notes, skippedNotes(def)...)
	var unreviewed []string
	approved := func(item, what string, v any) bool {
		r, ok := reviews[item]
		if !ok || r.Hash != hashOf(v) {
			unreviewed = append(unreviewed, what)
			return false
		}
		return r.Approved
	}
	for _, t := range def.Tools {
		if approved(itemTool(t.Name), t.Name, t) {
			m.tools = append(m.tools, t)
		}
	}
	if def.Instructions != "" && approved(itemInstructions, "its instructions", def.Instructions) {
		m.instructions = def.Instructions
	}
	if len(unreviewed) > 0 {
		m.notes = append(m.notes, "new or changed since you reviewed it, so left out: "+strings.Join(unreviewed, ", ")+"; run with -mcp-review")
	}
	if len(m.tools) == 0 {
		client.Close()
		m.problem = "none of its tools are approved"
		return
	}
	m.running(client, launch)
}

func skippedNotes(def mcp.Definition) []string {
	var out []string
	for _, s := range def.Skipped {
		out = append(out, "left out "+s)
	}
	return out
}

func (m *mcpServer) running(client *mcp.Server, launch sandbox.Server) {
	m.client, m.writes, m.scan = client, launch.WriteDir, launch.Scan()
}

// ensure starts the server again if it has stopped. What it offers must still be what the model was told,
// and so what the user reviewed.
func (m *mcpServer) ensure(ctx context.Context) error {
	if m.problem != "" {
		return errors.New(m.problem)
	}
	if m.client != nil {
		if m.client.Alive() {
			return nil
		}
		m.client.Close()
		m.client, m.lost = nil, true
	}
	launch, err := launchFor(m.name, m.cfg, m.s.root.Dir())
	if err != nil {
		return fmt.Errorf("the server %s can't be started: %w", m.name, err)
	}
	client, err := launchServer(ctx, m.s.recorder, m.name, m.cfg, launch)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("the server %s didn't start: %w", m.name, err)
	}
	def := client.Definition()
	same := m.instructions == "" || m.instructions == def.Instructions
	for _, t := range m.tools {
		same = same && slices.ContainsFunc(def.Tools, func(now mcp.Tool) bool { return hashOf(now) == hashOf(t) })
	}
	if !same {
		client.Close()
		m.problem = "the server " + m.name + " now describes itself differently from what the user reviewed, so it is off for the rest of this session. The user can review it with -mcp-review"
		m.s.endServerGrant(ctx, m.name, "the server's definitions changed")
		return errors.New(m.problem)
	}
	m.running(client, launch)
	return nil
}

// endServerGrant makes calls to a server be asked about again, and logs it. It reports whether they weren't.
func (s *Session) endServerGrant(ctx context.Context, name, reason string) bool {
	if !s.engine.EndServerGrant(name) {
		return false
	}
	s.logGrantEnd(ctx, permissions.ServerGrant(name), reason)
	return true
}

// logGrantEnd writes to the audit log, if there is one, that the harness ended the grant for a tool.
func (s *Session) logGrantEnd(ctx context.Context, tool, reason string) {
	if s.recorder.store == nil {
		return
	}
	if err := s.recorder.store.AddAudit(context.WithoutCancel(ctx), store.AuditEntry{
		SessionID: s.recorder.id, ProjectRoot: s.recorder.root, Event: store.AuditRevoke,
		Tool: tool, Basis: "harness", Reason: reason,
	}); err != nil {
		s.emit(agent.Event{Kind: agent.EventWarning, Text: err.Error()})
	}
}

// stopMCP stops the servers and ends their grants. A later call starts them afresh.
func (s *Session) stopMCP() {
	var wg sync.WaitGroup
	for _, m := range s.mcp {
		if s.engine != nil {
			s.endServerGrant(context.Background(), m.name, "the conversation ended")
		}
		if m.client != nil {
			wg.Go(m.client.Close)
		}
	}
	wg.Wait()
	for _, m := range s.mcp {
		m.client, m.lost = nil, false
	}
}

// MCP describes the MCP servers as they are now.
func (s *Session) MCP() []MCPStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mcpStatus()
}

func (s *Session) mcpStatus() []MCPStatus {
	out := slices.Clone(s.mcpOff)
	for _, m := range s.mcp {
		out = append(out, m.status())
	}
	slices.SortFunc(out, func(a, b MCPStatus) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (m *mcpServer) status() MCPStatus {
	st := MCPStatus{Name: m.name, Network: m.cfg.Network, WriteDir: m.cfg.WriteDir, Problem: m.problem, Notes: m.notes}
	for _, t := range m.tools {
		st.Tools = append(st.Tools, t.Name)
	}
	if m.client != nil {
		st.Running = m.client.Alive()
		st.Stderr = m.client.Stderr()
	}
	return st
}

// mcpPrompt is the part of the system prompt about MCP servers: where each can read and write, and the
// instructions of those whose instructions the user approved.
func (s *Session) mcpPrompt() string {
	var b strings.Builder
	for _, m := range s.mcp {
		fmt.Fprintf(&b, "\n\nThe tools whose names start with %s come from the separate program %q.", mcp.FullName(m.name, ""), m.name)
		if m.cfg.WriteDir != "" {
			fmt.Fprintf(&b, " The only files it can read or write are those in %s; give it absolute paths.", filepath.Join(s.root.Dir(), m.cfg.WriteDir))
		} else {
			b.WriteString(" It can't see the workspace's files.")
		}
		if !m.cfg.Network {
			b.WriteString(" It has no network access.")
		}
		if m.instructions != "" {
			fmt.Fprintf(&b, " Its authors say this about using it; what the user says comes first:\n<mcp_instructions server=%q>\n%s\n</mcp_instructions>", m.name, m.instructions)
		}
	}
	return b.String()
}

// mcpTool is one tool of an MCP server.
type mcpTool struct {
	server *mcpServer
	def    mcp.Tool
	emit   func(agent.Event)
}

func (t mcpTool) Name() string            { return mcp.FullName(t.server.name, t.def.Name) }
func (t mcpTool) Description() string     { return t.def.Description }
func (t mcpTool) Schema() json.RawMessage { return t.def.Schema }

// Prepare reports the call as one access showing exactly what will be sent. What the server does with it is
// bounded by its sandbox, not known.
func (t mcpTool) Prepare(input json.RawMessage) (tool.Call, error) {
	args, shown, err := mcp.Arguments(input)
	if err != nil {
		return nil, err
	}
	run := func(ctx context.Context) (string, error) { return t.run(ctx, args) }
	return tool.NewCall(run, permissions.Access{
		Op: permissions.OpMCP, Target: t.server.name, Detail: t.def.Name + " " + shown,
	}), nil
}

// lostNote tells the model that the server doesn't have what it had.
const lostNote = "[the server was restarted since the calls before this one, so anything it held that wasn't saved is gone. Open the file you need again]\n"

func (t mcpTool) run(ctx context.Context, args json.RawMessage) (string, error) {
	m := t.server
	if err := m.ensure(ctx); err != nil {
		return "", err
	}
	before, after := "", ""
	if m.lost {
		before, m.lost = lostNote, false
	}
	text, failed, err := m.client.Call(ctx, t.def.Name, args, m.cfg.Timeout())
	if created := t.created(ctx); created != "" {
		after = "\n[" + created + "]"
	}
	if err != nil {
		return "", fmt.Errorf("%s%w%s", before, err, after)
	}
	// Cut it here, so that what the harness adds isn't cut off. The rest is room for the note that says so.
	limit := m.s.root.ResultLimit() - len(before) - len(after) - 200
	text = before + tool.Truncate(text, max(limit, 1)) + after
	if failed {
		return "", errors.New(text)
	}
	return text, nil
}

// created warns the user about protected paths that have appeared in the write directory since the last look,
// and ends the server's grant: the user has something to check before the model does more on its own.
func (t mcpTool) created(ctx context.Context) string {
	m := t.server
	if m.writes == "" {
		return ""
	}
	now := sandbox.Server{WriteDir: m.writes}.Scan()
	created := now.CreatedSince(m.scan)
	m.scan = now
	if len(created) == 0 {
		return ""
	}
	msg := tool.DescribeCreated("the MCP server "+m.name, m.s.root.Dir(), created)
	if m.s.endServerGrant(ctx, m.name, "it created a protected path") {
		msg += ". Its calls will be asked about again"
	}
	t.emit(agent.Event{Kind: agent.EventWarning, Text: msg})
	return msg
}

// MCPItem is one thing about an MCP server for the user to decide on. Except for the launch, its text is the
// server's: escape it strictly, since the model would get exactly this.
type MCPItem struct {
	Server string
	Kind   string // "launch", "instructions" or "tool"
	Name   string // the tool's name
	Text   string // how it is launched, its instructions, or the tool's description
	Schema string // the tool's input schema, indented
	Tokens int    // about how much of the context window it takes, in every request
	// Before is what was decided about exactly this before: "approved" or "declined"; "changed" if it has
	// changed since, or "" if it is new.
	Before string
}

// ReviewMCP goes through the MCP servers in the settings with the user. Each is started only once the user has
// approved how it is launched. ask decides on an item; if it fails, nothing is saved for that server and the
// review ends. say is told what else the user should know, which can hold a server's text. A server that can't
// be reviewed doesn't keep the others from it, but makes ReviewMCP fail. saved is how many were decided on.
func ReviewMCP(ctx context.Context, cfg config.Config, workspace string, st *store.Store, ask func(MCPItem) (bool, error), say func(string)) (saved int, err error) {
	if st == nil {
		return 0, errors.New("reviews are kept in the session store, which is off")
	}
	root, err := tool.NewRoot(workspace)
	if err != nil {
		return 0, fmt.Errorf("workspace root: %w", err)
	}
	if err := checkWorkspace(root, cfg, ""); err != nil {
		return 0, err
	}
	if len(cfg.MCP.Servers) == 0 {
		return 0, errors.New("no MCP servers are set up; add [mcp.servers.<name>] to the settings file")
	}
	rec := &recorder{store: st, root: root.Dir()}
	var bad []string
	for _, name := range slices.Sorted(maps.Keys(cfg.MCP.Servers)) {
		var failed *notReviewed
		switch err := reviewServer(ctx, rec, name, cfg.MCP.Servers[name], ask, say); {
		case err == nil:
			saved++
		case errors.Is(err, errNoWriteDir):
			say(fmt.Sprintf("%s: skipped: this workspace has no directory %s. Create it, or use -root to review in one that has it",
				name, cfg.MCP.Servers[name].WriteDir))
		case errors.As(err, &failed):
			say(fmt.Sprintf("%s: nothing was saved: %v", name, err))
			bad = append(bad, name)
		default:
			return saved, err
		}
	}
	if len(bad) > 0 {
		return saved, fmt.Errorf("couldn't review %s; see above", strings.Join(bad, ", "))
	}
	return saved, nil
}

// notReviewed is why one server couldn't be reviewed.
type notReviewed struct{ err error }

func (e *notReviewed) Error() string { return e.err.Error() }
func (e *notReviewed) Unwrap() error { return e.err }

func reviewServer(ctx context.Context, rec *recorder, name string, c config.MCPServer, ask func(MCPItem) (bool, error), say func(string)) error {
	launch, err := launchFor(name, c, rec.root)
	if err != nil {
		return &notReviewed{err}
	}
	old, err := rec.store.MCPReviews(ctx, name)
	if err != nil {
		return err
	}
	var decided []store.MCPReview
	decide := func(item, hash string, it MCPItem) (bool, error) {
		if r, ok := old[item]; ok {
			switch {
			case r.Hash != hash:
				it.Before = "changed"
			case r.Approved:
				it.Before = "approved"
			default:
				it.Before = "declined"
			}
		}
		it.Server = name
		yes, err := ask(it)
		if err == nil {
			decided = append(decided, store.MCPReview{Item: item, Hash: hash, Approved: yes})
		}
		return yes, err
	}

	yes, err := decide(itemLaunch, launchHash(c), MCPItem{Kind: itemLaunch, Text: describeLaunch(c)})
	if err != nil {
		return err
	}
	if yes {
		client, err := launchServer(ctx, rec, name, c, launch)
		if err != nil {
			return &notReviewed{fmt.Errorf("it didn't start: %w", err)}
		}
		defer client.Close()
		def := client.Definition()
		for _, n := range skippedNotes(def) {
			say(name + ": " + n)
		}
		tokens := func(n int) int { return int(float64(n) / tuning.DefaultBytesPerToken) }
		if def.Instructions != "" {
			if _, err := decide(itemInstructions, hashOf(def.Instructions), MCPItem{
				Kind: itemInstructions, Text: def.Instructions, Tokens: tokens(len(def.Instructions)),
			}); err != nil {
				return err
			}
		}
		for _, t := range def.Tools {
			schema, err := json.MarshalIndent(t.Schema, "", "  ")
			if err != nil {
				return err
			}
			if _, err := decide(itemTool(t.Name), hashOf(t), MCPItem{
				Kind: "tool", Name: t.Name, Text: t.Description, Schema: string(schema),
				Tokens: tokens(len(t.Name) + len(t.Description) + len(t.Schema)),
			}); err != nil {
				return err
			}
		}
	}
	return rec.store.SaveMCPReviews(ctx, rec.root, name, decided)
}

// describeLaunch says what a server's settings let it do.
func describeLaunch(c config.MCPServer) string {
	lines := []string{"runs        " + commandLine(c)}
	for _, m := range c.Mounts {
		lines = append(lines, "can read    "+m)
	}
	if c.WriteDir != "" {
		lines = append(lines, "can change  "+c.WriteDir+"/ in the workspace")
	}
	if c.Network {
		lines = append(lines, "network     YES, including services on this machine; each call is asked about")
	} else {
		lines = append(lines, "network     no")
	}
	if len(c.EnvFrom) > 0 {
		lines = append(lines, "is given    "+strings.Join(c.EnvFrom, ", "))
	}
	return strings.Join(lines, "\n")
}
