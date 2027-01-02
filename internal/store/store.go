// Package store persists sessions in a SQLite database: one file, opened in-process, no server.
//
// This is the only package that imports the SQLite driver, so the driver can be swapped (e.g. for a
// cgo-free one) without touching anything else.
//
// Messages are append-only. Thinking signatures bind the exact history before them, so a stored message
// is never rewritten; the schema enforces this with triggers.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3" // registers the "sqlite3" driver; cgo, builds SQLite's C source

	"github.com/mogar/harnisch/internal/chat"
)

// ErrNotFound is returned when a session doesn't exist.
var ErrNotFound = errors.New("session not found")

// ErrConflict is returned when an append doesn't continue from the end of the stored session, e.g.
// because another process appended to it in the meantime.
var ErrConflict = errors.New("session was modified concurrently")

// DefaultPath is where sessions live unless configured otherwise: $XDG_DATA_HOME/harnisch/sessions.db,
// falling back to ~/.local/share. Keep it on a local filesystem: SQLite's WAL mode relies on file
// locks and shared memory that network filesystems don't provide reliably.
func DefaultPath() (string, error) {
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("finding home directory: %w", err)
		}
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "harnisch", "sessions.db"), nil
}

type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path and brings its schema up to date.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("creating store directory: %w", err)
	}
	// Sessions hold everything the model saw, so the file is private. Create it ourselves so it never
	// exists with looser permissions; SQLite gives its -wal and -shm files the database file's mode.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("creating %s: %w", path, err)
	}
	f.Close()
	// Connection settings go in the DSN so every pooled connection gets them:
	//   WAL: readers never block the writer, and a crash can't leave a half-written transaction.
	//   busy_timeout: a second writer waits up to 5s for the lock instead of failing immediately.
	//   foreign_keys: enforce the REFERENCES constraints below (off by default in SQLite).
	//   synchronous=FULL: fsync on every commit; writes are tiny, and this is also a forensic record.
	// The path is percent-encoded, since in a URI ? starts the options, # ends them and % escapes: a
	// path holding them would otherwise change the settings or open another file. SQLite decodes it.
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on&_synchronous=FULL&_txlock=immediate"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Schema migrations, applied in order. PRAGMA user_version records how many have run. Never edit a
// migration once it has shipped; add a new one.
var migrations = []string{
	`
	CREATE TABLE sessions (
		id           TEXT PRIMARY KEY,
		project_root TEXT NOT NULL,
		title        TEXT NOT NULL DEFAULT '',
		created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
		updated_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
	);
	CREATE INDEX sessions_by_project ON sessions (project_root, updated_at);

	-- One row per chat.Message. body is the message's JSON, so provider-specific raw data (thinking
	-- signatures, fallback markers) is kept intact rather than split into columns.
	CREATE TABLE messages (
		session_id TEXT    NOT NULL REFERENCES sessions (id),
		seq        INTEGER NOT NULL,
		role       TEXT    NOT NULL,
		provider   TEXT    NOT NULL,
		model      TEXT    NOT NULL,
		body       TEXT    NOT NULL,
		created_at TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
		PRIMARY KEY (session_id, seq)
	) WITHOUT ROWID;
	CREATE TRIGGER messages_no_update BEFORE UPDATE ON messages
		BEGIN SELECT RAISE(ABORT, 'messages are append-only'); END;
	CREATE TRIGGER messages_no_delete BEFORE DELETE ON messages
		BEGIN SELECT RAISE(ABORT, 'messages are append-only'); END;

	-- One row per inference call, priced later by model.
	CREATE TABLE usage (
		id                 INTEGER PRIMARY KEY,
		session_id         TEXT    NOT NULL REFERENCES sessions (id),
		provider           TEXT    NOT NULL,
		model              TEXT    NOT NULL,
		input_tokens       INTEGER NOT NULL,
		output_tokens      INTEGER NOT NULL,
		cache_read_tokens  INTEGER NOT NULL,
		cache_write_tokens INTEGER NOT NULL,
		created_at         TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
	);
	CREATE INDEX usage_by_session ON usage (session_id);
	`,
	`
	-- One row per permission decision, written before the tool runs, plus a row per revocation. It's a
	-- security record, so it's append-only like messages. session_id is NULL for a revocation made
	-- before the session saved anything.
	CREATE TABLE audit (
		id           INTEGER PRIMARY KEY,
		session_id   TEXT    REFERENCES sessions (id),
		project_root TEXT    NOT NULL,
		event        TEXT    NOT NULL,             -- 'decision' or 'revoke'
		tool         TEXT    NOT NULL,             -- '' on a revoke of every grant
		tool_use_id  TEXT    NOT NULL DEFAULT '',  -- joins to the tool call in messages
		input        TEXT    NOT NULL DEFAULT '',  -- the tool call's input JSON, as the model sent it
		accesses     TEXT    NOT NULL DEFAULT '[]',-- JSON list of {"op", "path"}
		allowed      INTEGER NOT NULL,
		basis        TEXT    NOT NULL,             -- how the decision was reached, e.g. 'policy', 'user_deny'
		reason       TEXT    NOT NULL DEFAULT '',  -- the user's reason for a denial
		created_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
	);
	CREATE INDEX audit_by_project ON audit (project_root, id);
	CREATE INDEX audit_by_session ON audit (session_id, id);
	CREATE TRIGGER audit_no_update BEFORE UPDATE ON audit
		BEGIN SELECT RAISE(ABORT, 'the audit log is append-only'); END;
	CREATE TRIGGER audit_no_delete BEFORE DELETE ON audit
		BEGIN SELECT RAISE(ABORT, 'the audit log is append-only'); END;

	-- Grants the user chose to remember for a workspace. Revoking deletes the row; the audit log keeps
	-- the history of both.
	CREATE TABLE grants (
		project_root TEXT NOT NULL,
		tool         TEXT NOT NULL,
		op           TEXT NOT NULL,
		created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
		PRIMARY KEY (project_root, tool, op)
	) WITHOUT ROWID;
	`,
	`
	-- A subagent's conversation is a session of its own, linked to the session and the tool call that
	-- started it. Top-level sessions have no parent.
	ALTER TABLE sessions ADD COLUMN parent_id TEXT REFERENCES sessions (id);
	ALTER TABLE sessions ADD COLUMN parent_tool_use_id TEXT NOT NULL DEFAULT '';
	CREATE INDEX sessions_by_parent ON sessions (parent_id);
	`,
	`
	-- What the user decided about each part of an MCP server when reviewing it: how it is launched, its
	-- instructions, and each tool. hash is of exactly what was shown, so a decision lapses when that
	-- changes. Reviewing again replaces a server's rows; the audit log keeps the history.
	CREATE TABLE mcp_reviews (
		server     TEXT    NOT NULL,
		item       TEXT    NOT NULL,
		hash       TEXT    NOT NULL,
		approved   INTEGER NOT NULL,
		created_at TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
		PRIMARY KEY (server, item)
	) WITHOUT ROWID;
	`,
}

func (s *Store) migrate() error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("reading schema version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this build supports (%d)", version, len(migrations))
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("applying migration %d: %w", i+1, err)
		}
		// PRAGMA can't take a bound parameter; i is an int we control.
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing migration %d: %w", i+1, err)
		}
	}
	return nil
}

// Session summarizes a stored session.
type Session struct {
	ID          string
	ProjectRoot string
	// ParentID is the session whose subagent this is, and ParentToolUseID the tool call that started it;
	// both are empty for a top-level session.
	ParentID        string
	ParentToolUseID string
	Title           string
	Messages        int
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Usage is the token accounting for one inference call.
type Usage struct {
	Provider, Model                   string
	InputTokens, OutputTokens         int
	CacheReadTokens, CacheWriteTokens int
}

// timestamp is the current time as stored in sessions. SQLite's clock stops at milliseconds, which two
// quick updates can share, leaving their order unknown. The fixed width keeps text order the same as
// time order; rows written with SQLite's default sort correctly among these, to the millisecond.
func timestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
}

// Create starts a new, empty session for a project and returns its ID.
func (s *Store) Create(ctx context.Context, projectRoot string) (string, error) {
	return s.create(ctx, projectRoot, nil, "")
}

// CreateChild starts a new, empty session for a subagent, started by tool call toolUseID of session
// parentID, and returns its ID. It belongs to the parent's project.
func (s *Store) CreateChild(ctx context.Context, parentID, toolUseID string) (string, error) {
	parent, err := s.Get(ctx, parentID)
	if err != nil {
		return "", fmt.Errorf("parent session %s: %w", parentID, err)
	}
	return s.create(ctx, parent.ProjectRoot, parentID, toolUseID)
}

func (s *Store) create(ctx context.Context, projectRoot string, parentID any, toolUseID string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	now := timestamp()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (id, project_root, parent_id, parent_tool_use_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		id, projectRoot, parentID, toolUseID, now, now); err != nil {
		return "", fmt.Errorf("creating session: %w", err)
	}
	return id, nil
}

// Append stores msgs as messages firstSeq, firstSeq+1, ... of the session, and the usage rows, in one
// transaction: either all of it is saved or none of it. firstSeq must equal the number of messages
// already stored, otherwise ErrConflict is returned and nothing is written.
func (s *Store) Append(ctx context.Context, sessionID string, firstSeq int, msgs []chat.Message, usage []Usage) error {
	if len(msgs) == 0 && len(usage) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil) // _txlock=immediate: take the write lock now, not at first write
	if err != nil {
		return fmt.Errorf("beginning append: %w", err)
	}
	defer tx.Rollback() // no-op after Commit

	var title string
	var next int
	err = tx.QueryRowContext(ctx, `
		SELECT s.title, (SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id)
		FROM sessions s WHERE s.id = ?`, sessionID).Scan(&title, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("reading session: %w", err)
	}
	if next != firstSeq {
		return fmt.Errorf("%w: expected to append at message %d, store has %d", ErrConflict, firstSeq, next)
	}

	for i, m := range msgs {
		body, err := json.Marshal(m)
		if err != nil {
			return fmt.Errorf("encoding message %d: %w", firstSeq+i, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO messages (session_id, seq, role, provider, model, body) VALUES (?, ?, ?, ?, ?, ?)`,
			sessionID, firstSeq+i, string(m.Role), m.Provider, m.Model, string(body)); err != nil {
			return fmt.Errorf("storing message %d: %w", firstSeq+i, err)
		}
		if title == "" && m.Role == chat.RoleUser {
			title = makeTitle(m.TextContent())
		}
	}
	for _, u := range usage {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage (session_id, provider, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			sessionID, u.Provider, u.Model, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens); err != nil {
			return fmt.Errorf("storing usage: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions SET title = ?, updated_at = ? WHERE id = ?`,
		title, timestamp(), sessionID); err != nil {
		return fmt.Errorf("updating session: %w", err)
	}
	return tx.Commit()
}

// Messages loads a session's messages in order.
func (s *Store) Messages(ctx context.Context, sessionID string) ([]chat.Message, error) {
	if _, err := s.Get(ctx, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq, body FROM messages WHERE session_id = ? ORDER BY seq`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("loading messages: %w", err)
	}
	defer rows.Close()
	var msgs []chat.Message
	for rows.Next() {
		var seq int
		var body string
		if err := rows.Scan(&seq, &body); err != nil {
			return nil, err
		}
		if seq != len(msgs) {
			return nil, fmt.Errorf("session %s is missing message %d", sessionID, len(msgs))
		}
		var m chat.Message
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			return nil, fmt.Errorf("decoding message %d: %w", seq, err)
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// TotalUsage sums a session's token usage.
func (s *Store) TotalUsage(ctx context.Context, sessionID string) (Usage, error) {
	var u Usage
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0)
		FROM usage WHERE session_id = ?`, sessionID).
		Scan(&u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens)
	return u, err
}

// Get returns one session's summary.
func (s *Store) Get(ctx context.Context, sessionID string) (Session, error) {
	sessions, err := s.query(ctx, `WHERE s.id = ?`, sessionID)
	if err != nil {
		return Session{}, err
	}
	if len(sessions) == 0 {
		return Session{}, ErrNotFound
	}
	return sessions[0], nil
}

// List returns a project's top-level sessions, most recently updated first. Subagents' sessions are
// left out; Children lists them.
func (s *Store) List(ctx context.Context, projectRoot string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 20
	}
	return s.query(ctx, `WHERE s.project_root = ? AND s.parent_id IS NULL
		ORDER BY s.updated_at DESC, s.rowid DESC LIMIT ?`, projectRoot, limit)
}

// Children returns the sessions of the subagents a session started, in the order they started.
func (s *Store) Children(ctx context.Context, parentID string) ([]Session, error) {
	return s.query(ctx, `WHERE s.parent_id = ? ORDER BY s.created_at, s.rowid`, parentID)
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.project_root, COALESCE(s.parent_id, ''), s.parent_tool_use_id, s.title, s.created_at, s.updated_at,
		       (SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id)
		FROM sessions s `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var ss Session
		var created, updated string
		if err := rows.Scan(&ss.ID, &ss.ProjectRoot, &ss.ParentID, &ss.ParentToolUseID, &ss.Title, &created, &updated, &ss.Messages); err != nil {
			return nil, err
		}
		ss.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		ss.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		out = append(out, ss)
	}
	return out, rows.Err()
}

// makeTitle turns the first user message into a one-line title.
func makeTitle(text string) string {
	t := strings.Join(strings.Fields(text), " ")
	if r := []rune(t); len(r) > 80 {
		t = string(r[:77]) + "..."
	}
	return t
}

// AuditEntry is one row of the audit log.
type AuditEntry struct {
	ID          int64
	SessionID   string // empty if the event happened before the session saved anything
	ProjectRoot string
	Event       string // one of the Audit constants
	Tool        string
	ToolUseID   string
	Input       json.RawMessage
	Accesses    json.RawMessage
	Allowed     bool
	Basis       string
	Reason      string
	CreatedAt   time.Time
}

const (
	AuditDecision = "decision"
	AuditRevoke   = "revoke"
	// AuditMCPStart is the start of an MCP server, written before it starts; Tool is its name.
	AuditMCPStart = "mcp_start"
	// AuditMCPReview is a review of an MCP server; Tool is its name, and Input the decisions.
	AuditMCPReview = "mcp_review"
)

// AddAudit appends a permission decision to the audit log.
func (s *Store) AddAudit(ctx context.Context, e AuditEntry) error {
	_, err := s.addAudit(ctx, s.db, e)
	return err
}

// execer is satisfied by both *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) addAudit(ctx context.Context, db execer, e AuditEntry) (int64, error) {
	accesses := e.Accesses
	if len(accesses) == 0 {
		accesses = json.RawMessage("[]")
	}
	res, err := db.ExecContext(ctx, `
		INSERT INTO audit (session_id, project_root, event, tool, tool_use_id, input, accesses, allowed, basis, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nullable(e.SessionID), e.ProjectRoot, e.Event, e.Tool, e.ToolUseID, string(e.Input), string(accesses),
		e.Allowed, e.Basis, e.Reason)
	if err != nil {
		return 0, fmt.Errorf("writing audit log: %w", err)
	}
	return res.LastInsertId()
}

// Audit returns the last limit entries of a workspace's audit log, oldest first.
func (s *Store) Audit(ctx context.Context, projectRoot string, limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT * FROM (
			SELECT id, COALESCE(session_id, ''), project_root, event, tool, tool_use_id, input, accesses,
			       allowed, basis, reason, created_at
			FROM audit WHERE project_root = ? ORDER BY id DESC LIMIT ?
		) ORDER BY id`, projectRoot, limit)
	if err != nil {
		return nil, fmt.Errorf("reading audit log: %w", err)
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var input, accesses, created string
		if err := rows.Scan(&e.ID, &e.SessionID, &e.ProjectRoot, &e.Event, &e.Tool, &e.ToolUseID, &input,
			&accesses, &e.Allowed, &e.Basis, &e.Reason, &created); err != nil {
			return nil, err
		}
		e.Input, e.Accesses = json.RawMessage(input), json.RawMessage(accesses)
		e.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Grant is a permission the user chose to remember for a workspace. Op is the permissions.Op name,
// e.g. "write".
type Grant struct {
	Tool, Op  string
	CreatedAt time.Time
}

// Grants returns a workspace's saved grants.
func (s *Store) Grants(ctx context.Context, projectRoot string) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tool, op, created_at FROM grants WHERE project_root = ? ORDER BY tool, op`, projectRoot)
	if err != nil {
		return nil, fmt.Errorf("reading grants: %w", err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var created string
		if err := rows.Scan(&g.Tool, &g.Op, &created); err != nil {
			return nil, err
		}
		g.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, g)
	}
	return out, rows.Err()
}

// SaveGrant remembers a grant for a workspace. Saving one that exists already is not an error.
func (s *Store) SaveGrant(ctx context.Context, projectRoot, tool, op string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO grants (project_root, tool, op) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
		projectRoot, tool, op)
	if err != nil {
		return fmt.Errorf("saving grant: %w", err)
	}
	return nil
}

// RevokeGrants deletes a workspace's saved grants for tool, or all of them when tool is "", and logs
// the revocation in the audit log in the same transaction. sessionID may be empty.
func (s *Store) RevokeGrants(ctx context.Context, projectRoot, sessionID, tool string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
		DELETE FROM grants WHERE project_root = ? AND (? = '' OR tool = ?)`, projectRoot, tool, tool)
	if err != nil {
		return 0, fmt.Errorf("revoking grants: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := s.addAudit(ctx, tx, AuditEntry{
		SessionID: sessionID, ProjectRoot: projectRoot, Event: AuditRevoke, Tool: tool, Basis: "user",
	}); err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

// MCPReview is the user's decision about one part of an MCP server.
type MCPReview struct {
	Item     string `json:"item"`
	Hash     string `json:"hash"`
	Approved bool   `json:"approved"`
}

// MCPReviews returns the decisions about a server, by item.
func (s *Store) MCPReviews(ctx context.Context, server string) (map[string]MCPReview, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT item, hash, approved FROM mcp_reviews WHERE server = ?`, server)
	if err != nil {
		return nil, fmt.Errorf("reading MCP reviews: %w", err)
	}
	defer rows.Close()
	out := make(map[string]MCPReview)
	for rows.Next() {
		var r MCPReview
		if err := rows.Scan(&r.Item, &r.Hash, &r.Approved); err != nil {
			return nil, err
		}
		out[r.Item] = r
	}
	return out, rows.Err()
}

// SaveMCPReviews replaces the decisions about a server and logs them in the audit log, in one transaction.
// They hold in every workspace; projectRoot is the one the review was made in.
func (s *Store) SaveMCPReviews(ctx context.Context, projectRoot, server string, reviews []MCPReview) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_reviews WHERE server = ?`, server); err != nil {
		return fmt.Errorf("saving MCP reviews: %w", err)
	}
	for _, r := range reviews {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_reviews (server, item, hash, approved) VALUES (?, ?, ?, ?)`,
			server, r.Item, r.Hash, r.Approved); err != nil {
			return fmt.Errorf("saving MCP reviews: %w", err)
		}
	}
	input, err := json.Marshal(reviews)
	if err != nil {
		return err
	}
	if _, err := s.addAudit(ctx, tx, AuditEntry{
		ProjectRoot: projectRoot, Event: AuditMCPReview, Tool: server, Input: input, Allowed: true, Basis: "user",
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
