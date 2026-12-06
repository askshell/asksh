package session

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

const (
	maxShellEvents           = 2000
	defaultRecentShellEvents = 10
	maxFormattedCommandRunes = 240
	maxFormattedStderrRunes  = 160
)

// ShellEvent represents a recorded shell command execution for ambient session context.
type ShellEvent struct {
	ID          int64
	TS          time.Time
	Shell       string
	CWD         string
	VCSRoot     string
	Command     string
	ExitCode    int
	DurationMS  int64
	StderrTail  string
	ContextJSON string
}

// migrateTelemetry ensures the shell_events table and its timestamp index exist.
func migrateTelemetry(db *sql.DB) error {
	if db == nil {
		return errors.New("telemetry database is nil")
	}
	const schema = `
CREATE TABLE IF NOT EXISTS shell_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ts INTEGER NOT NULL,
	shell TEXT NOT NULL DEFAULT '',
	cwd TEXT NOT NULL DEFAULT '',
	vcs_root TEXT NOT NULL DEFAULT '',
	command TEXT NOT NULL,
	exit_code INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	stderr_tail TEXT NOT NULL DEFAULT '',
	context_json TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_shell_events_ts ON shell_events(ts DESC);
`
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("migrating shell_events schema: %w", err)
	}
	return nil
}

// RecordShellEvent inserts a shell command event and prunes shell_events to at most 2,000 newest rows.
func (s *Store) RecordShellEvent(ev ShellEvent) error {
	if s == nil || s.db == nil {
		return errors.New("session store is not open")
	}
	if err := migrateTelemetry(s.db); err != nil {
		return err
	}

	ts := ev.TS
	if ts.IsZero() {
		ts = time.Now()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("starting shell event tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.Exec(
		`INSERT INTO shell_events (ts, shell, cwd, vcs_root, command, exit_code, duration_ms, stderr_tail, context_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ts.Unix(), ev.Shell, ev.CWD, ev.VCSRoot, ev.Command, ev.ExitCode, ev.DurationMS, ev.StderrTail, ev.ContextJSON,
	); err != nil {
		return fmt.Errorf("inserting shell event: %w", err)
	}

	if _, err := tx.Exec(
		`DELETE FROM shell_events
		 WHERE id NOT IN (
			SELECT id FROM shell_events
			ORDER BY ts DESC, id DESC
			LIMIT ?
		 )`,
		maxShellEvents,
	); err != nil {
		return fmt.Errorf("pruning shell events: %w", err)
	}

	return tx.Commit()
}

// RecentShellEvents returns newest-first shell events scoped to vcsRoot (if non-empty), cwd, or all events if both are empty.
// A non-positive limit defaults to 10.
func (s *Store) RecentShellEvents(cwd, vcsRoot string, limit int) ([]ShellEvent, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if err := migrateTelemetry(s.db); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultRecentShellEvents
	}

	where, args := shellEventScope(cwd, vcsRoot)
	query := `SELECT id, ts, shell, cwd, vcs_root, command, exit_code, duration_ms, stderr_tail, context_json
		FROM shell_events`
	if where != "" {
		query += ` WHERE ` + where
	}
	query += ` ORDER BY ts DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying recent shell events: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []ShellEvent
	for rows.Next() {
		ev, err := scanShellEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning shell event: %w", err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// LastFailedShellEvent returns the newest failed shell event (exit_code != 0) scoped to vcsRoot, cwd, or global if both are empty.
// Returns nil, nil when no failed event exists.
func (s *Store) LastFailedShellEvent(cwd, vcsRoot string) (*ShellEvent, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	if err := migrateTelemetry(s.db); err != nil {
		return nil, err
	}

	where, args := shellEventScope(cwd, vcsRoot)
	query := `SELECT id, ts, shell, cwd, vcs_root, command, exit_code, duration_ms, stderr_tail, context_json
		FROM shell_events
		WHERE exit_code != 0`
	if where != "" {
		query += ` AND ` + where
	}
	query += ` ORDER BY ts DESC, id DESC LIMIT 1`

	ev, err := scanShellEvent(s.db.QueryRow(query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("querying last failed shell event: %w", err)
	}
	return &ev, nil
}

// FormatRecentShellEvents formats shell events concisely for system prompt inclusion.
func FormatRecentShellEvents(events []ShellEvent) string {
	if len(events) == 0 {
		return ""
	}
	lines := make([]string, 0, len(events))
	for _, ev := range events {
		cmd := truncateRunes(collapseSingleLine(ev.Command), maxFormattedCommandRunes)
		if cmd == "" {
			cmd = "(empty)"
		}

		var meta string
		switch {
		case ev.DurationMS > 0:
			meta = fmt.Sprintf("exit %d, %s", ev.ExitCode, formatDurationMS(ev.DurationMS))
		default:
			meta = fmt.Sprintf("exit %d", ev.ExitCode)
		}

		line := fmt.Sprintf("- `%s` (%s)", cmd, meta)
		if ev.ExitCode != 0 {
			if stderr := truncateRunes(collapseSingleLine(ev.StderrTail), maxFormattedStderrRunes); stderr != "" {
				line += " | stderr: " + stderr
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// FormatFixPrompt builds a diagnosis and fix prompt for a failed shell event.
func FormatFixPrompt(ev ShellEvent, extra string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Diagnose and fix this failed shell command (exit code %d):\n\nCommand: `%s`", ev.ExitCode, ev.Command)
	if ev.CWD != "" {
		fmt.Fprintf(&b, "\nDirectory: %s", ev.CWD)
	}
	if stderr := strings.TrimSpace(ev.StderrTail); stderr != "" {
		fmt.Fprintf(&b, "\nStderr:\n%s", stderr)
	}
	if extra = strings.TrimSpace(extra); extra != "" {
		fmt.Fprintf(&b, "\nAdditional context: %s", extra)
	}
	b.WriteString("\n\nExplain briefly what went wrong and suggest the corrected command using `suggest_command`.")
	return b.String()
}

func shellEventScope(cwd, vcsRoot string) (string, []any) {
	switch {
	case vcsRoot != "":
		return "vcs_root = ?", []any{vcsRoot}
	case cwd != "":
		return "cwd = ?", []any{cwd}
	default:
		return "", nil
	}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanShellEvent(s rowScanner) (ShellEvent, error) {
	var (
		ev ShellEvent
		ts int64
	)
	if err := s.Scan(
		&ev.ID,
		&ts,
		&ev.Shell,
		&ev.CWD,
		&ev.VCSRoot,
		&ev.Command,
		&ev.ExitCode,
		&ev.DurationMS,
		&ev.StderrTail,
		&ev.ContextJSON,
	); err != nil {
		return ShellEvent{}, err
	}
	ev.TS = time.Unix(ts, 0)
	return ev, nil
}

func collapseSingleLine(s string) string {
	fields := strings.FieldsFunc(s, unicode.IsSpace)
	return strings.Join(fields, " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func formatDurationMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}
