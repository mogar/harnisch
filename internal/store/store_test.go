package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/chat"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nested", "sessions.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

var ctx = context.Background()

func conversation() []chat.Message {
	return []chat.Message{
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.Text{Text: "  Fix the\n grep bug please  "}}},
		{Role: chat.RoleAssistant, Provider: "anthropic", Model: "claude-opus-5-5", Blocks: []chat.Block{
			chat.Thinking{Text: "look at fs.go", Raw: json.RawMessage(`{"type":"thinking","thinking":"look at fs.go","signature":"c2lnbmF0dXJl+/=="}`)},
			chat.Text{Text: "Reading it."},
			chat.ToolUse{ID: "toolu_1", Name: "read_file", Input: json.RawMessage(`{"path":"internal/tool/fs.go"}`)},
		}},
		{Role: chat.RoleUser, Blocks: []chat.Block{chat.ToolResult{ID: "toolu_1", Name: "read_file", Content: "1: package tool"}}},
		{Role: chat.RoleAssistant, Provider: "anthropic", Model: "claude-opus-4-8", Blocks: []chat.Block{
			chat.Opaque{Provider: "anthropic", Type: "fallback", Raw: json.RawMessage(`{"type":"fallback","to":{"model":"claude-opus-4-8"}}`)},
			chat.Text{Text: "Done."},
		}},
	}
}

func TestRoundTripAcrossReopen(t *testing.T) {
	s, path := openTemp(t)
	id, err := s.Create(ctx, "/work/harnisch")
	if err != nil {
		t.Fatal(err)
	}
	msgs := conversation()
	// Two appends, as the agent does across loop steps.
	if err := s.Append(ctx, id, 0, msgs[:1], nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(ctx, id, 1, msgs[1:], []Usage{
		{Provider: "anthropic", Model: "claude-opus-5-5", InputTokens: 10, OutputTokens: 5, CacheReadTokens: 100, CacheWriteTokens: 7},
		{Provider: "anthropic", Model: "claude-opus-4-8", InputTokens: 3, OutputTokens: 2},
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Messages(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(msgs)
	gotJSON, _ := json.Marshal(got)
	if string(gotJSON) != string(want) {
		t.Errorf("messages changed in storage:\n got %s\nwant %s", gotJSON, want)
	}
	th := got[1].Blocks[0].(chat.Thinking)
	var sig struct{ Signature string }
	json.Unmarshal(th.Raw, &sig)
	if sig.Signature != "c2lnbmF0dXJl+/==" {
		t.Errorf("signature = %q", sig.Signature)
	}

	sess, err := s2.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Title != "Fix the grep bug please" || sess.Messages != 4 || sess.ProjectRoot != "/work/harnisch" {
		t.Errorf("session = %+v", sess)
	}
	if sess.CreatedAt.IsZero() || sess.UpdatedAt.Before(sess.CreatedAt) {
		t.Errorf("timestamps = %v, %v", sess.CreatedAt, sess.UpdatedAt)
	}
	u, err := s2.TotalUsage(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if u.InputTokens != 13 || u.OutputTokens != 7 || u.CacheReadTokens != 100 || u.CacheWriteTokens != 7 {
		t.Errorf("usage = %+v", u)
	}
}

func TestAppendConflict(t *testing.T) {
	s, _ := openTemp(t)
	id, _ := s.Create(ctx, "/w")
	msgs := conversation()
	if err := s.Append(ctx, id, 0, msgs[:2], nil); err != nil {
		t.Fatal(err)
	}
	// A second writer that thinks the session is shorter (or longer) must not interleave.
	for _, seq := range []int{0, 1, 3} {
		if err := s.Append(ctx, id, seq, msgs[2:3], nil); !errors.Is(err, ErrConflict) {
			t.Errorf("Append at %d: err = %v, want ErrConflict", seq, err)
		}
	}
	if got, _ := s.Messages(ctx, id); len(got) != 2 {
		t.Errorf("a conflicting append stored messages: %d", len(got))
	}
	if err := s.Append(ctx, id, 0, msgs[:1], nil); !errors.Is(err, ErrConflict) {
		t.Errorf("re-append: %v", err)
	}
	if err := s.Append(ctx, "nope", 0, msgs[:1], nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown session: %v", err)
	}
}

func TestMessagesAreAppendOnly(t *testing.T) {
	s, _ := openTemp(t)
	id, _ := s.Create(ctx, "/w")
	if err := s.Append(ctx, id, 0, conversation()[:1], nil); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE messages SET body = '{}' WHERE session_id = ?`,
		`DELETE FROM messages WHERE session_id = ?`,
	} {
		if _, err := s.db.Exec(q, id); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v", q, err)
		}
	}
}

func TestListByProject(t *testing.T) {
	s, _ := openTemp(t)
	a, _ := s.Create(ctx, "/proj/a")
	b, _ := s.Create(ctx, "/proj/a")
	_, _ = s.Create(ctx, "/proj/other")
	// Touch a after b so it sorts first.
	s.Append(ctx, b, 0, conversation()[:1], nil)
	s.Append(ctx, a, 0, conversation()[:1], nil)

	got, err := s.List(ctx, "/proj/a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != a || got[1].ID != b {
		t.Errorf("List = %+v", got)
	}
	if _, err := s.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get missing: %v", err)
	}
	if _, err := s.Messages(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Messages missing: %v", err)
	}
}

func TestFileSettings(t *testing.T) {
	s, path := openTemp(t)
	var mode string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v", mode, err)
	}
	var fk int
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign_keys = %d, %v", fk, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("db file mode = %v, want 0600", perm)
	}
	// Orphan rows are rejected.
	if _, err := s.db.Exec(`INSERT INTO usage (session_id, provider, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens) VALUES ('ghost', '', '', 0, 0, 0, 0)`); err == nil {
		t.Error("foreign key not enforced")
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	s, path := openTemp(t)
	s.db.Exec(`PRAGMA user_version = 99`)
	s.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Errorf("Open newer schema: %v", err)
	}
}

func TestAuditLog(t *testing.T) {
	s, _ := openTemp(t)
	id, _ := s.Create(ctx, "/w")
	entries := []AuditEntry{
		{SessionID: id, ProjectRoot: "/w", Event: AuditDecision, Tool: "read_file", ToolUseID: "toolu_1",
			Input: json.RawMessage(`{"path":"a.go"}`), Accesses: json.RawMessage(`[{"op":"read","path":"/w/a.go"}]`),
			Allowed: true, Basis: "policy"},
		{SessionID: id, ProjectRoot: "/w", Event: AuditDecision, Tool: "create_file", ToolUseID: "toolu_2",
			Input: json.RawMessage(`{"path":"b.go"}`), Basis: "user_deny", Reason: "not now"},
		{ProjectRoot: "/other", Event: AuditDecision, Tool: "x", Basis: "policy", Allowed: true},
	}
	for _, e := range entries {
		if err := s.AddAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Audit(ctx, "/w", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	if g := got[0]; g.Tool != "read_file" || !g.Allowed || g.SessionID != id || string(g.Accesses) != string(entries[0].Accesses) || g.CreatedAt.IsZero() {
		t.Errorf("first entry = %+v", g)
	}
	if g := got[1]; g.Allowed || g.Reason != "not now" || string(g.Accesses) != "[]" || string(g.Input) != `{"path":"b.go"}` {
		t.Errorf("second entry = %+v", g)
	}
	if last, _ := s.Audit(ctx, "/w", 1); len(last) != 1 || last[0].ToolUseID != "toolu_2" {
		t.Errorf("limit keeps the newest: %+v", last)
	}
	for _, q := range []string{`UPDATE audit SET allowed = 1`, `DELETE FROM audit`} {
		if _, err := s.db.Exec(q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v", q, err)
		}
	}
	if err := s.AddAudit(ctx, AuditEntry{SessionID: "ghost", ProjectRoot: "/w", Event: AuditDecision, Basis: "policy"}); err == nil {
		t.Error("audit entry for a missing session was accepted")
	}
}

func TestGrants(t *testing.T) {
	s, _ := openTemp(t)
	for _, g := range [][2]string{{"edit", "write"}, {"create", "write"}, {"edit", "write"}} {
		if err := s.SaveGrant(ctx, "/w", g[0], g[1]); err != nil {
			t.Fatal(err)
		}
	}
	s.SaveGrant(ctx, "/other", "edit", "write")
	got, err := s.Grants(ctx, "/w")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Tool != "create" || got[1].Tool != "edit" || got[0].CreatedAt.IsZero() {
		t.Errorf("Grants = %+v", got)
	}

	if n, err := s.RevokeGrants(ctx, "/w", "", "edit"); err != nil || n != 1 {
		t.Errorf("revoke edit = %d, %v", n, err)
	}
	if n, err := s.RevokeGrants(ctx, "/w", "", ""); err != nil || n != 1 {
		t.Errorf("revoke all = %d, %v", n, err)
	}
	if got, _ := s.Grants(ctx, "/w"); len(got) != 0 {
		t.Errorf("grants left: %+v", got)
	}
	if got, _ := s.Grants(ctx, "/other"); len(got) != 1 {
		t.Errorf("revoke touched another workspace: %+v", got)
	}
	log, _ := s.Audit(ctx, "/w", 10)
	if len(log) != 2 || log[0].Event != AuditRevoke || log[0].Tool != "edit" || log[1].Tool != "" || log[0].SessionID != "" {
		t.Errorf("revocations not logged: %+v", log)
	}
}

// A database created by the first schema version is upgraded in place, keeping its data.
func TestMigratesVersion1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(migrations[0] + `; PRAGMA user_version = 1;
		INSERT INTO sessions (id, project_root) VALUES ('old', '/w');`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	s.db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != len(migrations) {
		t.Errorf("user_version = %d, want %d", v, len(migrations))
	}
	if _, err := s.Get(ctx, "old"); err != nil {
		t.Errorf("old session lost: %v", err)
	}
	if err := s.AddAudit(ctx, AuditEntry{SessionID: "old", ProjectRoot: "/w", Event: AuditDecision, Basis: "policy"}); err != nil {
		t.Errorf("audit after upgrade: %v", err)
	}
}

// The path goes into a SQLite URI, where ?, # and % have meanings of their own. A path holding them must
// still open that exact file, with the connection settings in force: otherwise part of the path could
// switch off WAL, synchronous writes or foreign keys, or open some other file.
func TestOpenPathWithURICharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "odd %41 dir#1")
	path := filepath.Join(dir, "s?_journal_mode=DELETE&_foreign_keys=off#x.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Create(ctx, "/ws"); err != nil {
		t.Fatal(err)
	}

	for pragma, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "synchronous": "2"} {
		var got string
		if err := s.db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("PRAGMA %s = %q, want %q", pragma, got, want)
		}
	}
	var file string
	if err := s.db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil {
		t.Fatal(err)
	}
	if file != path {
		t.Errorf("the database is %q, want %q", file, path)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if name := e.Name(); !strings.HasPrefix(name, filepath.Base(path)) {
			t.Errorf("unexpected file %q next to the database", name)
		}
	}
}

// A subagent's session belongs to its parent: it is left out of List, so -continue never resumes it,
// and Children finds it.
func TestChildSessions(t *testing.T) {
	s, _ := openTemp(t)
	parent, err := s.Create(ctx, "/w")
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.CreateChild(ctx, parent, "call_1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(ctx, child, 0, conversation()[:1], []Usage{{Provider: "ollama", InputTokens: 5}}); err != nil {
		t.Fatal(err)
	}

	list, err := s.List(ctx, "/w", 10)
	if err != nil || len(list) != 1 || list[0].ID != parent || list[0].ParentID != "" {
		t.Errorf("List = %+v, %v; want only the parent", list, err)
	}
	got, err := s.Get(ctx, child)
	if err != nil || got.ParentID != parent || got.ParentToolUseID != "call_1" || got.ProjectRoot != "/w" || got.Messages != 1 {
		t.Errorf("Get(child) = %+v, %v", got, err)
	}
	kids, err := s.Children(ctx, parent)
	if err != nil || len(kids) != 1 || kids[0].ID != child {
		t.Errorf("Children = %+v, %v", kids, err)
	}
	if _, err := s.CreateChild(ctx, "missing", "call_2"); !errors.Is(err, ErrNotFound) {
		t.Errorf("child of a missing session: %v", err)
	}
	if err := s.AddAudit(ctx, AuditEntry{SessionID: child, ProjectRoot: "/w", Event: AuditDecision, Basis: "policy"}); err != nil {
		t.Errorf("audit in a child session: %v", err)
	}
}

func TestMCPReviews(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first := []MCPReview{{Item: "launch", Hash: "a", Approved: true}, {Item: "tool:x", Hash: "b"}}
	if err := s.SaveMCPReviews(ctx, "/w", "cad", first); err != nil {
		t.Fatal(err)
	}
	// Reviewing again replaces everything about that server, and nothing about others.
	if err := s.SaveMCPReviews(ctx, "/w", "other", first); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveMCPReviews(ctx, "/w", "cad", []MCPReview{{Item: "launch", Hash: "c", Approved: true}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.MCPReviews(ctx, "cad")
	if err != nil || len(got) != 1 || got["launch"] != (MCPReview{Item: "launch", Hash: "c", Approved: true}) {
		t.Errorf("cad = %+v, %v", got, err)
	}
	if got, _ := s.MCPReviews(ctx, "other"); len(got) != 2 || got["tool:x"].Approved {
		t.Errorf("other = %+v", got)
	}
	log, err := s.Audit(ctx, "/w", 10)
	if err != nil || len(log) != 3 || log[0].Event != AuditMCPReview || log[0].Tool != "cad" || !strings.Contains(string(log[0].Input), "tool:x") {
		t.Errorf("audit = %+v, %v", log, err)
	}
}
