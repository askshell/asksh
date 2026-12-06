// Package memory stores and formats inspectable TOML key-value procedural memory.
package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	// ScopeProject identifies entries stored in a project's .asksh/memory.toml.
	ScopeProject = "project"
	// ScopeGlobal identifies entries stored in the user's global ~/.config/asksh/memory.toml.
	ScopeGlobal = "global"
	// DefaultPromptBudgetChars is used by FormatForPrompt when maxChars <= 0.
	DefaultPromptBudgetChars = 4000
)

// Entry represents a single procedural memory key-value entry.
type Entry struct {
	Key       string
	Value     string
	Scope     string
	UpdatedAt time.Time
}

type fileEntry struct {
	Value     string    `toml:"value"`
	UpdatedAt time.Time `toml:"updated_at"`
}

type memoryDoc struct {
	Entries map[string]fileEntry `toml:"entries"`
}

// Store holds layered global and project procedural memory entries.
type Store struct {
	mu          sync.RWMutex
	projectPath string
	globalPath  string
	project     map[string]Entry
	global      map[string]Entry
}

// Load reads globalPath and projectPath TOML memory files, with project entries overriding global entries on key collision.
func Load(projectPath, globalPath string) (*Store, error) {
	s := &Store{
		projectPath: projectPath,
		globalPath:  globalPath,
		project:     make(map[string]Entry),
		global:      make(map[string]Entry),
	}

	if globalPath != "" {
		entries, err := loadFile(globalPath, ScopeGlobal)
		if err != nil {
			return nil, err
		}
		s.global = entries
	}

	if projectPath != "" && filepath.Clean(projectPath) != filepath.Clean(globalPath) {
		entries, err := loadFile(projectPath, ScopeProject)
		if err != nil {
			return nil, err
		}
		s.project = entries
	}

	return s, nil
}

func loadFile(path, scope string) (map[string]Entry, error) {
	out := make(map[string]Entry)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if len(data) == 0 {
		return out, nil
	}

	var doc memoryDoc
	if err := toml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}

	for k, fe := range doc.Entries {
		out[k] = Entry{
			Key:       k,
			Value:     fe.Value,
			Scope:     scope,
			UpdatedAt: fe.UpdatedAt,
		}
	}
	return out, nil
}

// List returns all entries sorted by key, with project entries overriding global entries on collision.
func (s *Store) List() []Entry {
	if s == nil {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	merged := make(map[string]Entry, len(s.global)+len(s.project))
	for k, e := range s.global {
		merged[k] = e
	}
	for k, e := range s.project {
		merged[k] = e
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]Entry, 0, len(keys))
	for _, k := range keys {
		out = append(out, merged[k])
	}
	return out
}

// Get returns the effective entry for key, checking project scope before global scope.
func (s *Store) Get(key string) (Entry, bool) {
	if s == nil {
		return Entry{}, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if e, ok := s.project[key]; ok {
		return e, true
	}
	e, ok := s.global[key]
	return e, ok
}

// Set writes or updates key=value in filePath atomically and updates the in-memory store.
func (s *Store) Set(filePath, key, value string) error {
	if strings.TrimSpace(filePath) == "" {
		return errors.New("memory file path is required")
	}
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return errors.New("memory key is required")
	}

	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}

	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return fmt.Errorf("creating memory dir: %w", err)
	}

	doc, _, err := readDoc(filePath)
	if err != nil {
		return err
	}
	if doc.Entries == nil {
		doc.Entries = make(map[string]fileEntry)
	}

	now := time.Now().UTC().Truncate(time.Second)
	doc.Entries[cleanKey] = fileEntry{
		Value:     value,
		UpdatedAt: now,
	}

	if err := writeDocAtomic(filePath, doc); err != nil {
		return err
	}

	if s != nil {
		scope := s.scopeForPath(filePath)
		target := s.mapForScopeLocked(scope)
		target[cleanKey] = Entry{
			Key:       cleanKey,
			Value:     value,
			Scope:     scope,
			UpdatedAt: now,
		}
	}
	return nil
}

// Delete removes key from filePath atomically if present, returning whether the key existed.
func (s *Store) Delete(filePath, key string) (bool, error) {
	if strings.TrimSpace(filePath) == "" {
		return false, errors.New("memory file path is required")
	}
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return false, errors.New("memory key is required")
	}

	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}

	doc, exists, err := readDoc(filePath)
	if err != nil {
		return false, err
	}
	if !exists || len(doc.Entries) == 0 {
		return false, nil
	}
	if _, ok := doc.Entries[cleanKey]; !ok {
		return false, nil
	}

	delete(doc.Entries, cleanKey)
	if err := writeDocAtomic(filePath, doc); err != nil {
		return false, err
	}

	if s != nil {
		scope := s.scopeForPath(filePath)
		target := s.mapForScopeLocked(scope)
		delete(target, cleanKey)
	}
	return true, nil
}

func (s *Store) scopeForPath(filePath string) string {
	clean := filepath.Clean(filePath)
	if s.projectPath != "" && clean == filepath.Clean(s.projectPath) {
		return ScopeProject
	}
	if s.globalPath != "" && clean == filepath.Clean(s.globalPath) {
		return ScopeGlobal
	}
	if strings.Contains(filepath.ToSlash(clean), ".asksh/") {
		return ScopeProject
	}
	return ScopeGlobal
}

func (s *Store) mapForScopeLocked(scope string) map[string]Entry {
	if scope == ScopeProject {
		if s.project == nil {
			s.project = make(map[string]Entry)
		}
		return s.project
	}
	if s.global == nil {
		s.global = make(map[string]Entry)
	}
	return s.global
}

func readDoc(filePath string) (memoryDoc, bool, error) {
	var doc memoryDoc
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doc, false, nil
		}
		return doc, false, fmt.Errorf("reading %s: %w", filePath, err)
	}
	if len(data) == 0 {
		return doc, true, nil
	}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return doc, true, fmt.Errorf("parsing %s: %w", filePath, err)
	}
	return doc, true, nil
}

func writeDocAtomic(filePath string, doc memoryDoc) error {
	var buf strings.Builder
	enc := toml.NewEncoder(&buf)
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("encoding %s: %w", filePath, err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(filePath), ".memory-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.WriteString(buf.String()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filePath)
}

// FormatForPrompt renders procedural memory entries into a compact prompt section bounded by maxChars.
func (s *Store) FormatForPrompt(maxChars int) string {
	entries := s.List()
	if len(entries) == 0 {
		return ""
	}
	if maxChars <= 0 {
		maxChars = DefaultPromptBudgetChars
	}

	const header = "Procedural memory:\n"
	if maxChars <= len(header) {
		return clipUTF8Bytes(strings.TrimSuffix(header, "\n"), maxChars)
	}

	var b strings.Builder
	b.WriteString(header)

	included := 0
	for i, e := range entries {
		line := fmt.Sprintf("- [%s] %s: %s\n", e.Scope, e.Key, sanitizeValue(e.Value))
		if b.Len()+len(line) > maxChars {
			if included == 0 {
				avail := maxChars - b.Len()
				b.WriteString(clipUTF8Bytes(strings.TrimSuffix(line, "\n"), avail))
				return b.String()
			}
			remaining := len(entries) - i
			note := fmt.Sprintf("- ... (+%d more)\n", remaining)
			if b.Len()+len(note) <= maxChars {
				b.WriteString(note)
			}
			break
		}
		b.WriteString(line)
		included++
	}

	return strings.TrimRight(b.String(), "\n")
}

func sanitizeValue(v string) string {
	v = strings.ReplaceAll(v, "\r\n", "\n")
	v = strings.ReplaceAll(v, "\n", `\n`)
	return strings.TrimSpace(v)
}

func clipUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	if maxBytes <= len(ellipsis) {
		b := []byte(s)
		n := maxBytes
		for n > 0 && (b[n]&0xc0) == 0x80 {
			n--
		}
		return string(b[:n])
	}
	limit := maxBytes - len(ellipsis)
	b := []byte(s)
	n := limit
	for n > 0 && (b[n]&0xc0) == 0x80 {
		n--
	}
	return string(b[:n]) + ellipsis
}
