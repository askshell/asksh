package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const unifiedDiffContext = 3

// SnapshotEntry describes a backed-up file in a SnapshotStore session.
type SnapshotEntry struct {
	OriginalPath string
	BackupPath   string
	ExistsOnDisk bool
	Modified     bool
}

// FileDiff holds a unified diff for a single backed-up file.
type FileDiff struct {
	Path        string
	UnifiedDiff string
}

// List returns all snapshotted files in the store, sorted by OriginalPath.
func (s *SnapshotStore) List() ([]SnapshotEntry, error) {
	if s == nil || s.dir == "" {
		return nil, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	manifest, err := s.readManifestLocked()
	if err != nil {
		return nil, err
	}
	if len(manifest) == 0 {
		return nil, nil
	}

	paths := sortedManifestPaths(manifest)
	entries := make([]SnapshotEntry, 0, len(paths))
	for _, origPath := range paths {
		backupPath := filepath.Join(s.dir, manifest[origPath])
		backupData, err := os.ReadFile(backupPath)
		if err != nil {
			return nil, fmt.Errorf("reading backup %s: %w", backupPath, err)
		}

		currentData, err := os.ReadFile(origPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				entries = append(entries, SnapshotEntry{
					OriginalPath: origPath,
					BackupPath:   backupPath,
					ExistsOnDisk: false,
					Modified:     true,
				})
				continue
			}
			return nil, fmt.Errorf("reading %s: %w", origPath, err)
		}

		entries = append(entries, SnapshotEntry{
			OriginalPath: origPath,
			BackupPath:   backupPath,
			ExistsOnDisk: true,
			Modified:     !bytes.Equal(backupData, currentData),
		})
	}
	return entries, nil
}

// Diff computes a unified diff between the snapshotted backup and current on-disk contents of resolvedPath.
func (s *SnapshotStore) Diff(resolvedPath string) (string, error) {
	if s == nil || s.dir == "" {
		return "", errors.New("snapshot store is not configured")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	manifest, err := s.readManifestLocked()
	if err != nil {
		return "", err
	}
	targetPath, backupName, ok := lookupBackupEntry(manifest, resolvedPath)
	if !ok {
		return "", fmt.Errorf("no snapshot found for %s", resolvedPath)
	}

	return s.diffEntryLocked(targetPath, backupName)
}

// DiffAll computes unified diffs for all modified snapshotted files, sorted by path.
func (s *SnapshotStore) DiffAll() ([]FileDiff, error) {
	if s == nil || s.dir == "" {
		return nil, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	manifest, err := s.readManifestLocked()
	if err != nil {
		return nil, err
	}
	if len(manifest) == 0 {
		return nil, nil
	}

	paths := sortedManifestPaths(manifest)
	var diffs []FileDiff
	for _, origPath := range paths {
		diff, err := s.diffEntryLocked(origPath, manifest[origPath])
		if err != nil {
			return nil, err
		}
		if diff == "" {
			continue
		}
		diffs = append(diffs, FileDiff{
			Path:        origPath,
			UnifiedDiff: diff,
		})
	}
	return diffs, nil
}

// Restore writes the snapshotted backup of resolvedPath back to disk using AtomicWriteFile.
func (s *SnapshotStore) Restore(resolvedPath string) error {
	if s == nil || s.dir == "" {
		return errors.New("snapshot store is not configured")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	manifest, err := s.readManifestLocked()
	if err != nil {
		return err
	}
	targetPath, backupName, ok := lookupBackupEntry(manifest, resolvedPath)
	if !ok {
		return fmt.Errorf("no snapshot found for %s", resolvedPath)
	}

	return s.restoreEntryLocked(targetPath, backupName)
}

// RestoreAll restores all snapshotted files in the store using AtomicWriteFile and returns their paths sorted.
func (s *SnapshotStore) RestoreAll() ([]string, error) {
	if s == nil || s.dir == "" {
		return nil, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	manifest, err := s.readManifestLocked()
	if err != nil {
		return nil, err
	}
	if len(manifest) == 0 {
		return nil, nil
	}

	paths := sortedManifestPaths(manifest)
	restored := make([]string, 0, len(paths))
	for _, origPath := range paths {
		if err := s.restoreEntryLocked(origPath, manifest[origPath]); err != nil {
			return restored, err
		}
		restored = append(restored, origPath)
	}
	return restored, nil
}

// ListSnapshotSessions returns snapshot session IDs under snapshotsRoot, ordered from newest to oldest.
func ListSnapshotSessions(snapshotsRoot string) ([]string, error) {
	if snapshotsRoot == "" {
		return nil, nil
	}
	dirEntries, err := os.ReadDir(snapshotsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading snapshots root %s: %w", snapshotsRoot, err)
	}

	type sessionInfo struct {
		id      string
		modTime time.Time
	}

	sessions := make([]sessionInfo, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		mtime, ok := snapshotSessionModTime(filepath.Join(snapshotsRoot, id), entry)
		if !ok {
			continue
		}
		sessions = append(sessions, sessionInfo{id: id, modTime: mtime})
	}

	slices.SortFunc(sessions, func(a, b sessionInfo) int {
		if !a.modTime.Equal(b.modTime) {
			if a.modTime.After(b.modTime) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.id, b.id)
	})

	out := make([]string, len(sessions))
	for i, s := range sessions {
		out[i] = s.id
	}
	return out, nil
}

// FindLatestSnapshotSession returns the newest snapshot session ID under snapshotsRoot by manifest.json or directory mtime.
func FindLatestSnapshotSession(snapshotsRoot string) (string, error) {
	sessions, err := ListSnapshotSessions(snapshotsRoot)
	if err != nil {
		return "", err
	}
	if len(sessions) == 0 {
		return "", nil
	}
	return sessions[0], nil
}

// CreateVCSCheckpoint creates a lightweight, non-mutating VCS checkpoint identifier for vcsRoot.
// Returns an empty string and nil error when vcsRoot is clean, empty, or not a supported VCS repository.
func CreateVCSCheckpoint(ctx context.Context, vcsRoot string) (string, error) {
	if vcsRoot == "" {
		return "", nil
	}

	if _, err := os.Stat(filepath.Join(vcsRoot, ".jj")); err == nil {
		if _, lookErr := exec.LookPath("jj"); lookErr == nil {
			cmd := exec.CommandContext(ctx, "jj", "op", "log", "--no-graph", "-n", "1", "-T", "id")
			cmd.Dir = vcsRoot
			out, runErr := cmd.Output()
			if runErr != nil {
				return "", fmt.Errorf("jj op log checkpoint: %w", runErr)
			}
			return strings.TrimSpace(string(out)), nil
		}
	}

	if _, err := os.Stat(filepath.Join(vcsRoot, ".git")); err == nil {
		headCmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "HEAD")
		headCmd.Dir = vcsRoot
		if err := headCmd.Run(); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", nil
		}

		stashCmd := exec.CommandContext(ctx, "git", "stash", "create")
		stashCmd.Dir = vcsRoot
		out, err := stashCmd.Output()
		if err != nil {
			return "", fmt.Errorf("git stash create checkpoint: %w", err)
		}
		return strings.TrimSpace(string(out)), nil
	}

	return "", nil
}

func (s *SnapshotStore) readManifestLocked() (map[string]string, error) {
	manifestPath := filepath.Join(s.dir, "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading manifest %s: %w", manifestPath, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	manifest := make(map[string]string)
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("decoding manifest %s: %w", manifestPath, err)
	}
	return manifest, nil
}

func (s *SnapshotStore) diffEntryLocked(targetPath, backupName string) (string, error) {
	backupPath := filepath.Join(s.dir, backupName)
	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		return "", fmt.Errorf("reading backup %s: %w", backupPath, err)
	}

	currentData, err := os.ReadFile(targetPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("reading %s: %w", targetPath, err)
	}

	return unifiedDiff(targetPath, backupData, currentData), nil
}

func (s *SnapshotStore) restoreEntryLocked(targetPath, backupName string) error {
	backupPath := filepath.Join(s.dir, backupName)
	backupData, err := os.ReadFile(backupPath)
	if err != nil {
		return fmt.Errorf("reading backup %s: %w", backupPath, err)
	}
	if err := AtomicWriteFile(targetPath, backupData); err != nil {
		return fmt.Errorf("restoring %s: %w", targetPath, err)
	}
	return nil
}

func lookupBackupEntry(manifest map[string]string, resolvedPath string) (string, string, bool) {
	if backupName, ok := manifest[resolvedPath]; ok {
		return resolvedPath, backupName, true
	}
	canonical := ResolveToolPath(resolvedPath)
	if canonical != resolvedPath {
		if backupName, ok := manifest[canonical]; ok {
			return canonical, backupName, true
		}
	}
	return "", "", false
}

func sortedManifestPaths(manifest map[string]string) []string {
	paths := make([]string, 0, len(manifest))
	for origPath := range manifest {
		paths = append(paths, origPath)
	}
	slices.Sort(paths)
	return paths
}

func snapshotSessionModTime(sessionDir string, entry os.DirEntry) (time.Time, bool) {
	if info, err := os.Stat(filepath.Join(sessionDir, "manifest.json")); err == nil {
		return info.ModTime(), true
	}
	info, err := entry.Info()
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

type diffOpKind uint8

const (
	diffOpEqual diffOpKind = iota
	diffOpDelete
	diffOpInsert
)

type diffOp struct {
	kind diffOpKind
	aIdx int
	bIdx int
}

func unifiedDiff(path string, before, after []byte) string {
	if bytes.Equal(before, after) {
		return ""
	}

	aLines, noNewlineA := splitDiffLines(before)
	bLines, noNewlineB := splitDiffLines(after)

	ops := myersDiff(aLines, bLines)
	if len(ops) > 0 && noNewlineA != noNewlineB && !hasDiffChanges(ops) {
		last := ops[len(ops)-1]
		ops = append(ops[:len(ops)-1],
			diffOp{kind: diffOpDelete, aIdx: last.aIdx},
			diffOp{kind: diffOpInsert, bIdx: last.bIdx},
		)
	}

	hunks := buildUnifiedHunks(ops, unifiedDiffContext)
	if len(hunks) == 0 {
		return ""
	}

	displayPath := strings.TrimPrefix(filepath.ToSlash(path), "/")
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n", displayPath)
	fmt.Fprintf(&b, "+++ b/%s\n", displayPath)

	lastA := len(aLines) - 1
	lastB := len(bLines) - 1

	for _, h := range hunks {
		hOps := ops[h.start:h.end]
		aStart, aCount, bStart, bCount := hunkRange(hOps)
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", aStart, aCount, bStart, bCount)

		for _, op := range hOps {
			switch op.kind {
			case diffOpEqual:
				fmt.Fprintf(&b, " %s\n", aLines[op.aIdx])
				if noNewlineA && noNewlineB && op.aIdx == lastA && op.bIdx == lastB {
					b.WriteString("\\ No newline at end of file\n")
				}
			case diffOpDelete:
				fmt.Fprintf(&b, "-%s\n", aLines[op.aIdx])
				if noNewlineA && op.aIdx == lastA {
					b.WriteString("\\ No newline at end of file\n")
				}
			case diffOpInsert:
				fmt.Fprintf(&b, "+%s\n", bLines[op.bIdx])
				if noNewlineB && op.bIdx == lastB {
					b.WriteString("\\ No newline at end of file\n")
				}
			}
		}
	}

	return b.String()
}

func splitDiffLines(data []byte) ([]string, bool) {
	if len(data) == 0 {
		return nil, false
	}
	text := string(data)
	if strings.HasSuffix(text, "\n") {
		return strings.Split(text[:len(text)-1], "\n"), false
	}
	return strings.Split(text, "\n"), true
}

func hasDiffChanges(ops []diffOp) bool {
	for _, op := range ops {
		if op.kind != diffOpEqual {
			return true
		}
	}
	return false
}

// myersDiff computes a minimal edit script between a and b using Myers' O((N+M)D) algorithm.
func myersDiff(a, b []string) []diffOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}

	midA := a[prefix : len(a)-suffix]
	midB := b[prefix : len(b)-suffix]
	midOps := myersDiffCore(midA, midB)

	ops := make([]diffOp, 0, prefix+len(midOps)+suffix)
	for i := range prefix {
		ops = append(ops, diffOp{kind: diffOpEqual, aIdx: i, bIdx: i})
	}
	for _, op := range midOps {
		op.aIdx += prefix
		op.bIdx += prefix
		ops = append(ops, op)
	}
	aTail := len(a) - suffix
	bTail := len(b) - suffix
	for i := range suffix {
		ops = append(ops, diffOp{kind: diffOpEqual, aIdx: aTail + i, bIdx: bTail + i})
	}
	return ops
}

func myersDiffCore(a, b []string) []diffOp {
	n := len(a)
	m := len(b)
	if n == 0 && m == 0 {
		return nil
	}
	if n == 0 {
		ops := make([]diffOp, m)
		for i := range b {
			ops[i] = diffOp{kind: diffOpInsert, bIdx: i}
		}
		return ops
	}
	if m == 0 {
		ops := make([]diffOp, n)
		for i := range a {
			ops[i] = diffOp{kind: diffOpDelete, aIdx: i}
		}
		return ops
	}

	maxD := n + m
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, maxD+1)

	foundD := -1
	for d := 0; d <= maxD; d++ {
		trace = append(trace, slices.Clone(v))
		for k := -d; k <= d; k += 2 {
			var x int
			switch {
			case k == -d || (k != d && v[offset+k-1] < v[offset+k+1]):
				x = v[offset+k+1]
			default:
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}

	ops := make([]diffOp, 0, n+m)
	x, y := n, m
	for step := foundD; step > 0; step-- {
		prevV := trace[step]
		k := x - y
		var prevK int
		switch {
		case k == -step || (k != step && prevV[offset+k-1] < prevV[offset+k+1]):
			prevK = k + 1
		default:
			prevK = k - 1
		}
		prevX := prevV[offset+prevK]
		prevY := prevX - prevK

		for x > prevX && y > prevY {
			x--
			y--
			ops = append(ops, diffOp{kind: diffOpEqual, aIdx: x, bIdx: y})
		}
		switch x {
		case prevX:
			ops = append(ops, diffOp{kind: diffOpInsert, bIdx: prevY})
		default:
			ops = append(ops, diffOp{kind: diffOpDelete, aIdx: prevX})
		}
		x, y = prevX, prevY
	}

	for x > 0 && y > 0 {
		x--
		y--
		ops = append(ops, diffOp{kind: diffOpEqual, aIdx: x, bIdx: y})
	}

	slices.Reverse(ops)
	return ops
}

type hunkSpan struct {
	start int
	end   int
}

func buildUnifiedHunks(ops []diffOp, context int) []hunkSpan {
	var hunks []hunkSpan
	i := 0
	for i < len(ops) {
		if ops[i].kind == diffOpEqual {
			i++
			continue
		}
		changeStart := i
		for i < len(ops) && ops[i].kind != diffOpEqual {
			i++
		}
		changeEnd := i

		start := max(0, changeStart-context)
		end := min(len(ops), changeEnd+context)
		if len(hunks) > 0 && start <= hunks[len(hunks)-1].end {
			hunks[len(hunks)-1].end = end
			continue
		}
		hunks = append(hunks, hunkSpan{start: start, end: end})
	}
	return hunks
}

func hunkRange(ops []diffOp) (aStart, aCount, bStart, bCount int) {
	firstA, firstB := -1, -1
	for _, op := range ops {
		switch op.kind {
		case diffOpEqual:
			if firstA < 0 {
				firstA = op.aIdx
			}
			if firstB < 0 {
				firstB = op.bIdx
			}
			aCount++
			bCount++
		case diffOpDelete:
			if firstA < 0 {
				firstA = op.aIdx
			}
			aCount++
		case diffOpInsert:
			if firstB < 0 {
				firstB = op.bIdx
			}
			bCount++
		}
	}
	if aCount > 0 {
		aStart = firstA + 1
	}
	if bCount > 0 {
		bStart = firstB + 1
	}
	return aStart, aCount, bStart, bCount
}
