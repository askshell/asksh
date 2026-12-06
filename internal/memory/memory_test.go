package memory

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadAndPrecedence(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "global", "memory.toml")
	projectPath := filepath.Join(tmp, "project", ".asksh", "memory.toml")

	// Missing files load cleanly as an empty store.
	emptyStore, err := Load(projectPath, globalPath)
	r.NoError(err)
	r.Empty(emptyStore.List())
	_, ok := emptyStore.Get("study_room")
	r.False(ok)

	r.NoError(os.MkdirAll(filepath.Dir(globalPath), 0o755))
	r.NoError(os.WriteFile(globalPath, []byte(`
[entries]
  [entries.campus]
    value = "Greendale Community College"
    updated_at = 2026-12-01T10:00:00Z
  [entries.mascot]
    value = "Human Being"
    updated_at = 2026-12-01T10:05:00Z
`), 0o600))

	r.NoError(os.MkdirAll(filepath.Dir(projectPath), 0o755))
	r.NoError(os.WriteFile(projectPath, []byte(`
[entries]
  [entries.mascot]
    value = "Troy and Abed"
    updated_at = 2026-12-02T12:00:00Z
  [entries.study_room]
    value = "Table F"
    updated_at = 2026-12-02T12:05:00Z
`), 0o600))

	store, err := Load(projectPath, globalPath)
	r.NoError(err)

	entries := store.List()
	r.Len(entries, 3)
	r.Equal("campus", entries[0].Key)
	r.Equal(ScopeGlobal, entries[0].Scope)
	r.Equal("mascot", entries[1].Key)
	r.Equal("Troy and Abed", entries[1].Value)
	r.Equal(ScopeProject, entries[1].Scope)
	r.Equal("study_room", entries[2].Key)
	r.Equal(ScopeProject, entries[2].Scope)

	got, ok := store.Get("mascot")
	r.True(ok)
	r.Equal("Troy and Abed", got.Value)
	r.Equal(ScopeProject, got.Scope)
	r.Equal(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), got.UpdatedAt)

	// Invalid TOML returns an error.
	badPath := filepath.Join(tmp, "bad.toml")
	r.NoError(os.WriteFile(badPath, []byte("not = [valid toml"), 0o600))
	_, err = Load(badPath, "")
	r.Error(err)

	// Nil store safety.
	var nilStore *Store
	r.Nil(nilStore.List())
	_, ok = nilStore.Get("campus")
	r.False(ok)
	r.Equal("", nilStore.FormatForPrompt(100))
}

func TestSetAndDeletePersistence(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "global", "memory.toml")
	projectPath := filepath.Join(tmp, "repo", ".asksh", "memory.toml")

	store, err := Load(projectPath, globalPath)
	r.NoError(err)

	r.NoError(store.Set(globalPath, "editor", "nvim"))
	r.NoError(store.Set(globalPath, "dean", "Pelton"))
	r.NoError(store.Set(projectPath, "dean", "Craig Pelton"))
	r.NoError(store.Set(projectPath, "test.cmd", "CGO_ENABLED=0 go test ./..."))

	// Ensure no leftover temp files remain.
	dirEntries, err := os.ReadDir(filepath.Dir(projectPath))
	r.NoError(err)
	r.Len(dirEntries, 1)
	r.Equal("memory.toml", dirEntries[0].Name())

	e, ok := store.Get("dean")
	r.True(ok)
	r.Equal("Craig Pelton", e.Value)
	r.Equal(ScopeProject, e.Scope)
	r.False(e.UpdatedAt.IsZero())

	// Reload from disk to verify inspectable TOML persistence.
	reloaded, err := Load(projectPath, globalPath)
	r.NoError(err)
	e2, ok := reloaded.Get("test.cmd")
	r.True(ok)
	r.Equal("CGO_ENABLED=0 go test ./...", e2.Value)

	// Deleting project override restores visibility of global entry.
	deleted, err := reloaded.Delete(projectPath, "dean")
	r.NoError(err)
	r.True(deleted)

	e3, ok := reloaded.Get("dean")
	r.True(ok)
	r.Equal("Pelton", e3.Value)
	r.Equal(ScopeGlobal, e3.Scope)

	// Deleting missing key or file returns false, nil.
	deleted, err = reloaded.Delete(projectPath, "missing")
	r.NoError(err)
	r.False(deleted)

	deleted, err = reloaded.Delete(filepath.Join(tmp, "nope.toml"), "dean")
	r.NoError(err)
	r.False(deleted)

	// Validation errors.
	r.Error(reloaded.Set("", "k", "v"))
	r.Error(reloaded.Set(projectPath, "   ", "v"))
	_, err = reloaded.Delete("", "k")
	r.Error(err)
	_, err = reloaded.Delete(projectPath, " ")
	r.Error(err)
}

func TestFormatForPrompt(t *testing.T) {
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "global.toml")
	projectPath := filepath.Join(tmp, "repo", ".asksh", "memory.toml")

	store, err := Load(projectPath, globalPath)
	require.New(t).NoError(err)

	require.New(t).Equal("", store.FormatForPrompt(100))

	require.New(t).NoError(store.Set(projectPath, "alpha", "first\nline"))
	require.New(t).NoError(store.Set(projectPath, "beta", "second value at Greendale"))
	require.New(t).NoError(store.Set(globalPath, "gamma", "third value"))

	tests := map[string]struct {
		maxChars   int
		wantSubstr []string
		wantExact  bool
	}{
		"default_budget": {
			maxChars:   0,
			wantSubstr: []string{"Procedural memory:", "- [project] alpha: first\\nline", "- [project] beta: second value at Greendale", "- [global] gamma: third value"},
		},
		"truncated_with_remainder": {
			maxChars:   78,
			wantSubstr: []string{"Procedural memory:", "- [project] alpha: first\\nline", "+2 more"},
		},
		"tiny_budget_clips_cleanly": {
			maxChars:   10,
			wantSubstr: []string{"Procedu…"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got := store.FormatForPrompt(tc.maxChars)
			if tc.maxChars > 0 {
				r.LessOrEqual(len(got), tc.maxChars)
			}
			for _, sub := range tc.wantSubstr {
				r.Contains(got, sub)
			}
		})
	}
}

func TestStoreConcurrentAccess(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	projectPath := filepath.Join(tmp, ".asksh", "memory.toml")

	store, err := Load(projectPath, "")
	r.NoError(err)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := "member_" + string(rune('a'+idx))
			r.NoError(store.Set(projectPath, key, "Greendale"))
			_ = store.List()
			_, _ = store.Get(key)
			_ = store.FormatForPrompt(200)
		}(i)
	}
	wg.Wait()
	r.Len(store.List(), 8)

	reloaded, err := Load(projectPath, "")
	r.NoError(err)
	r.Len(reloaded.List(), 8)
}
