// Package tools implements local client-side tools (files, history, skills, shell execution).
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/paths"
	"github.com/rselbach/asksh/internal/skills"
)

const (
	defaultFileReadLines = 100
	maxFileReadLines     = 1000
	maxFileReadBytes     = 100_000
	maxWritePreviewLines = 12
	defaultHistoryLimit  = 10
	maxHistoryLimit      = 50
)

// Freshness indicates whether a file was read and remains unmodified on disk.
type Freshness int

const (
	Fresh Freshness = iota
	NotRead
	Stale
)

// FileReadState stores the observed content digest and mtime for a read file.
type FileReadState struct {
	SHA256  string `json:"sha256"`
	ModUnix int64  `json:"mod_unix"`
}

// FileReadTracker tracks files read during a session to prevent clobbering unseen edits.
type FileReadTracker struct {
	mu    sync.Mutex
	files map[string]FileReadState
}

// NewFileReadTracker returns an empty FileReadTracker.
func NewFileReadTracker() *FileReadTracker {
	return &FileReadTracker{
		files: make(map[string]FileReadState),
	}
}

// Record records the current hash and modtime of resolvedPath.
func (t *FileReadTracker) Record(resolvedPath string, data []byte, modTime time.Time) {
	if t == nil {
		return
	}
	sum := sha256.Sum256(data)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.files == nil {
		t.files = make(map[string]FileReadState)
	}
	t.files[resolvedPath] = FileReadState{
		SHA256:  hex.EncodeToString(sum[:]),
		ModUnix: modTime.UnixNano(),
	}
}

// CheckFreshness verifies whether resolvedPath has been read and is unchanged on disk.
func (t *FileReadTracker) CheckFreshness(resolvedPath string) (Freshness, error) {
	if t == nil {
		return NotRead, nil
	}
	t.mu.Lock()
	prev, ok := t.files[resolvedPath]
	t.mu.Unlock()
	if !ok {
		return NotRead, nil
	}
	data, err := os.ReadFile(resolvedPath)
	if err != nil {
		return Stale, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != prev.SHA256 {
		return Stale, nil
	}
	return Fresh, nil
}

// MarshalJSON serializes the tracked file states to JSON.
func (t *FileReadTracker) MarshalJSON() ([]byte, error) {
	if t == nil {
		return []byte("{}"), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return json.Marshal(t.files)
}

// UnmarshalJSON restores tracked file states from JSON.
func (t *FileReadTracker) UnmarshalJSON(data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(data) == 0 {
		t.files = make(map[string]FileReadState)
		return nil
	}
	return json.Unmarshal(data, &t.files)
}

// SnapshotStore backs up original file contents once per session before edits or overwrites.
type SnapshotStore struct {
	dir string
	mu  sync.Mutex
}

// NewSnapshotStore returns a SnapshotStore storing backups in dir.
func NewSnapshotStore(dir string) *SnapshotStore {
	if dir == "" {
		return nil
	}
	return &SnapshotStore{dir: dir}
}

// Dir returns the directory where this SnapshotStore persists backups.
func (s *SnapshotStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Backup saves the original contents of resolvedPath once per session and updates manifest.json.
func (s *SnapshotStore) Backup(resolvedPath string) error {
	if s == nil || s.dir == "" {
		return nil
	}
	data, err := os.ReadFile(resolvedPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	manifestPath := filepath.Join(s.dir, "manifest.json")
	manifest := make(map[string]string)
	if raw, err := os.ReadFile(manifestPath); err == nil {
		_ = json.Unmarshal(raw, &manifest)
	}
	if _, exists := manifest[resolvedPath]; exists {
		return nil
	}

	sum := sha256.Sum256([]byte(resolvedPath))
	backupName := hex.EncodeToString(sum[:8]) + "_" + filepath.Base(resolvedPath)
	backupPath := filepath.Join(s.dir, backupName)
	if err := AtomicWriteFile(backupPath, data); err != nil {
		return err
	}
	manifest[resolvedPath] = backupName
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWriteFile(manifestPath, manifestBytes)
}

// AtomicWriteFile writes data to path via a temporary file in the same directory, preserving permissions if path exists.
func AtomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(dir, ".asksh-write-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// DiffLineKind identifies context, removed, or added lines in an EditPreview.
type DiffLineKind int

const (
	DiffContext DiffLineKind = iota
	DiffRemoved
	DiffAdded
)

// DiffLine is a single line inside a DiffHunk.
type DiffLine struct {
	Kind DiffLineKind
	Text string
}

// DiffHunk represents a contiguous diff hunk for TUI preview rendering.
type DiffHunk struct {
	BeforeStart int
	AfterStart  int
	Lines       []DiffLine
}

// EditPreview summarizes changes made by edit_file for display.
type EditPreview struct {
	Hunks         []DiffHunk
	MaxLineNumber int
}

// WritePreview summarizes contents written by write_file for display.
type WritePreview struct {
	Lines      []string
	TotalLines int
}

// Outcome represents the result of executing a local tool.
type Outcome struct {
	Content      string
	IsError      bool
	EditPreview  *EditPreview
	WritePreview *WritePreview
	ShellPreview []string
	Stdout       string
	Stderr       string
	ExitCode     *int
	Interrupted  string
}

// ResolveToolPath expands ~/$VARS and resolves symlinks for existing path prefixes.
func ResolveToolPath(raw string) string {
	expanded := paths.ExpandPath(strings.TrimSpace(raw))
	abs, err := filepath.Abs(expanded)
	if err != nil {
		abs = filepath.Clean(expanded)
	}
	return resolveSymlinksPrefix(abs)
}

func resolveSymlinksPrefix(abs string) string {
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return realPath
	}
	dir := filepath.Dir(abs)
	base := filepath.Base(abs)
	if dir == abs {
		return abs
	}
	return filepath.Join(resolveSymlinksPrefix(dir), base)
}

// ReadFile reads a directory listing or numbered file slice and updates tracker.
func ReadFile(filePath string, offset, limit int, tracker *FileReadTracker) Outcome {
	resolved := ResolveToolPath(filePath)
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Outcome{Content: fmt.Sprintf("Error: file does not exist: %s", resolved), IsError: true}
		}
		return Outcome{Content: fmt.Sprintf("Error stating file: %v", err), IsError: true}
	}

	if info.IsDir() {
		entries, err := os.ReadDir(resolved)
		if err != nil {
			return Outcome{Content: fmt.Sprintf("Error: could not read directory: %s", resolved), IsError: true}
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() {
				name += "/"
			}
			names = append(names, name)
		}
		return Outcome{Content: "Directory contents:\n" + strings.Join(names, "\n")}
	}

	data, err := os.ReadFile(resolved)
	if err != nil {
		return Outcome{Content: fmt.Sprintf("Error reading file: %v", err), IsError: true}
	}
	tracker.Record(resolved, data, info.ModTime())

	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = defaultFileReadLines
	}
	if limit > maxFileReadLines {
		limit = maxFileReadLines
	}

	text := strings.TrimSuffix(string(data), "\n")
	var allLines []string
	if len(data) > 0 {
		allLines = strings.Split(text, "\n")
	}

	if offset >= len(allLines) {
		return Outcome{Content: ""}
	}
	end := min(offset+limit, len(allLines))
	slice := allLines[offset:end]

	lastLineNo := offset + len(slice)
	width := len(fmt.Sprintf("%d", max(lastLineNo, 1)))

	var b strings.Builder
	for i, line := range slice {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%*d\t%s", width, offset+i+1, line)
	}
	out := b.String()
	if len(out) > maxFileReadBytes {
		return Outcome{
			Content: fmt.Sprintf(
				"Error: file is too large to read (%d bytes in %d lines); use read_file with offset and a smaller limit",
				len(out),
				len(slice),
			),
			IsError: true,
		}
	}
	return Outcome{Content: out}
}

// EditFile performs exact string replacement in filePath after checking freshness and backing up to snapshots.
func EditFile(
	filePath, oldString, newString string,
	replaceAll bool,
	tracker *FileReadTracker,
	snapshots *SnapshotStore,
) Outcome {
	resolved := ResolveToolPath(filePath)
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Outcome{Content: fmt.Sprintf("Error: file does not exist: %s", resolved), IsError: true}
		}
		return Outcome{Content: fmt.Sprintf("Error reading file: %v", err), IsError: true}
	}
	if info.IsDir() {
		return Outcome{Content: fmt.Sprintf("Error: path is a directory, not a file: %s", resolved), IsError: true}
	}
	if oldString == "" {
		return Outcome{
			Content: "old_string must not be empty. To create a new file, use write_file instead.",
			IsError: true,
		}
	}

	if msg := checkFreshnessErr(tracker, resolved); msg != "" {
		return Outcome{Content: msg, IsError: true}
	}

	raw, err := os.ReadFile(resolved)
	if err != nil {
		return Outcome{Content: fmt.Sprintf("Error reading file: %v", err), IsError: true}
	}
	content := string(raw)

	count := strings.Count(content, oldString)
	if count == 0 {
		return Outcome{
			Content: fmt.Sprintf("old_string not found in %s. Make sure it matches exactly, including whitespace.", resolved),
			IsError: true,
		}
	}
	if count > 1 && !replaceAll {
		return Outcome{
			Content: fmt.Sprintf(
				"Found %d matches of old_string in %s, but replace_all is false. Provide more context or set replace_all to true.",
				count,
				resolved,
			),
			IsError: true,
		}
	}

	if err := snapshots.Backup(resolved); err != nil {
		return Outcome{Content: fmt.Sprintf("Error backing up file: %v", err), IsError: true}
	}

	var updated string
	if replaceAll {
		updated = strings.ReplaceAll(content, oldString, newString)
	} else {
		updated = strings.Replace(content, oldString, newString, 1)
	}

	newBytes := []byte(updated)
	if err := AtomicWriteFile(resolved, newBytes); err != nil {
		return Outcome{Content: fmt.Sprintf("Error writing file: %v", err), IsError: true}
	}
	if newInfo, statErr := os.Stat(resolved); statErr == nil {
		tracker.Record(resolved, newBytes, newInfo.ModTime())
	}

	preview := buildEditPreview(content, updated)
	noun := "occurrences"
	if count == 1 {
		noun = "occurrence"
	}
	return Outcome{
		Content:     fmt.Sprintf("Edited %s: replaced %d %s of old_string with new_string.", resolved, count, noun),
		EditPreview: preview,
	}
}

// WriteFile creates or overwrites filePath after checking freshness (for overwrites) and backing up.
func WriteFile(
	filePath, content string,
	overwrite bool,
	tracker *FileReadTracker,
	snapshots *SnapshotStore,
) Outcome {
	resolved := ResolveToolPath(filePath)
	info, err := os.Stat(resolved)
	existed := err == nil
	if existed {
		if info.IsDir() {
			return Outcome{Content: fmt.Sprintf("Error: path is a directory, not a file: %s", resolved), IsError: true}
		}
		if !overwrite {
			return Outcome{
				Content: fmt.Sprintf("File already exists: %s. Set overwrite to true to replace it, or use edit_file.", resolved),
				IsError: true,
			}
		}
		if msg := checkFreshnessErr(tracker, resolved); msg != "" {
			return Outcome{Content: msg, IsError: true}
		}
		if err := snapshots.Backup(resolved); err != nil {
			return Outcome{Content: fmt.Sprintf("Error backing up file: %v", err), IsError: true}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Outcome{Content: fmt.Sprintf("Error checking file: %v", err), IsError: true}
	}

	newBytes := []byte(content)
	if err := AtomicWriteFile(resolved, newBytes); err != nil {
		return Outcome{Content: fmt.Sprintf("Error writing file: %v", err), IsError: true}
	}
	if newInfo, statErr := os.Stat(resolved); statErr == nil {
		tracker.Record(resolved, newBytes, newInfo.ModTime())
	}

	lines := splitLinesForPreview(content)
	totalLines := len(lines)
	previewLines := lines
	if len(previewLines) > maxWritePreviewLines {
		previewLines = previewLines[:maxWritePreviewLines]
	}

	verb := "Created"
	if existed {
		verb = "Overwrote"
	}
	return Outcome{
		Content: fmt.Sprintf("%s %s (%d lines).", verb, resolved, totalLines),
		WritePreview: &WritePreview{
			Lines:      previewLines,
			TotalLines: totalLines,
		},
	}
}

func checkFreshnessErr(tracker *FileReadTracker, resolved string) string {
	fresh, err := tracker.CheckFreshness(resolved)
	if err != nil {
		return fmt.Sprintf("Error checking file state: %v", err)
	}
	switch fresh {
	case NotRead:
		return "File has not been read yet. Read it first before changing it."
	case Stale:
		return "File has been modified since read. Read it again before attempting to change it."
	default:
		return ""
	}
}

func splitLinesForPreview(content string) []string {
	if content == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(content, "\n")
	return strings.Split(trimmed, "\n")
}

func buildEditPreview(before, after string) *EditPreview {
	bLines := strings.Split(strings.TrimSuffix(before, "\n"), "\n")
	aLines := strings.Split(strings.TrimSuffix(after, "\n"), "\n")

	// Find common prefix and suffix to form a focused hunk with 2 lines of context.
	prefix := 0
	for prefix < len(bLines) && prefix < len(aLines) && bLines[prefix] == aLines[prefix] {
		prefix++
	}
	bSuffix := len(bLines)
	aSuffix := len(aLines)
	for bSuffix > prefix && aSuffix > prefix && bLines[bSuffix-1] == aLines[aSuffix-1] {
		bSuffix--
		aSuffix--
	}

	if prefix == len(bLines) && prefix == len(aLines) {
		return &EditPreview{}
	}

	ctxStart := max(0, prefix-2)
	bCtxEnd := min(len(bLines), bSuffix+2)
	aCtxEnd := min(len(aLines), aSuffix+2)

	hunk := DiffHunk{
		BeforeStart: ctxStart + 1,
		AfterStart:  ctxStart + 1,
	}
	for i := ctxStart; i < prefix; i++ {
		hunk.Lines = append(hunk.Lines, DiffLine{Kind: DiffContext, Text: bLines[i]})
	}
	for i := prefix; i < bSuffix; i++ {
		hunk.Lines = append(hunk.Lines, DiffLine{Kind: DiffRemoved, Text: bLines[i]})
	}
	for i := prefix; i < aSuffix; i++ {
		hunk.Lines = append(hunk.Lines, DiffLine{Kind: DiffAdded, Text: aLines[i]})
	}
	for i := bSuffix; i < bCtxEnd; i++ {
		hunk.Lines = append(hunk.Lines, DiffLine{Kind: DiffContext, Text: bLines[i]})
	}

	maxLine := max(bCtxEnd, aCtxEnd)
	return &EditPreview{
		Hunks:         []DiffHunk{hunk},
		MaxLineNumber: max(maxLine, 1),
	}
}

// SearchHistory searches the native shell history store.
func SearchHistory(query string, limit int, store *history.Store) Outcome {
	if store == nil {
		return Outcome{Content: "Shell history is unavailable.", IsError: true}
	}
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}
	entries, truncated, err := store.Search(query, limit)
	if err != nil {
		return Outcome{Content: fmt.Sprintf("History search failed: %v", err), IsError: true}
	}
	return Outcome{Content: history.FormatResults(entries, truncated)}
}

// LoadSkill loads and renders a named skill for the LLM.
func LoadSkill(ctx context.Context, name string, reg *skills.Registry, workDir string) Outcome {
	skill, ok := reg.Get(name)
	if !ok || skill.DisableModelInvocation {
		return Outcome{Content: fmt.Sprintf("Skill not found: %s", name), IsError: true}
	}
	rendered, err := skills.Render(ctx, skill, "", workDir)
	if err != nil {
		return Outcome{Content: fmt.Sprintf("Failed to load skill %s: %v", name, err), IsError: true}
	}
	return Outcome{Content: fmt.Sprintf("[Loaded skill: %s]\n\n%s", skill.Name, rendered)}
}
