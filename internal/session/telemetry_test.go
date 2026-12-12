package session

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecordAndRecentShellEvents(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStoreAt(t, path)

	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	events := []ShellEvent{
		{
			TS:          base.Add(1 * time.Second),
			Shell:       "zsh",
			CWD:         "/greendale/studyroom",
			VCSRoot:     "/greendale",
			Command:     "git status",
			ExitCode:    0,
			DurationMS:  15,
			ContextJSON: `{"vcs_kind":"git","vcs_branch":"troy/air-vents"}`,
		},
		{
			TS:         base.Add(2 * time.Second),
			Shell:      "zsh",
			CWD:        "/greendale/cafeteria",
			VCSRoot:    "/greendale",
			Command:    "go test ./...",
			ExitCode:   1,
			DurationMS: 420,
			StderrTail: "FAIL\tgithub.com/rselbach/asksh/internal/studyroom",
		},
		{
			TS:         base.Add(3 * time.Second),
			Shell:      "bash",
			CWD:        "/greendale/blanket-fort",
			VCSRoot:    "",
			Command:    "ls -la",
			ExitCode:   0,
			DurationMS: 8,
		},
		{
			TS:         base.Add(4 * time.Second),
			Shell:      "fish",
			CWD:        "/city-college/dean-office",
			VCSRoot:    "/city-college",
			Command:    "make deploy",
			ExitCode:   2,
			DurationMS: 900,
			StderrTail: "permission denied",
		},
	}

	for _, ev := range events {
		r.NoError(RecordShellEvent(path, ev))
	}

	tests := map[string]struct {
		cwd      string
		vcsRoot  string
		limit    int
		wantCmds []string
	}{
		"scoped to vcsRoot returns all repo subdirs newest first": {
			cwd:      "/greendale/studyroom",
			vcsRoot:  "/greendale",
			limit:    10,
			wantCmds: []string{"go test ./...", "git status"},
		},
		"scoped to cwd when vcsRoot is empty": {
			cwd:      "/greendale/blanket-fort",
			vcsRoot:  "",
			limit:    10,
			wantCmds: []string{"ls -la"},
		},
		"global when both cwd and vcsRoot are empty": {
			cwd:      "",
			vcsRoot:  "",
			limit:    10,
			wantCmds: []string{"make deploy", "ls -la", "go test ./...", "git status"},
		},
		"limit caps result count": {
			cwd:      "",
			vcsRoot:  "",
			limit:    2,
			wantCmds: []string{"make deploy", "ls -la"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := store.RecentShellEvents(tc.cwd, tc.vcsRoot, tc.limit)
			r.NoError(err)
			r.Len(got, len(tc.wantCmds))
			for i, wantCmd := range tc.wantCmds {
				r.Equal(wantCmd, got[i].Command)
			}
		})
	}
}

func TestRecentShellEventsDefaultLimitAndSameSecondOrder(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStoreAt(t, path)

	ts := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	for i := 1; i <= 12; i++ {
		r.NoError(RecordShellEvent(path, ShellEvent{
			TS:      ts,
			Shell:   "zsh",
			CWD:     "/greendale/studyroom",
			VCSRoot: "/greendale",
			Command: fmt.Sprintf("echo troy-%02d", i),
		}))
	}

	got, err := store.RecentShellEvents("/greendale/studyroom", "/greendale", 0)
	r.NoError(err)
	r.Len(got, 10)
	r.Equal("echo troy-12", got[0].Command)
	r.Equal("echo troy-03", got[9].Command)
}

func TestRecordShellEventPrunesToMaxRows(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStoreAt(t, path)

	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	tx, err := store.db.Begin()
	r.NoError(err)
	stmt, err := tx.Prepare(`INSERT INTO shell_events (ts, shell, cwd, vcs_root, command, exit_code) VALUES (?, 'zsh', '/greendale', '/greendale', ?, 0)`)
	r.NoError(err)
	for i := 1; i <= maxShellEvents; i++ {
		_, err := stmt.Exec(base.Add(time.Duration(i)*time.Second).Unix(), fmt.Sprintf("cmd-%04d", i))
		r.NoError(err)
	}
	r.NoError(stmt.Close())
	r.NoError(tx.Commit())

	for i := maxShellEvents + 1; i <= maxShellEvents+5; i++ {
		r.NoError(RecordShellEvent(path, ShellEvent{
			TS:      base.Add(time.Duration(i) * time.Second),
			Shell:   "zsh",
			CWD:     "/greendale",
			VCSRoot: "/greendale",
			Command: fmt.Sprintf("cmd-%04d", i),
		}))
	}

	var count int
	r.NoError(store.db.QueryRow(`SELECT COUNT(*) FROM shell_events`).Scan(&count))
	r.Equal(maxShellEvents, count)

	recent, err := store.RecentShellEvents("", "/greendale", 3)
	r.NoError(err)
	r.Equal("cmd-2005", recent[0].Command)
	r.Equal("cmd-2004", recent[1].Command)
	r.Equal("cmd-2003", recent[2].Command)

	var oldest string
	r.NoError(store.db.QueryRow(`SELECT command FROM shell_events ORDER BY ts ASC, id ASC LIMIT 1`).Scan(&oldest))
	r.Equal("cmd-0006", oldest)
}

func TestLastFailedShellEvent(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStoreAt(t, path)

	// Empty table returns nil, nil.
	empty, err := store.LastFailedShellEvent("/greendale/studyroom", "/greendale")
	r.NoError(err)
	r.Nil(empty)

	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	r.NoError(RecordShellEvent(path, ShellEvent{
		TS:         base.Add(1 * time.Second),
		Shell:      "zsh",
		CWD:        "/greendale/studyroom",
		VCSRoot:    "/greendale",
		Command:    "abed-build --strict",
		ExitCode:   1,
		DurationMS: 310,
		StderrTail: "undefined: InspectorSpacetime",
	}))
	r.NoError(RecordShellEvent(path, ShellEvent{
		TS:       base.Add(2 * time.Second),
		Shell:    "zsh",
		CWD:      "/greendale/studyroom",
		VCSRoot:  "/greendale",
		Command:  "git status",
		ExitCode: 0,
	}))
	r.NoError(RecordShellEvent(path, ShellEvent{
		TS:         base.Add(3 * time.Second),
		Shell:      "bash",
		CWD:        "/greendale/library",
		VCSRoot:    "",
		Command:    "curl https://greendale.invalid",
		ExitCode:   6,
		StderrTail: "could not resolve host",
	}))

	tests := map[string]struct {
		cwd     string
		vcsRoot string
		wantNil bool
		wantCmd string
		wantErr int
	}{
		"vcsRoot skips newer exit 0 and finds newest failure in repo": {
			cwd:     "/greendale/cafeteria",
			vcsRoot: "/greendale",
			wantCmd: "abed-build --strict",
			wantErr: 1,
		},
		"cwd scope finds failure without vcsRoot": {
			cwd:     "/greendale/library",
			vcsRoot: "",
			wantCmd: "curl https://greendale.invalid",
			wantErr: 6,
		},
		"global scope finds newest failure overall": {
			cwd:     "",
			vcsRoot: "",
			wantCmd: "curl https://greendale.invalid",
			wantErr: 6,
		},
		"unmatched scope returns nil": {
			cwd:     "/greendale/pillow-town",
			vcsRoot: "/greendale/pillow-town",
			wantNil: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := store.LastFailedShellEvent(tc.cwd, tc.vcsRoot)
			r.NoError(err)
			if tc.wantNil {
				r.Nil(got)
				return
			}
			r.NotNil(got)
			r.Equal(tc.wantCmd, got.Command)
			r.Equal(tc.wantErr, got.ExitCode)
		})
	}
}

func TestFormatRecentShellEvents(t *testing.T) {
	tests := map[string]struct {
		events []ShellEvent
		want   []string
		empty  bool
	}{
		"empty slice returns empty string": {
			events: nil,
			empty:  true,
		},
		"formats exit code duration and failure stderr concisely": {
			events: []ShellEvent{
				{
					Command:    "git   status\n--short",
					ExitCode:   0,
					DurationMS: 42,
				},
				{
					Command:    "go test ./internal/studyroom",
					ExitCode:   1,
					DurationMS: 1500,
					StderrTail: "line1\n  line2 failed",
				},
				{
					Command:    "echo " + strings.Repeat("troy", 80),
					ExitCode:   0,
					DurationMS: 0,
				},
			},
			want: []string{
				"- `git status --short` (exit 0, 42ms)",
				"- `go test ./internal/studyroom` (exit 1, 1.5s) | stderr: line1 line2 failed",
				"...` (exit 0)",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got := FormatRecentShellEvents(tc.events)
			if tc.empty {
				r.Empty(got)
				return
			}
			for _, sub := range tc.want {
				r.Contains(got, sub)
			}
		})
	}
}

func TestTelemetryNilStoreGuardsAndMigration(t *testing.T) {
	r := require.New(t)

	var nilStore *Store
	evList, err := nilStore.RecentShellEvents("/greendale", "", 5)
	r.NoError(err)
	r.Nil(evList)

	failed, err := nilStore.LastFailedShellEvent("/greendale", "")
	r.NoError(err)
	r.Nil(failed)

	// Verify Open() eagerly creates shell_events via migrate(db).
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStoreAt(t, path)

	var tableName string
	r.NoError(store.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='shell_events'`).Scan(&tableName))
	r.Equal("shell_events", tableName)

	got, err := store.RecentShellEvents("", "", 5)
	r.NoError(err)
	r.Empty(got)

	r.NoError(RecordShellEvent(path, ShellEvent{
		CWD:      "/greendale",
		Command:  "true",
		ExitCode: 0,
	}))
	got, err = store.RecentShellEvents("/greendale", "", 5)
	r.NoError(err)
	r.Len(got, 1)
	r.False(got[0].TS.IsZero())
}

func TestConcurrentShellRecording(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	const writers = 12
	start := make(chan struct{})
	results := make(chan error, writers)
	for i := range writers {
		go func() {
			<-start
			results <- RecordShellEvent(path, ShellEvent{Command: fmt.Sprintf("echo Greendale %d", i)})
		}()
	}
	close(start)
	for range writers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	store := openTestStoreAt(t, path)
	events, err := store.RecentShellEvents("", "", writers)
	r.NoError(err)
	r.Len(events, writers)
}
