package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSnapshotStoreListAndBackwardCompat(t *testing.T) {
	r := require.New(t)

	var nilStore *SnapshotStore
	entries, err := nilStore.List()
	r.NoError(err)
	r.Nil(entries)

	tmp := t.TempDir()
	snapDir := filepath.Join(tmp, "snapshots", "sess_greendale")
	store := NewSnapshotStore(snapDir)

	// Empty store before any backups.
	entries, err = store.List()
	r.NoError(err)
	r.Nil(entries)

	fileB := ResolveToolPath(filepath.Join(tmp, "britta.txt"))
	fileA := ResolveToolPath(filepath.Join(tmp, "abed.txt"))
	fileC := ResolveToolPath(filepath.Join(tmp, "chang.txt"))

	r.NoError(os.WriteFile(fileA, []byte("Cool. Cool cool cool.\n"), 0o600))
	r.NoError(os.WriteFile(fileB, []byte("Britta Perry\n"), 0o600))
	r.NoError(os.WriteFile(fileC, []byte("Senor Chang\n"), 0o600))

	r.NoError(store.Backup(fileB))
	r.NoError(store.Backup(fileA))
	r.NoError(store.Backup(fileC))

	// Verify manifest.json remains map[string]string.
	manifestRaw, err := os.ReadFile(filepath.Join(snapDir, "manifest.json"))
	r.NoError(err)
	var manifest map[string]string
	r.NoError(json.Unmarshal(manifestRaw, &manifest))
	r.Len(manifest, 3)

	// Modify fileB, delete fileC, leave fileA untouched.
	r.NoError(os.WriteFile(fileB, []byte("Britta lived in New York.\n"), 0o600))
	r.NoError(os.Remove(fileC))

	entries, err = store.List()
	r.NoError(err)
	r.Len(entries, 3)

	// Entries must be sorted by OriginalPath.
	r.Equal(fileA, entries[0].OriginalPath)
	r.Equal(filepath.Join(snapDir, manifest[fileA]), entries[0].BackupPath)
	r.True(entries[0].ExistsOnDisk)
	r.False(entries[0].Modified)

	r.Equal(fileB, entries[1].OriginalPath)
	r.True(entries[1].ExistsOnDisk)
	r.True(entries[1].Modified)

	r.Equal(fileC, entries[2].OriginalPath)
	r.False(entries[2].ExistsOnDisk)
	r.True(entries[2].Modified)
}

func TestUnifiedDiff(t *testing.T) {
	cases := map[string]struct {
		before   string
		after    string
		want     string
		contains []string
	}{
		"identical": {
			before: "Troy Barnes\nAbed Nadir\n",
			after:  "Troy Barnes\nAbed Nadir\n",
			want:   "",
		},
		"single replacement with context": {
			before: "1\n2\n3\nTroy Barnes\n5\n6\n7\n",
			after:  "1\n2\n3\nTroy \"Butt Soup\" Barnes\n5\n6\n7\n",
			want:   "--- a/study.txt\n+++ b/study.txt\n@@ -1,7 +1,7 @@\n 1\n 2\n 3\n-Troy Barnes\n+Troy \"Butt Soup\" Barnes\n 5\n 6\n 7\n",
		},
		"multiple separate hunks": {
			before: "L1\nL2\nL3\nL4\nL5\nL6\nL7\nL8\nL9\nL10\nL11\nL12\n",
			after:  "L1\nJeff Winger\nL3\nL4\nL5\nL6\nL7\nL8\nL9\nL10\nAnnie Edison\nL12\n",
			contains: []string{
				"@@ -1,5 +1,5 @@",
				"-L2\n+Jeff Winger",
				"@@ -8,5 +8,5 @@",
				"-L11\n+Annie Edison",
			},
		},
		"insert into empty": {
			before: "",
			after:  "Greendale\nCommunity College\n",
			want:   "--- a/study.txt\n+++ b/study.txt\n@@ -0,0 +1,2 @@\n+Greendale\n+Community College\n",
		},
		"delete all lines": {
			before: "Pierce Hawthorne\nShirley Bennett\n",
			after:  "",
			want:   "--- a/study.txt\n+++ b/study.txt\n@@ -1,2 +0,0 @@\n-Pierce Hawthorne\n-Shirley Bennett\n",
		},
		"trailing newline added": {
			before: "Dean Pelton",
			after:  "Dean Pelton\n",
			want:   "--- a/study.txt\n+++ b/study.txt\n@@ -1,1 +1,1 @@\n-Dean Pelton\n\\ No newline at end of file\n+Dean Pelton\n",
		},
		"trailing newline removed": {
			before: "Dean Pelton\n",
			after:  "Dean Pelton",
			want:   "--- a/study.txt\n+++ b/study.txt\n@@ -1,1 +1,1 @@\n-Dean Pelton\n+Dean Pelton\n\\ No newline at end of file\n",
		},
		"merged nearby hunks": {
			before: "1\n2\n3\n4\n5\n6\n7\n8\n",
			after:  "1\nAbed\n3\n4\n5\n6\nTroy\n8\n",
			want:   "--- a/study.txt\n+++ b/study.txt\n@@ -1,8 +1,8 @@\n 1\n-2\n+Abed\n 3\n 4\n 5\n 6\n-7\n+Troy\n 8\n",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got := unifiedDiff("study.txt", []byte(tc.before), []byte(tc.after))
			if tc.want != "" || tc.before == tc.after {
				r.Equal(tc.want, got)
			}
			for _, sub := range tc.contains {
				r.Contains(got, sub)
			}
		})
	}
}

func TestSnapshotStoreDiffAndDiffAll(t *testing.T) {
	r := require.New(t)

	var nilStore *SnapshotStore
	_, err := nilStore.Diff("/tmp/missing.txt")
	r.Error(err)
	nilDiffs, err := nilStore.DiffAll()
	r.NoError(err)
	r.Nil(nilDiffs)

	tmp := t.TempDir()
	store := NewSnapshotStore(filepath.Join(tmp, "snapshots"))

	unchanged := ResolveToolPath(filepath.Join(tmp, "unchanged.txt"))
	edited := ResolveToolPath(filepath.Join(tmp, "roster.txt"))
	removed := ResolveToolPath(filepath.Join(tmp, "removed.txt"))

	r.NoError(os.WriteFile(unchanged, []byte("Study Room F\n"), 0o600))
	r.NoError(os.WriteFile(edited, []byte("Troy\nAbed\n"), 0o600))
	r.NoError(os.WriteFile(removed, []byte("Starburns\n"), 0o600))

	r.NoError(store.Backup(unchanged))
	r.NoError(store.Backup(edited))
	r.NoError(store.Backup(removed))

	r.NoError(os.WriteFile(edited, []byte("Troy\nAbed\nAnnie\n"), 0o600))
	r.NoError(os.Remove(removed))

	d, err := store.Diff(unchanged)
	r.NoError(err)
	r.Empty(d)

	// Diff works with both resolved and unresolved paths.
	d, err = store.Diff(filepath.Join(tmp, "roster.txt"))
	r.NoError(err)
	r.Contains(d, "--- a/")
	r.Contains(d, "+++ b/")
	r.Contains(d, "@@ -1,2 +1,3 @@")
	r.Contains(d, "+Annie")

	_, err = store.Diff(filepath.Join(tmp, "unknown.txt"))
	r.Error(err)

	diffs, err := store.DiffAll()
	r.NoError(err)
	r.Len(diffs, 2)
	r.Equal(removed, diffs[0].Path)
	r.Contains(diffs[0].UnifiedDiff, "-Starburns")
	r.Equal(edited, diffs[1].Path)
	r.Contains(diffs[1].UnifiedDiff, "+Annie")
}

func TestSnapshotStoreRestoreAndRestoreAll(t *testing.T) {
	r := require.New(t)

	var nilStore *SnapshotStore
	r.Error(nilStore.Restore("/tmp/nope"))
	restored, err := nilStore.RestoreAll()
	r.NoError(err)
	r.Nil(restored)

	tmp := t.TempDir()
	store := NewSnapshotStore(filepath.Join(tmp, "snapshots"))

	file1 := ResolveToolPath(filepath.Join(tmp, "alpha.txt"))
	file2 := ResolveToolPath(filepath.Join(tmp, "nested", "beta.txt"))
	r.NoError(os.MkdirAll(filepath.Dir(file2), 0o755))

	r.NoError(os.WriteFile(file1, []byte("original alpha\n"), 0o600))
	r.NoError(os.WriteFile(file2, []byte("original beta\n"), 0o640))

	r.NoError(store.Backup(file1))
	r.NoError(store.Backup(file2))

	// Mutate file1 and delete file2's directory.
	r.NoError(os.WriteFile(file1, []byte("mutated alpha\n"), 0o600))
	r.NoError(os.RemoveAll(filepath.Dir(file2)))

	r.Error(store.Restore(filepath.Join(tmp, "nonexistent.txt")))

	// Restore single file and check preserved permissions.
	r.NoError(store.Restore(file1))
	got1, err := os.ReadFile(file1)
	r.NoError(err)
	r.Equal("original alpha\n", string(got1))
	info1, err := os.Stat(file1)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), info1.Mode().Perm())

	// Mutate file1 again and test RestoreAll (including deleted nested file2).
	r.NoError(os.WriteFile(file1, []byte("mutated again\n"), 0o600))
	paths, err := store.RestoreAll()
	r.NoError(err)
	r.Equal([]string{file1, file2}, paths)

	got1, err = os.ReadFile(file1)
	r.NoError(err)
	r.Equal("original alpha\n", string(got1))

	got2, err := os.ReadFile(file2)
	r.NoError(err)
	r.Equal("original beta\n", string(got2))

	diffs, err := store.DiffAll()
	r.NoError(err)
	r.Empty(diffs)
}

func TestSnapshotSessions(t *testing.T) {
	r := require.New(t)

	tmp := t.TempDir()
	missing := filepath.Join(tmp, "does-not-exist")
	sessions, err := ListSnapshotSessions(missing)
	r.NoError(err)
	r.Nil(sessions)

	latest, err := FindLatestSnapshotSession(missing)
	r.NoError(err)
	r.Empty(latest)

	root := filepath.Join(tmp, "snapshots")
	r.NoError(os.MkdirAll(root, 0o755))
	r.NoError(os.WriteFile(filepath.Join(root, ".DS_Store"), []byte("junk"), 0o644))

	s1 := filepath.Join(root, "sess_old")
	s2 := filepath.Join(root, "sess_mid_dir_only")
	s3 := filepath.Join(root, "sess_new")

	r.NoError(os.MkdirAll(s1, 0o755))
	r.NoError(os.MkdirAll(s2, 0o755))
	r.NoError(os.MkdirAll(s3, 0o755))

	m1 := filepath.Join(s1, "manifest.json")
	m3 := filepath.Join(s3, "manifest.json")
	r.NoError(os.WriteFile(m1, []byte("{}"), 0o644))
	r.NoError(os.WriteFile(m3, []byte("{}"), 0o644))

	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	r.NoError(os.Chtimes(m1, base, base))
	r.NoError(os.Chtimes(s2, base.Add(1*time.Hour), base.Add(1*time.Hour)))
	r.NoError(os.Chtimes(m3, base.Add(2*time.Hour), base.Add(2*time.Hour)))

	sessions, err = ListSnapshotSessions(root)
	r.NoError(err)
	r.Equal([]string{"sess_new", "sess_mid_dir_only", "sess_old"}, sessions)

	latest, err = FindLatestSnapshotSession(root)
	r.NoError(err)
	r.Equal("sess_new", latest)
}

func TestCreateVCSCheckpoint(t *testing.T) {
	ctx := context.Background()

	cases := map[string]struct {
		setup   func(t *testing.T, dir string) string
		wantSet bool
	}{
		"empty root": {
			setup: func(t *testing.T, _ string) string {
				return ""
			},
			wantSet: false,
		},
		"non repo directory": {
			setup: func(t *testing.T, dir string) string {
				return dir
			},
			wantSet: false,
		},
		"git unborn head": {
			setup: func(t *testing.T, dir string) string {
				r := require.New(t)
				runGit(r, dir, "init")
				return dir
			},
			wantSet: false,
		},
		"git clean repo": {
			setup: func(t *testing.T, dir string) string {
				r := require.New(t)
				initGitRepoWithCommit(r, dir)
				return dir
			},
			wantSet: false,
		},
		"git dirty repo": {
			setup: func(t *testing.T, dir string) string {
				r := require.New(t)
				initGitRepoWithCommit(r, dir)
				r.NoError(os.WriteFile(filepath.Join(dir, "syllabus.txt"), []byte("Spanish 101 - updated\n"), 0o600))
				return dir
			},
			wantSet: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			dir := tc.setup(t, t.TempDir())
			got, err := CreateVCSCheckpoint(ctx, dir)
			r.NoError(err)
			if tc.wantSet {
				r.NotEmpty(got)
				// Verify non-mutating: stash list remains empty and working tree still dirty.
				stashOut := runGit(r, dir, "stash", "list")
				r.Empty(strings.TrimSpace(stashOut))
				statusOut := runGit(r, dir, "status", "--porcelain")
				r.Contains(statusOut, "syllabus.txt")
				return
			}
			r.Empty(got)
		})
	}

	t.Run("jj repo", func(t *testing.T) {
		if _, err := exec.LookPath("jj"); err != nil {
			t.Skip("jj binary not installed")
		}
		r := require.New(t)
		dir := t.TempDir()
		cmd := exec.Command("jj", "git", "init")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		r.NoError(err, string(out))

		cp, err := CreateVCSCheckpoint(ctx, dir)
		r.NoError(err)
		r.NotEmpty(cp)
	})
}

func initGitRepoWithCommit(r *require.Assertions, dir string) {
	runGit(r, dir, "init")
	runGit(r, dir, "config", "user.email", "troy@greendale.edu")
	runGit(r, dir, "config", "user.name", "Troy Barnes")
	r.NoError(os.WriteFile(filepath.Join(dir, "syllabus.txt"), []byte("Spanish 101\n"), 0o600))
	runGit(r, dir, "add", "syllabus.txt")
	runGit(r, dir, "commit", "-m", "initial commit")
}

func runGit(r *require.Assertions, dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	r.NoError(err, string(out))
	return string(out)
}
