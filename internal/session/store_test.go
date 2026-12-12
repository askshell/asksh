package session

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	return openTestStoreAt(t, filepath.Join(t.TempDir(), "sessions.db"))
}

func openTestStoreAt(t *testing.T, path string) *Store {
	t.Helper()
	r := require.New(t)
	store, err := Open(path)
	r.NoError(err)
	t.Cleanup(func() {
		r.NoError(store.Close())
	})
	return store
}

func TestSessionLifecycleAndResumption(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("sess-1", "/greendale/studyroom", "/greendale")
	r.NoError(err)
	r.NoError(store.AppendEvent("sess-1", "user", `{"content":"find Troy"}`))
	r.NoError(store.AppendEvent("sess-1", "text", `{"content":"Check the air vents."}`))
	r.NoError(store.SetMetadata("sess-1", "file_tracker", `{"a":"b"}`))

	// Subdirectory inside same VCS root resumes sess-1.
	found, err := store.FindResumable("/greendale/cafeteria", "/greendale", time.Hour)
	r.NoError(err)
	r.NotNil(found)
	r.Equal("sess-1", found.ID)

	// Zero window disables resume.
	none, err := store.FindResumable("/greendale/cafeteria", "/greendale", 0)
	r.NoError(err)
	r.Nil(none)

	events, err := store.LoadEvents("sess-1")
	r.NoError(err)
	r.Len(events, 2)
	r.Equal("user", events[0].Kind)

	metaVal, ok, err := store.GetMetadata("sess-1", "file_tracker")
	r.NoError(err)
	r.True(ok)
	r.Equal(`{"a":"b"}`, metaVal)

	// Archiving prevents future resumption.
	r.NoError(store.Archive("sess-1"))
	afterArchive, err := store.FindResumable("/greendale/studyroom", "/greendale", time.Hour)
	r.NoError(err)
	r.Nil(afterArchive)
}

func TestExpiredSessionWindow(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("old", "/tmp/proj", "")
	r.NoError(err)
	_, err = store.db.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, time.Now().Add(-2*time.Hour).Unix(), "old")
	r.NoError(err)

	found, err := store.FindResumable("/tmp/proj", "", time.Hour)
	r.NoError(err)
	r.Nil(found)
}

func TestGetSession(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("study-room-f", "/greendale/studyroom", "/greendale")
	r.NoError(err)

	tests := map[string]struct {
		id      string
		wantNil bool
		wantCWD string
	}{
		"existing session": {
			id:      "study-room-f",
			wantCWD: "/greendale/studyroom",
		},
		"missing session": {
			id:      "blanket-fort",
			wantNil: true,
		},
		"empty id": {
			id:      "",
			wantNil: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := store.GetSession(tc.id)
			r.NoError(err)
			if tc.wantNil {
				r.Nil(got)
				return
			}
			r.NotNil(got)
			r.Equal(tc.id, got.ID)
			r.Equal(tc.wantCWD, got.CWD)
			r.Equal("/greendale", got.VCSRoot)
			r.False(got.Archived)
		})
	}
}

func TestListSessions(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("troy-session", "/greendale/ac-repair", "/greendale")
	r.NoError(err)
	r.NoError(store.AppendEvent("troy-session", "system_context", `{"content":"Earlier context from Dean Pelton."}`))
	r.NoError(store.AppendEvent("troy-session", "user", `{"content":"  Help Troy   fix the\nair conditioner  "}`))
	r.NoError(store.AppendEvent("troy-session", "text", `{"content":"Check the coolant pressure."}`))

	_, err = store.CreateSession("abed-session", "/greendale/dreamatorium", "/greendale")
	r.NoError(err)
	longMsg := strings.Repeat("Inspector Spacetime ", 10)
	r.NoError(store.AppendEvent("abed-session", "user", `{"content":"`+longMsg+`"}`))

	_, err = store.CreateSession("chang-archived", "/greendale/vents", "/greendale")
	r.NoError(err)
	r.NoError(store.Archive("chang-archived"))

	// Make timestamps deterministic so ordering by updated_at DESC is unambiguous.
	now := time.Now().Unix()
	_, err = store.db.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, now-30, "troy-session")
	r.NoError(err)
	_, err = store.db.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, now-20, "abed-session")
	r.NoError(err)
	_, err = store.db.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, now-10, "chang-archived")
	r.NoError(err)

	tests := map[string]struct {
		limit           int
		includeArchived bool
		wantIDs         []string
	}{
		"active only unlimited": {
			limit:           0,
			includeArchived: false,
			wantIDs:         []string{"abed-session", "troy-session"},
		},
		"active only limited": {
			limit:           1,
			includeArchived: false,
			wantIDs:         []string{"abed-session"},
		},
		"include archived": {
			limit:           10,
			includeArchived: true,
			wantIDs:         []string{"chang-archived", "abed-session", "troy-session"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := store.ListSessions(tc.limit, tc.includeArchived)
			r.NoError(err)
			var gotIDs []string
			for _, sum := range got {
				gotIDs = append(gotIDs, sum.ID)
			}
			r.Equal(tc.wantIDs, gotIDs)
		})
	}

	all, err := store.ListSessions(0, true)
	r.NoError(err)
	byID := make(map[string]SessionSummary, len(all))
	for _, s := range all {
		byID[s.ID] = s
	}

	r.Equal("Help Troy fix the air conditioner", byID["troy-session"].Preview)
	r.Equal(3, byID["troy-session"].EventCount)
	r.False(byID["troy-session"].Archived)

	r.True(strings.HasSuffix(byID["abed-session"].Preview, "..."))
	r.LessOrEqual(len([]rune(byID["abed-session"].Preview)), maxPreviewRunes)
	r.Equal(1, byID["abed-session"].EventCount)

	r.Equal("", byID["chang-archived"].Preview)
	r.Equal(0, byID["chang-archived"].EventCount)
	r.True(byID["chang-archived"].Archived)
}

func TestSearchAndQueryEscaping(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("annie-notes", "/greendale/library", "/greendale")
	r.NoError(err)
	r.NoError(store.AppendEvent("annie-notes", "user", `{"content":"Check if err != nil in studyroom:go"}`))
	r.NoError(store.AppendEvent("annie-notes", "tool_call", `{"kind":"tool_call","tool_name":"execute_shell_command","tool_args":"{\"command\":\"git reset --hard && echo troy\"}"}`))
	r.NoError(store.AppendEvent("annie-notes", "skill", `{"kind":"skill","skill_name":"paintball-tactics","skill_args":"library","content":"Coordinate with Jeff Winger"}`))
	r.NoError(store.AppendEvent("annie-notes", "out_of_band", `{"kind":"out_of_band","command":"curl https://greendale.edu/schedule"}`))

	tests := map[string]struct {
		query      string
		limit      int
		wantMin    int
		wantMax    int
		wantKind   string
		wantSubstr string
	}{
		"empty query": {
			query:   "   ",
			limit:   10,
			wantMin: 0,
			wantMax: 0,
		},
		"user content words": {
			query:      "studyroom",
			limit:      10,
			wantMin:    1,
			wantMax:    1,
			wantKind:   "user",
			wantSubstr: "studyroom",
		},
		"tool args nested command": {
			query:      "troy",
			limit:      10,
			wantMin:    1,
			wantMax:    1,
			wantKind:   "tool_call",
			wantSubstr: "troy",
		},
		"skill name and content": {
			query:      "paintball-tactics",
			limit:      10,
			wantMin:    1,
			wantMax:    1,
			wantKind:   "skill",
			wantSubstr: "paintball-tactics",
		},
		"event command field": {
			query:      "greendale.edu/schedule",
			limit:      10,
			wantMin:    1,
			wantMax:    1,
			wantKind:   "out_of_band",
			wantSubstr: "greendale.edu",
		},
		"colon does not fail as fts column": {
			query:    "studyroom:go",
			limit:    10,
			wantMin:  1,
			wantMax:  1,
			wantKind: "user",
		},
		"dashes and operators": {
			query:    "git reset --hard",
			limit:    10,
			wantMin:  1,
			wantMax:  1,
			wantKind: "tool_call",
		},
		"mixed punctuation and comparison": {
			query:    "err != nil",
			limit:    10,
			wantMin:  1,
			wantMax:  1,
			wantKind: "user",
		},
		"pure punctuation fallback": {
			query:      "!=",
			limit:      10,
			wantMin:    1,
			wantMax:    1,
			wantKind:   "user",
			wantSubstr: "!=",
		},
		"unmatched quotes and parens": {
			query:   `"Jeff (Winger`,
			limit:   10,
			wantMin: 1,
			wantMax: 1,
		},
		"boolean keyword literal": {
			query:   "NOT",
			limit:   10,
			wantMin: 0,
			wantMax: 0,
		},
		"default limit when non-positive": {
			query:   "Jeff",
			limit:   0,
			wantMin: 1,
			wantMax: 1,
		},
		"no match": {
			query:   "Pierce Hawthorne",
			limit:   10,
			wantMin: 0,
			wantMax: 0,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			hits, err := store.Search(tc.query, tc.limit)
			r.NoError(err)
			r.GreaterOrEqual(len(hits), tc.wantMin)
			r.LessOrEqual(len(hits), tc.wantMax)
			if len(hits) == 0 {
				return
			}
			r.Equal("annie-notes", hits[0].SessionID)
			r.Equal("/greendale/library", hits[0].CWD)
			r.NotZero(hits[0].EventID)
			r.False(hits[0].CreatedAt.IsZero())
			if tc.wantKind != "" {
				r.Equal(tc.wantKind, hits[0].Kind)
			}
			if tc.wantSubstr != "" {
				r.Contains(hits[0].Snippet, tc.wantSubstr)
			}
		})
	}
}

func TestSearchLimit(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("s1", "/greendale", "")
	r.NoError(err)
	r.NoError(store.AppendEvent("s1", "user", `{"content":"pop pop magnitude one"}`))
	r.NoError(store.AppendEvent("s1", "text", `{"content":"pop pop magnitude two"}`))
	r.NoError(store.AppendEvent("s1", "text", `{"content":"pop pop magnitude three"}`))

	hits, err := store.Search("magnitude", 2)
	r.NoError(err)
	r.Len(hits, 2)
}

func TestMigrateBackfillsExistingEvents(t *testing.T) {
	r := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Simulate a legacy DB created before events_fts existed.
	rawDB, err := sql.Open("sqlite", dbPath)
	r.NoError(err)
	_, err = rawDB.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			cwd TEXT NOT NULL,
			vcs_root TEXT NOT NULL DEFAULT '',
			archived INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		CREATE TABLE events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			payload TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);
		CREATE TABLE metadata (
			session_id TEXT NOT NULL,
			key TEXT NOT NULL,
			value TEXT NOT NULL,
			PRIMARY KEY (session_id, key)
		);
		INSERT INTO sessions (id, cwd, vcs_root, archived, created_at, updated_at)
		VALUES ('legacy-1', '/greendale/cafeteria', '/greendale', 0, 1700000000, 1700000000);
		INSERT INTO events (session_id, kind, payload, created_at)
		VALUES ('legacy-1', 'user', '{"content":"Find Señor Chang in the vents"}', 1700000001);
	`)
	r.NoError(err)
	r.NoError(rawDB.Close())

	store, err := Open(dbPath)
	r.NoError(err)
	hits, err := store.Search("vents", 10)
	r.NoError(err)
	r.Len(hits, 1)
	r.Equal("legacy-1", hits[0].SessionID)
	r.NoError(store.Close())

	// Reopening must be idempotent and not duplicate FTS rows.
	store2, err := Open(dbPath)
	r.NoError(err)
	defer func() {
		r.NoError(store2.Close())
	}()

	var count int
	r.NoError(store2.db.QueryRow(`SELECT COUNT(*) FROM events_fts`).Scan(&count))
	r.Equal(1, count)
}

func TestForkSession(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("src-greendale", "/greendale/studyroom", "/greendale")
	r.NoError(err)
	r.NoError(store.AppendEvent("src-greendale", "user", `{"content":"Organize the pillow fort"}`))
	r.NoError(store.AppendEvent("src-greendale", "text", `{"content":"Use structural blankets."}`))
	r.NoError(store.SetMetadata("src-greendale", "file_tracker", `{"/greendale/blueprint.md":1}`))
	r.NoError(store.Archive("src-greendale"))

	forked, err := store.ForkSession("src-greendale", "fork-blanket-fort", "/greendale/hallway", "/greendale")
	r.NoError(err)
	r.NotNil(forked)
	r.Equal("fork-blanket-fort", forked.ID)
	r.Equal("/greendale/hallway", forked.CWD)
	r.Equal("/greendale", forked.VCSRoot)
	r.False(forked.Archived)

	srcEvents, err := store.LoadEvents("src-greendale")
	r.NoError(err)
	forkEvents, err := store.LoadEvents("fork-blanket-fort")
	r.NoError(err)
	r.Len(forkEvents, len(srcEvents))
	r.Equal(srcEvents[0].Kind, forkEvents[0].Kind)
	r.Equal(srcEvents[0].Payload, forkEvents[0].Payload)
	r.Equal(srcEvents[1].Payload, forkEvents[1].Payload)

	ft, ok, err := store.GetMetadata("fork-blanket-fort", "file_tracker")
	r.NoError(err)
	r.True(ok)
	r.Equal(`{"/greendale/blueprint.md":1}`, ft)

	// Forked events must be searchable under both session IDs.
	hits, err := store.Search("blankets", 10)
	r.NoError(err)
	r.Len(hits, 2)

	// Appending to fork must not mutate source.
	r.NoError(store.AppendEvent("fork-blanket-fort", "user", `{"content":"New timeline event"}`))
	srcAfter, err := store.LoadEvents("src-greendale")
	r.NoError(err)
	r.Len(srcAfter, 2)

	// Forking session without file_tracker succeeds cleanly.
	_, err = store.CreateSession("no-meta", "/greendale", "")
	r.NoError(err)
	forkNoMeta, err := store.ForkSession("no-meta", "no-meta-fork", "/greendale", "")
	r.NoError(err)
	r.NotNil(forkNoMeta)
	_, ok, err = store.GetMetadata("no-meta-fork", "file_tracker")
	r.NoError(err)
	r.False(ok)

	// Error cases.
	_, err = store.ForkSession("does-not-exist", "new-id", "/greendale", "")
	r.Error(err)
	_, err = store.ForkSession("src-greendale", "fork-blanket-fort", "/greendale", "")
	r.Error(err)
}

func TestExportMarkdownAndShellScript(t *testing.T) {
	r := require.New(t)
	store := openTestStore(t)

	_, err := store.CreateSession("export-sess", "/greendale/studyroom", "/greendale")
	r.NoError(err)
	r.NoError(store.AppendEvent("export-sess", "user", `{"kind":"user","content":"Find all episodes with paintball"}`))
	r.NoError(store.AppendEvent("export-sess", "text", `{"kind":"text","content":"Let me inspect the episode list."}`))
	r.NoError(store.AppendEvent("export-sess", "tool_call", `{"kind":"tool_call","tool_id":"t1","tool_name":"read_file","tool_args":"{\"file_path\":\"episodes.txt\"}"}`))
	r.NoError(store.AppendEvent("export-sess", "tool_result", `{"kind":"tool_result","tool_id":"t1","tool_name":"read_file","content":"Modern Warfare\nA Fistful of Paintballs"}`))
	r.NoError(store.AppendEvent("export-sess", "tool_call", `{"kind":"tool_call","tool_id":"t2","tool_name":"execute_shell_command","tool_args":"{\"command\":\"grep -i paintball episodes.txt\",\"dir\":\"/greendale/studyroom\"}"}`))
	r.NoError(store.AppendEvent("export-sess", "tool_call", `{"kind":"tool_call","tool_id":"t3","tool_name":"suggest_command","tool_args":"{\"command\":\"wc -l episodes.txt\",\"description\":\"Count episodes\",\"danger\":\"low\"}"}`))

	md, err := store.ExportMarkdown("export-sess")
	r.NoError(err)
	r.Contains(md, "# Session export-sess")
	r.Contains(md, "/greendale/studyroom")
	r.Contains(md, "## User")
	r.Contains(md, "Find all episodes with paintball")
	r.Contains(md, "## Assistant")
	r.Contains(md, "### Tool Call: `read_file`")
	r.Contains(md, "### Tool Result: `read_file`")
	r.Contains(md, "### Suggested Command")
	r.Contains(md, "```bash\nwc -l episodes.txt\n```")

	script, err := store.ExportShellScript("export-sess")
	r.NoError(err)
	r.True(strings.HasPrefix(script, "#!/usr/bin/env bash\n"))
	r.Contains(script, "# Session: export-sess")
	r.Contains(script, "grep -i paintball episodes.txt")
	r.Contains(script, "wc -l episodes.txt")
	r.NotContains(script, "episodes.txt\"}")

	// Empty session export.
	_, err = store.CreateSession("empty-sess", "/greendale/quad", "")
	r.NoError(err)
	emptyMD, err := store.ExportMarkdown("empty-sess")
	r.NoError(err)
	r.Contains(emptyMD, "_No events recorded._")
	emptyScript, err := store.ExportShellScript("empty-sess")
	r.NoError(err)
	r.True(strings.HasPrefix(emptyScript, "#!/usr/bin/env bash\n"))
	r.Contains(emptyScript, "No commands found in session")

	// Missing session errors.
	_, err = store.ExportMarkdown("missing-sess")
	r.Error(err)
	_, err = store.ExportShellScript("missing-sess")
	r.Error(err)
}
