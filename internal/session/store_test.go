package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSessionLifecycleAndResumption(t *testing.T) {
	r := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := Open(dbPath)
	r.NoError(err)
	defer func() {
		r.NoError(store.Close())
	}()

	_, err = store.CreateSession("sess-1", "/greendale/studyroom", "/greendale")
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
	store, err := Open(filepath.Join(t.TempDir(), "sessions.db"))
	r.NoError(err)
	defer func() {
		_ = store.Close()
	}()

	_, err = store.CreateSession("old", "/tmp/proj", "")
	r.NoError(err)
	_, err = store.db.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, time.Now().Add(-2*time.Hour).Unix(), "old")
	r.NoError(err)

	found, err := store.FindResumable("/tmp/proj", "", time.Hour)
	r.NoError(err)
	r.Nil(found)
}
