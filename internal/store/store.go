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
	dsn := "file:" + path + "?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on&_synchronous=FULL&_txlock=immediate"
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
	Title       string
	Messages    int
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Usage is the token accounting for one inference call.
type Usage struct {
	Provider, Model                   string
	InputTokens, OutputTokens         int
	CacheReadTokens, CacheWriteTokens int
}

// Create starts a new, empty session for a project and returns its ID.
func (s *Store) Create(ctx context.Context, projectRoot string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	if _, err := s.db.ExecContext(ctx, `INSERT INTO sessions (id, project_root) VALUES (?, ?)`, id, projectRoot); err != nil {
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
		UPDATE sessions SET title = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id = ?`,
		title, sessionID); err != nil {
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

// List returns a project's sessions, most recently updated first.
func (s *Store) List(ctx context.Context, projectRoot string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 20
	}
	return s.query(ctx, `WHERE s.project_root = ? ORDER BY s.updated_at DESC, s.rowid DESC LIMIT ?`, projectRoot, limit)
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.project_root, s.title, s.created_at, s.updated_at,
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
		if err := rows.Scan(&ss.ID, &ss.ProjectRoot, &ss.Title, &created, &updated, &ss.Messages); err != nil {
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
