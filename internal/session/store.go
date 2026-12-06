// Package session persists asksh conversations and metadata in local SQLite.
package session

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// StoredSession describes a conversation record in sessions.db.
type StoredSession struct {
	ID        string
	CWD       string
	VCSRoot   string
	Archived  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// StoredEvent is a persisted event row belonging to a session.
type StoredEvent struct {
	ID        int64
	SessionID string
	Kind      string
	Payload   string
	CreatedAt time.Time
}

// SessionSummary describes a session for listing and browsing.
type SessionSummary struct {
	ID         string
	CWD        string
	VCSRoot    string
	Preview    string
	Archived   bool
	EventCount int
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Store manages local SQLite session persistence.
type Store struct {
	db *sql.DB
}

// Open opens (and migrates) the SQLite database at dbPath.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("creating session dir: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite %s: %w", dbPath, err)
	}
	// Single connection keeps SQLite WAL writes serialized cleanly in-process.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=2000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("configuring sqlite (%s): %w", p, err)
		}
	}

	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

func migrate(db *sql.DB) error {
	const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	cwd TEXT NOT NULL,
	vcs_root TEXT NOT NULL DEFAULT '',
	archived INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions(archived, updated_at DESC);

CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	kind TEXT NOT NULL,
	payload TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id, id);

CREATE TABLE IF NOT EXISTS metadata (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	PRIMARY KEY (session_id, key)
);
`
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("migrating sessions schema: %w", err)
	}
	if _, err := db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS events_fts USING fts5(session_id UNINDEXED, event_id UNINDEXED, kind UNINDEXED, text);`); err != nil {
		return fmt.Errorf("migrating events_fts virtual table: %w", err)
	}
	if err := backfillEventsFTS(db); err != nil {
		return err
	}
	if err := migrateTelemetry(db); err != nil {
		return err
	}
	return migrateUsage(db)
}

// backfillEventsFTS indexes any existing events rows not yet present in events_fts.
func backfillEventsFTS(db *sql.DB) error {
	rows, err := db.Query(
		`SELECT e.id, e.session_id, e.kind, e.payload
		 FROM events e
		 WHERE NOT EXISTS (
			SELECT 1 FROM events_fts f WHERE CAST(f.event_id AS INTEGER) = e.id
		 )
		 ORDER BY e.id ASC`,
	)
	if err != nil {
		return fmt.Errorf("querying unindexed events: %w", err)
	}

	type pendingEvent struct {
		id        int64
		sessionID string
		kind      string
		payload   string
	}
	var pending []pendingEvent
	for rows.Next() {
		var ev pendingEvent
		if err := rows.Scan(&ev.id, &ev.sessionID, &ev.kind, &ev.payload); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning unindexed event: %w", err)
		}
		pending = append(pending, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating unindexed events: %w", err)
	}
	// Close cursor before starting write tx because db.SetMaxOpenConns(1).
	_ = rows.Close()

	if len(pending) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("starting backfill tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	stmt, err := tx.Prepare(`INSERT INTO events_fts (session_id, event_id, kind, text) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("preparing backfill insert: %w", err)
	}
	defer func() {
		_ = stmt.Close()
	}()

	for _, ev := range pending {
		if _, err := stmt.Exec(ev.sessionID, ev.id, ev.kind, extractSearchText(ev.kind, ev.payload)); err != nil {
			return fmt.Errorf("backfilling event %d: %w", ev.id, err)
		}
	}
	return tx.Commit()
}

// Close closes the underlying SQLite database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// CreateSession creates a new session row.
func (s *Store) CreateSession(id, cwd, vcsRoot string) (*StoredSession, error) {
	now := time.Now().Unix()
	_, err := s.db.Exec(
		`INSERT INTO sessions (id, cwd, vcs_root, archived, created_at, updated_at) VALUES (?, ?, ?, 0, ?, ?)`,
		id, cwd, vcsRoot, now, now,
	)
	if err != nil {
		return nil, fmt.Errorf("creating session: %w", err)
	}
	return &StoredSession{
		ID:        id,
		CWD:       cwd,
		VCSRoot:   vcsRoot,
		CreatedAt: time.Unix(now, 0),
		UpdatedAt: time.Unix(now, 0),
	}, nil
}

// FindResumable finds the most recently updated unarchived session matching vcsRoot (if non-empty) or cwd within window.
func (s *Store) FindResumable(cwd, vcsRoot string, window time.Duration) (*StoredSession, error) {
	if s == nil || window <= 0 {
		return nil, nil
	}
	cutoff := time.Now().Add(-window).Unix()

	query := `SELECT id, cwd, vcs_root, archived, created_at, updated_at
		FROM sessions
		WHERE archived = 0 AND updated_at >= ? AND vcs_root = '' AND cwd = ?
		ORDER BY updated_at DESC LIMIT 1`
	arg := cwd
	if vcsRoot != "" {
		query = `SELECT id, cwd, vcs_root, archived, created_at, updated_at
			FROM sessions
			WHERE archived = 0 AND updated_at >= ? AND vcs_root = ?
			ORDER BY updated_at DESC LIMIT 1`
		arg = vcsRoot
	}
	sess, err := scanStoredSession(s.db.QueryRow(query, cutoff, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("finding resumable session: %w", err)
	}
	return &sess, nil
}

// GetSession returns the stored session for id, or nil, nil if not found.
func (s *Store) GetSession(id string) (*StoredSession, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	row := s.db.QueryRow(
		`SELECT id, cwd, vcs_root, archived, created_at, updated_at
		 FROM sessions
		 WHERE id = ?`,
		id,
	)
	sess, err := scanStoredSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting session %s: %w", id, err)
	}
	return &sess, nil
}

func scanStoredSession(row *sql.Row) (StoredSession, error) {
	var (
		sess      StoredSession
		archived  int
		createdAt int64
		updatedAt int64
	)
	err := row.Scan(&sess.ID, &sess.CWD, &sess.VCSRoot, &archived, &createdAt, &updatedAt)
	if err != nil {
		return StoredSession{}, err
	}
	sess.Archived = archived != 0
	sess.CreatedAt = time.Unix(createdAt, 0)
	sess.UpdatedAt = time.Unix(updatedAt, 0)
	return sess, nil
}

// ListSessions returns session summaries ordered by updated_at DESC.
// A non-positive limit returns all matching sessions.
func (s *Store) ListSessions(limit int, includeArchived bool) ([]SessionSummary, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}

	var b strings.Builder
	b.WriteString(`SELECT
		s.id,
		s.cwd,
		s.vcs_root,
		s.archived,
		s.created_at,
		s.updated_at,
		(SELECT COUNT(*) FROM events e WHERE e.session_id = s.id) AS event_count,
		COALESCE((SELECT e.payload FROM events e WHERE e.session_id = s.id AND e.kind = 'user' ORDER BY e.id ASC LIMIT 1), '') AS first_user_payload
	FROM sessions s`)
	if !includeArchived {
		b.WriteString(` WHERE s.archived = 0`)
	}
	b.WriteString(` ORDER BY s.updated_at DESC, s.rowid DESC`)

	var args []any
	if limit > 0 {
		b.WriteString(` LIMIT ?`)
		args = append(args, limit)
	}

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []SessionSummary
	for rows.Next() {
		var (
			sum       SessionSummary
			archived  int
			createdAt int64
			updatedAt int64
			payload   string
		)
		if err := rows.Scan(&sum.ID, &sum.CWD, &sum.VCSRoot, &archived, &createdAt, &updatedAt, &sum.EventCount, &payload); err != nil {
			return nil, fmt.Errorf("scanning session summary: %w", err)
		}
		sum.Archived = archived != 0
		sum.CreatedAt = time.Unix(createdAt, 0)
		sum.UpdatedAt = time.Unix(updatedAt, 0)
		sum.Preview = extractUserPreview(payload)
		out = append(out, sum)
	}
	return out, rows.Err()
}

// ForkSession creates a new session by copying events (with FTS indexing) and file_tracker metadata from sourceID.
func (s *Store) ForkSession(sourceID, newID, cwd, vcsRoot string) (*StoredSession, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("session store is not open")
	}
	if sourceID == "" || newID == "" {
		return nil, errors.New("sourceID and newID must be non-empty")
	}

	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("starting fork tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var existingID string
	if err := tx.QueryRow(`SELECT id FROM sessions WHERE id = ?`, sourceID).Scan(&existingID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("source session %q not found", sourceID)
		}
		return nil, fmt.Errorf("checking source session %q: %w", sourceID, err)
	}

	if _, err := tx.Exec(
		`INSERT INTO sessions (id, cwd, vcs_root, archived, created_at, updated_at) VALUES (?, ?, ?, 0, ?, ?)`,
		newID, cwd, vcsRoot, now, now,
	); err != nil {
		return nil, fmt.Errorf("creating forked session: %w", err)
	}

	rows, err := tx.Query(
		`SELECT kind, payload, created_at FROM events WHERE session_id = ? ORDER BY id ASC`,
		sourceID,
	)
	if err != nil {
		return nil, fmt.Errorf("reading source events: %w", err)
	}
	type sourceEvent struct {
		kind      string
		payload   string
		createdAt int64
	}
	var srcEvents []sourceEvent
	for rows.Next() {
		var ev sourceEvent
		if err := rows.Scan(&ev.kind, &ev.payload, &ev.createdAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scanning source event: %w", err)
		}
		srcEvents = append(srcEvents, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterating source events: %w", err)
	}
	// Close cursor before writes because db.SetMaxOpenConns(1).
	_ = rows.Close()

	for _, ev := range srcEvents {
		res, err := tx.Exec(
			`INSERT INTO events (session_id, kind, payload, created_at) VALUES (?, ?, ?, ?)`,
			newID, ev.kind, ev.payload, ev.createdAt,
		)
		if err != nil {
			return nil, fmt.Errorf("copying event: %w", err)
		}
		eventID, err := res.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("getting copied event id: %w", err)
		}
		if _, err := tx.Exec(
			`INSERT INTO events_fts (session_id, event_id, kind, text) VALUES (?, ?, ?, ?)`,
			newID, eventID, ev.kind, extractSearchText(ev.kind, ev.payload),
		); err != nil {
			return nil, fmt.Errorf("indexing copied event: %w", err)
		}
	}

	var fileTrackerVal string
	err = tx.QueryRow(
		`SELECT value FROM metadata WHERE session_id = ? AND key = 'file_tracker'`,
		sourceID,
	).Scan(&fileTrackerVal)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("reading source file_tracker metadata: %w", err)
	}
	if err == nil {
		if _, err := tx.Exec(
			`INSERT INTO metadata (session_id, key, value) VALUES (?, 'file_tracker', ?)`,
			newID, fileTrackerVal,
		); err != nil {
			return nil, fmt.Errorf("copying file_tracker metadata: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing fork: %w", err)
	}
	return &StoredSession{
		ID:        newID,
		CWD:       cwd,
		VCSRoot:   vcsRoot,
		CreatedAt: time.Unix(now, 0),
		UpdatedAt: time.Unix(now, 0),
	}, nil
}

// AppendEvent inserts an event for sessionID and updates the session's updated_at timestamp.
func (s *Store) AppendEvent(sessionID, kind, payload string) error {
	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	res, err := tx.Exec(
		`INSERT INTO events (session_id, kind, payload, created_at) VALUES (?, ?, ?, ?)`,
		sessionID, kind, payload, now,
	)
	if err != nil {
		return fmt.Errorf("appending event: %w", err)
	}
	eventID, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("reading inserted event id: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO events_fts (session_id, event_id, kind, text) VALUES (?, ?, ?, ?)`,
		sessionID, eventID, kind, extractSearchText(kind, payload),
	); err != nil {
		return fmt.Errorf("indexing event: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE sessions SET updated_at = ? WHERE id = ?`,
		now, sessionID,
	); err != nil {
		return fmt.Errorf("updating session timestamp: %w", err)
	}
	return tx.Commit()
}

// LoadEvents returns all persisted events for sessionID in insertion order.
func (s *Store) LoadEvents(sessionID string) ([]StoredEvent, error) {
	rows, err := s.db.Query(
		`SELECT id, session_id, kind, payload, created_at FROM events WHERE session_id = ? ORDER BY id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("loading events: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []StoredEvent
	for rows.Next() {
		var ev StoredEvent
		var ts int64
		if err := rows.Scan(&ev.ID, &ev.SessionID, &ev.Kind, &ev.Payload, &ts); err != nil {
			return nil, err
		}
		ev.CreatedAt = time.Unix(ts, 0)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// Archive marks sessionID as archived so it won't be resumed automatically.
func (s *Store) Archive(sessionID string) error {
	_, err := s.db.Exec(`UPDATE sessions SET archived = 1 WHERE id = ?`, sessionID)
	return err
}

// SetMetadata upserts a key-value metadata entry for sessionID.
func (s *Store) SetMetadata(sessionID, key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO metadata (session_id, key, value) VALUES (?, ?, ?)
		 ON CONFLICT(session_id, key) DO UPDATE SET value = excluded.value`,
		sessionID, key, value,
	)
	return err
}

// GetMetadata retrieves a metadata entry for sessionID, returning "", false when absent.
func (s *Store) GetMetadata(sessionID, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRow(
		`SELECT value FROM metadata WHERE session_id = ? AND key = ?`,
		sessionID, key,
	).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}
