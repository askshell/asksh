// Package history reads and searches native shell history files (zsh, bash, fish).
package history

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rselbach/asksh/internal/paths"
)

const (
	defaultSearchLimit = 10
	maxSearchLimit     = 50
	clipCommandRunes   = 600
)

var (
	zshExtendedRe = regexp.MustCompile(`^: (\d+):\d+;(.*)$`)
	bashTsRe      = regexp.MustCompile(`^#(\d{9,12})$`)
)

// Entry represents a single command recorded in a shell history file.
type Entry struct {
	Command   string
	Timestamp time.Time
}

// Store provides read-only search over a native shell history file, caching parsed entries by stat.
type Store struct {
	path      string
	mu        sync.Mutex
	lastMod   time.Time
	lastSize  int64
	entries   []Entry
	hasCached bool
}

// NewStore returns a history Store backed by path.
func NewStore(path string) *Store {
	return &Store{path: path}
}

// Path returns the backing history file path.
func (s *Store) Path() string {
	return s.path
}

// LocateHistoryFile resolves the shell history file from an explicit override, $HISTFILE, or shell defaults.
func LocateHistoryFile(override, shellName string) string {
	if override != "" {
		expanded := paths.ExpandPath(override)
		if info, err := os.Stat(expanded); err == nil && !info.IsDir() {
			return expanded
		}
		return ""
	}

	if hf := strings.TrimSpace(os.Getenv("HISTFILE")); hf != "" {
		expanded := paths.ExpandPath(hf)
		if info, err := os.Stat(expanded); err == nil && !info.IsDir() {
			return expanded
		}
	}

	home, _ := os.UserHomeDir()
	candidates := defaultHistoryCandidates(shellName, home)
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

func defaultHistoryCandidates(shellName, home string) []string {
	var zshPath, bashPath, fishPath string
	if home != "" {
		zshPath = filepath.Join(home, ".zsh_history")
		bashPath = filepath.Join(home, ".bash_history")
	}
	if xdgData := os.Getenv("XDG_DATA_HOME"); xdgData != "" {
		fishPath = filepath.Join(paths.ExpandPath(xdgData), "fish", "fish_history")
	} else if home != "" {
		fishPath = filepath.Join(home, ".local", "share", "fish", "fish_history")
	}

	switch strings.ToLower(strings.TrimSpace(shellName)) {
	case "zsh":
		return []string{zshPath, bashPath, fishPath}
	case "bash":
		return []string{bashPath, zshPath, fishPath}
	case "fish":
		return []string{fishPath, zshPath, bashPath}
	default:
		return []string{zshPath, bashPath, fishPath}
	}
}

func (s *Store) loadEntries() ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.path == "" {
		return nil, os.ErrNotExist
	}
	info, err := os.Stat(s.path)
	if err != nil {
		return nil, err
	}
	if s.hasCached && info.ModTime().Equal(s.lastMod) && info.Size() == s.lastSize {
		return s.entries, nil
	}

	raw, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	parsed := parseHistoryBytes(s.path, raw)
	s.entries = parsed
	s.lastMod = info.ModTime()
	s.lastSize = info.Size()
	s.hasCached = true
	return parsed, nil
}

// Last returns the most recently recorded command, or nil if history is empty/unavailable.
func (s *Store) Last() (*Entry, error) {
	if s == nil {
		return nil, nil
	}
	entries, err := s.loadEntries()
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	last := entries[len(entries)-1]
	return &last, nil
}

// Search searches deduplicated shell history using smart-case substring matching followed by fuzzy ranking.
// Returns matching entries (newest/tightest first), whether results were truncated, and any read error.
func (s *Store) Search(query string, limit int) ([]Entry, bool, error) {
	if s == nil {
		return nil, false, os.ErrNotExist
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	entries, err := s.loadEntries()
	if err != nil {
		return nil, false, err
	}

	// Deduplicate keeping newest occurrence (iterate backwards).
	deduped := make([]Entry, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		cmd := entries[i].Command
		if cmd == "" {
			continue
		}
		if _, exists := seen[cmd]; exists {
			continue
		}
		seen[cmd] = struct{}{}
		deduped = append(deduped, entries[i])
	}

	terms := strings.Fields(query)
	if len(terms) == 0 {
		truncated := len(deduped) > limit
		if truncated {
			deduped = deduped[:limit]
		}
		return deduped, truncated, nil
	}

	var exact []scoredEntry
	var exactSet = make(map[string]struct{})
	for _, e := range deduped {
		if matchesAllTerms(e.Command, terms, false) {
			exact = append(exact, scoredEntry{
				entry: e,
				span:  fuzzySpan(terms, e.Command),
			})
			exactSet[e.Command] = struct{}{}
		}
	}
	sort.SliceStable(exact, func(i, j int) bool {
		return exact[i].span < exact[j].span
	})

	results := make([]Entry, 0, min(limit+1, len(deduped)))
	for _, se := range exact {
		results = append(results, se.entry)
		if len(results) >= limit+1 {
			break
		}
	}

	if len(results) < limit+1 {
		var fuzzy []scoredEntry
		for _, e := range deduped {
			if _, ok := exactSet[e.Command]; ok {
				continue
			}
			if matchesAllTerms(e.Command, terms, true) {
				fuzzy = append(fuzzy, scoredEntry{
					entry: e,
					span:  fuzzySpan(terms, e.Command),
				})
			}
		}
		sort.SliceStable(fuzzy, func(i, j int) bool {
			return fuzzy[i].span < fuzzy[j].span
		})
		for _, se := range fuzzy {
			results = append(results, se.entry)
			if len(results) >= limit+1 {
				break
			}
		}
	}

	truncated := len(results) > limit
	if truncated {
		results = results[:limit]
	}
	return results, truncated, nil
}

type scoredEntry struct {
	entry Entry
	span  int
}

func matchesAllTerms(cmd string, terms []string, fuzzy bool) bool {
	var lowerCmd string
	hasLower := false

	for _, term := range terms {
		caseSensitive := hasUpper(term)
		haystack := cmd
		needle := term
		if !caseSensitive {
			if !hasLower {
				lowerCmd = strings.ToLower(cmd)
				hasLower = true
			}
			haystack = lowerCmd
			needle = strings.ToLower(term)
		}

		if !fuzzy {
			if !strings.Contains(haystack, needle) {
				return false
			}
			continue
		}
		if !isSubsequence(needle, haystack) {
			return false
		}
	}
	return true
}

func hasUpper(s string) bool {
	for _, r := range s {
		if unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func isSubsequence(needle, haystack string) bool {
	if needle == "" {
		return true
	}
	nr := []rune(needle)
	ni := 0
	for _, hr := range haystack {
		if hr == nr[ni] {
			ni++
			if ni == len(nr) {
				return true
			}
		}
	}
	return false
}

func fuzzySpan(terms []string, cmd string) int {
	var queryRunes []rune
	for _, t := range terms {
		queryRunes = append(queryRunes, []rune(strings.ToLower(t))...)
	}
	if len(queryRunes) == 0 {
		return 0
	}
	cmdRunes := []rune(strings.ToLower(cmd))
	best := math.MaxInt

	for start := 0; start < len(cmdRunes); start++ {
		if cmdRunes[start] != queryRunes[0] {
			continue
		}
		qi := 1
		pos := start
		for qi < len(queryRunes) {
			pos++
			if pos >= len(cmdRunes) {
				break
			}
			if cmdRunes[pos] == queryRunes[qi] {
				qi++
			}
		}
		if qi == len(queryRunes) {
			span := pos - start + 1
			if span < best {
				best = span
			}
		}
	}
	return best
}

// FormatLast formats a single history entry for prompt context.
func FormatLast(e *Entry) string {
	if e == nil {
		return ""
	}
	if e.Timestamp.IsZero() {
		return fmt.Sprintf("`%s`", clipCommand(e.Command))
	}
	return fmt.Sprintf("`%s` [%s]", clipCommand(e.Command), e.Timestamp.Local().Format("2006-01-02 15:04:05"))
}

// FormatResults formats search results for the shell_history tool output.
func FormatResults(entries []Entry, truncated bool) string {
	if len(entries) == 0 {
		return "No matching commands found in shell history."
	}
	var b strings.Builder
	for i, e := range entries {
		fmt.Fprintf(&b, "## #%d:\n`%s`\n", i+1, clipCommand(e.Command))
		if !e.Timestamp.IsZero() {
			fmt.Fprintf(&b, "[%s]\n", e.Timestamp.Local().Format("2006-01-02 15:04:05"))
		}
		b.WriteByte('\n')
	}
	if truncated {
		b.WriteString("… more matches exist; refine the query or increase limit.")
	}
	return strings.TrimSpace(b.String())
}

func clipCommand(cmd string) string {
	runes := []rune(cmd)
	if len(runes) <= clipCommandRunes {
		return cmd
	}
	return fmt.Sprintf("%s… [+%d chars]", string(runes[:clipCommandRunes]), len(runes)-clipCommandRunes)
}

func parseHistoryBytes(path string, raw []byte) []Entry {
	base := strings.ToLower(filepath.Base(path))
	if strings.Contains(base, "fish") || looksLikeFishHistory(raw) {
		return parseFishHistory(raw)
	}
	if strings.Contains(base, "zsh") {
		return parseZshHistory(raw)
	}
	if strings.Contains(base, "bash") {
		return parseBashHistory(raw)
	}
	// Heuristic fallback if overridden to a custom filename.
	if bytes.Contains(raw, []byte{0x83}) || bytes.HasPrefix(bytes.TrimSpace(raw), []byte(": ")) {
		return parseZshHistory(raw)
	}
	return parseBashHistory(raw)
}

func looksLikeFishHistory(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.HasPrefix(trimmed, []byte("- cmd: "))
}

// unmetaZsh decodes zsh's metafication encoding (0x83 followed by b^0x20) and replaces invalid UTF-8.
func unmetaZsh(b []byte) string {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == 0x83 && i+1 < len(b) {
			i++
			out = append(out, b[i]^0x20)
			continue
		}
		out = append(out, b[i])
	}
	return strings.ToValidUTF8(string(out), "\uFFFD")
}

func parseZshHistory(raw []byte) []Entry {
	text := unmetaZsh(raw)
	lines := strings.Split(text, "\n")

	var entries []Entry
	var cur *Entry

	flush := func() {
		if cur != nil {
			cur.Command = strings.TrimSpace(cur.Command)
			if cur.Command != "" {
				entries = append(entries, *cur)
			}
			cur = nil
		}
	}

	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if cur != nil {
			continues := strings.HasSuffix(line, "\\")
			part := strings.TrimSuffix(line, "\\")
			cur.Command += "\n" + part
			if !continues {
				flush()
			}
			continue
		}

		if line == "" {
			continue
		}

		if m := zshExtendedRe.FindStringSubmatch(line); m != nil {
			tsSec, _ := strconv.ParseInt(m[1], 10, 64)
			var ts time.Time
			if tsSec > 0 {
				ts = time.Unix(tsSec, 0)
			}
			cmdPart := m[2]
			continues := strings.HasSuffix(cmdPart, "\\")
			if continues {
				cmdPart = strings.TrimSuffix(cmdPart, "\\")
			}
			cur = &Entry{Command: cmdPart, Timestamp: ts}
			if !continues {
				flush()
			}
			continue
		}

		continues := strings.HasSuffix(line, "\\")
		cmdPart := strings.TrimSuffix(line, "\\")
		cur = &Entry{Command: cmdPart}
		if !continues {
			flush()
		}
	}
	flush()
	return entries
}

func parseBashHistory(raw []byte) []Entry {
	text := strings.ToValidUTF8(string(raw), "\uFFFD")
	lines := strings.Split(text, "\n")

	var entries []Entry
	var pendingTS time.Time

	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if m := bashTsRe.FindStringSubmatch(line); m != nil {
			if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil && sec > 0 {
				pendingTS = time.Unix(sec, 0)
				continue
			}
		}
		cmd := strings.TrimSpace(line)
		if cmd == "" {
			pendingTS = time.Time{}
			continue
		}
		entries = append(entries, Entry{
			Command:   cmd,
			Timestamp: pendingTS,
		})
		pendingTS = time.Time{}
	}
	return entries
}

func parseFishHistory(raw []byte) []Entry {
	text := strings.ToValidUTF8(string(raw), "\uFFFD")
	lines := strings.Split(text, "\n")

	var entries []Entry
	var cur *Entry
	flush := func() {
		if cur != nil && strings.TrimSpace(cur.Command) != "" {
			entries = append(entries, *cur)
		}
		cur = nil
	}

	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if after, ok := strings.CutPrefix(line, "- cmd: "); ok {
			flush()
			cur = &Entry{Command: unescapeFishCmd(after)}
			continue
		}
		if cur != nil {
			trimmed := strings.TrimSpace(line)
			if after, ok := strings.CutPrefix(trimmed, "when: "); ok {
				if sec, err := strconv.ParseInt(strings.TrimSpace(after), 10, 64); err == nil && sec > 0 {
					cur.Timestamp = time.Unix(sec, 0)
				}
			}
		}
	}
	flush()
	return entries
}

func unescapeFishCmd(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case '\\':
				b.WriteByte('\\')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size - 1
	}
	return b.String()
}

// Keep slices import used only if needed by callers or future sorting helpers.
var _ = slices.Clone[[]Entry]
