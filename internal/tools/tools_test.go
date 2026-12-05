package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReadEditWriteAndSnapshots(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	target := filepath.Join(tmp, "notes.txt")
	r.NoError(os.WriteFile(target, []byte("Troy Barnes\nAbed Nadir\nAnnie Edison\n"), 0o600))

	tracker := NewFileReadTracker()
	snapshots := NewSnapshotStore(filepath.Join(tmp, "snapshots"))

	// Editing before reading must fail freshness check.
	unseen := EditFile(target, "Troy Barnes", "Dean Pelton", false, tracker, snapshots)
	r.True(unseen.IsError)
	r.Contains(unseen.Content, "not been read")

	// Read file first.
	readRes := ReadFile(target, 0, 100, tracker)
	r.False(readRes.IsError)
	r.Contains(readRes.Content, "1\tTroy Barnes")
	r.Contains(readRes.Content, "2\tAbed Nadir")

	// Edit succeeds and creates snapshot backup.
	editRes := EditFile(target, "Troy Barnes", "Troy \"Butt Soup\" Barnes", false, tracker, snapshots)
	r.False(editRes.IsError)
	r.NotNil(editRes.EditPreview)
	r.NotEmpty(editRes.EditPreview.Hunks)

	// Verify snapshot manifest + original contents.
	manifestRaw, err := os.ReadFile(filepath.Join(tmp, "snapshots", "manifest.json"))
	r.NoError(err)
	var manifest map[string]string
	r.NoError(json.Unmarshal(manifestRaw, &manifest))
	resolved := ResolveToolPath(target)
	backupName, ok := manifest[resolved]
	r.True(ok)
	backupBytes, err := os.ReadFile(filepath.Join(tmp, "snapshots", backupName))
	r.NoError(err)
	r.Equal("Troy Barnes\nAbed Nadir\nAnnie Edison\n", string(backupBytes))

	// Write new file works, existing without overwrite fails.
	newFile := filepath.Join(tmp, "study.md")
	w1 := WriteFile(newFile, "# Greendale\nLine 2\n", false, tracker, snapshots)
	r.False(w1.IsError)
	r.NotNil(w1.WritePreview)
	r.Equal(2, w1.WritePreview.TotalLines)

	w2 := WriteFile(newFile, "overwrite", false, tracker, snapshots)
	r.True(w2.IsError)
	r.Contains(w2.Content, "already exists")

	w3 := WriteFile(newFile, "overwrite\n", true, tracker, snapshots)
	r.False(w3.IsError)
}

func TestReadDirectory(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(tmp, "a.txt"), []byte("hi"), 0o600))
	r.NoError(os.Mkdir(filepath.Join(tmp, "sub"), 0o755))

	out := ReadFile(tmp, 0, 100, NewFileReadTracker())
	r.False(out.IsError)
	r.Contains(out.Content, "a.txt")
	r.Contains(out.Content, "sub/")
}

func TestExecuteShellStreamingAndTimeout(t *testing.T) {
	r := require.New(t)

	out := ExecuteShellStreaming(context.Background(), ShellCall{
		Command:     "printf 'hello stdout\\n'; printf 'hello stderr\\n' >&2",
		Shell:       "sh",
		TimeoutSecs: 5,
	}, nil)
	r.False(out.IsError)
	r.NotNil(out.ExitCode)
	r.Equal(0, *out.ExitCode)
	r.Contains(out.Content, "hello stdout")
	r.Contains(out.Content, "hello stderr")

	// Cancellation test.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	cancelled := ExecuteShellStreaming(ctx, ShellCall{
		Command:     "sleep 10",
		Shell:       "sh",
		TimeoutSecs: 30,
	}, nil)
	r.True(cancelled.IsError)
	r.Contains(cancelled.Content, "Interrupted by user")
}
