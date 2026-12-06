package session

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	defaultSearchLimit = 50
	maxPreviewRunes    = 120
	maxSnippetRunes    = 160
)

// SearchHit describes a matching event from Store.Search.
type SearchHit struct {
	SessionID string
	Kind      string
	Snippet   string
	CWD       string
	EventID   int64
	CreatedAt time.Time
}

type eventPayload struct {
	Kind      string `json:"kind"`
	Content   string `json:"content"`
	ToolID    string `json:"tool_id"`
	ToolName  string `json:"tool_name"`
	ToolArgs  string `json:"tool_args"`
	IsError   bool   `json:"is_error"`
	SkillName string `json:"skill_name"`
	SkillArgs string `json:"skill_args"`
	Command   string `json:"command"`
}

type suggestedCommandArgs struct {
	Command     string `json:"command"`
	Description string `json:"description"`
	Danger      string `json:"danger"`
	Confidence  string `json:"confidence"`
}

type shellCommandArgs struct {
	Command string `json:"command"`
	Dir     string `json:"dir"`
}

// Search queries indexed session events using FTS5 MATCH with safe escaping and a LIKE fallback.
func (s *Store) Search(query string, limit int) ([]SearchHit, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}

	if ftsQuery := buildFTSQuery(trimmed); ftsQuery != "" {
		hits, err := s.searchFTS(ftsQuery, limit)
		if err == nil {
			return hits, nil
		}
	}
	return s.searchLike(trimmed, limit)
}

func (s *Store) searchFTS(ftsQuery string, limit int) ([]SearchHit, error) {
	rows, err := s.db.Query(
		`SELECT events_fts.session_id, events_fts.event_id, events_fts.kind,
		        snippet(events_fts, 3, '', '', '...', 24), sessions.cwd, events.created_at
		 FROM events_fts
		 JOIN events ON events.id = events_fts.event_id
		 JOIN sessions ON sessions.id = events_fts.session_id
		 WHERE events_fts MATCH ?
		 ORDER BY bm25(events_fts), events.created_at DESC, events.id DESC
		 LIMIT ?`,
		ftsQuery, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("fts search: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	return scanSearchHits(rows)
}

func (s *Store) searchLike(query string, limit int) ([]SearchHit, error) {
	escaped := escapeLikePattern(query)
	rows, err := s.db.Query(
		`SELECT events_fts.session_id, events_fts.event_id, events_fts.kind,
		        events_fts.text, sessions.cwd, events.created_at
		 FROM events_fts
		 JOIN events ON events.id = events_fts.event_id
		 JOIN sessions ON sessions.id = events_fts.session_id
		 WHERE events_fts.text LIKE ? ESCAPE '\'
		 ORDER BY events.created_at DESC, events.id DESC
		 LIMIT ?`,
		"%"+escaped+"%", limit,
	)
	if err != nil {
		return nil, fmt.Errorf("like search: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	hits, err := scanSearchHits(rows)
	if err != nil {
		return nil, err
	}
	for i := range hits {
		hits[i].Snippet = clipMatchSnippet(hits[i].Snippet, query, maxSnippetRunes)
	}
	return hits, nil
}

func scanSearchHits(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}) ([]SearchHit, error) {
	var hits []SearchHit
	for rows.Next() {
		var (
			hit       SearchHit
			createdAt int64
		)
		if err := rows.Scan(&hit.SessionID, &hit.EventID, &hit.Kind, &hit.Snippet, &hit.CWD, &createdAt); err != nil {
			return nil, fmt.Errorf("scanning search hit: %w", err)
		}
		hit.CreatedAt = time.Unix(createdAt, 0)
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// buildFTSQuery quotes each whitespace-delimited term containing word runes so FTS5 operators/punctuation cannot fail parsing.
func buildFTSQuery(raw string) string {
	fields := strings.Fields(raw)
	var terms []string
	for _, f := range fields {
		if !hasWordRune(f) {
			continue
		}
		quoted := strings.ReplaceAll(f, `"`, `""`)
		terms = append(terms, `"`+quoted+`"`)
	}
	return strings.Join(terms, " ")
}

func hasWordRune(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func clipMatchSnippet(text, query string, maxRunes int) string {
	normalized := strings.Join(strings.Fields(text), " ")
	if normalized == "" {
		return ""
	}
	runes := []rune(normalized)
	if len(runes) <= maxRunes {
		return normalized
	}

	lowerText := strings.ToLower(normalized)
	lowerQuery := strings.ToLower(query)
	byteIdx := strings.Index(lowerText, lowerQuery)
	if byteIdx < 0 {
		return clipRunes(normalized, maxRunes)
	}

	runeIdx := len([]rune(normalized[:byteIdx]))
	start := runeIdx - maxRunes/3
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-maxRunes)
	}

	var b strings.Builder
	if start > 0 {
		b.WriteString("...")
	}
	b.WriteString(string(runes[start:end]))
	if end < len(runes) {
		b.WriteString("...")
	}
	return b.String()
}

// extractSearchText pulls searchable prose, tool names/args, skills, and commands from an event payload.
func extractSearchText(kind, payload string) string {
	var ev eventPayload
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return strings.TrimSpace(payload)
	}

	var parts []string
	appendNonEmpty := func(s string) {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}

	appendNonEmpty(ev.Content)
	appendNonEmpty(ev.Command)
	appendNonEmpty(ev.SkillName)
	appendNonEmpty(ev.SkillArgs)
	appendNonEmpty(ev.ToolName)
	appendNonEmpty(extractToolArgsText(ev.ToolArgs))

	return strings.Join(parts, " ")
}

func extractToolArgsText(toolArgs string) string {
	trimmed := strings.TrimSpace(toolArgs)
	if trimmed == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return trimmed
	}
	var vals []string
	appendJSONStrings(&vals, obj)
	if len(vals) == 0 {
		return trimmed
	}
	return strings.Join(vals, " ")
}

func appendJSONStrings(dst *[]string, v any) {
	switch val := v.(type) {
	case string:
		if s := strings.TrimSpace(val); s != "" {
			*dst = append(*dst, s)
		}
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			appendJSONStrings(dst, val[k])
		}
	case []any:
		for _, item := range val {
			appendJSONStrings(dst, item)
		}
	}
}

func extractUserPreview(payload string) string {
	if strings.TrimSpace(payload) == "" {
		return ""
	}
	text := payload
	var ev eventPayload
	if err := json.Unmarshal([]byte(payload), &ev); err == nil {
		text = ev.Content
	}
	normalized := strings.Join(strings.Fields(text), " ")
	return clipRunes(normalized, maxPreviewRunes)
}

func clipRunes(s string, maxLen int) string {
	runes := []rune(s)
	if maxLen <= 0 || len(runes) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}

// ExportMarkdown formats the session and its events as a readable Markdown transcript.
func (s *Store) ExportMarkdown(sessionID string) (string, error) {
	sess, err := s.GetSession(sessionID)
	if err != nil {
		return "", err
	}
	if sess == nil {
		return "", fmt.Errorf("session %q not found", sessionID)
	}
	events, err := s.LoadEvents(sessionID)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Session %s\n\n", sess.ID)
	fmt.Fprintf(&b, "- **CWD**: `%s`\n", sess.CWD)
	if sess.VCSRoot != "" {
		fmt.Fprintf(&b, "- **VCS Root**: `%s`\n", sess.VCSRoot)
	}
	fmt.Fprintf(&b, "- **Created**: %s\n", sess.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Updated**: %s\n\n", sess.UpdatedAt.UTC().Format(time.RFC3339))

	if len(events) == 0 {
		b.WriteString("_No events recorded._\n")
		return b.String(), nil
	}

	for _, stored := range events {
		writeMarkdownEvent(&b, stored)
	}
	return b.String(), nil
}

func writeMarkdownEvent(b *strings.Builder, stored StoredEvent) {
	var ev eventPayload
	if err := json.Unmarshal([]byte(stored.Payload), &ev); err != nil {
		fmt.Fprintf(b, "## %s\n\n%s\n\n", stored.Kind, stored.Payload)
		return
	}

	switch stored.Kind {
	case "user":
		fmt.Fprintf(b, "## User\n\n%s\n\n", ev.Content)
	case "text":
		fmt.Fprintf(b, "## Assistant\n\n%s\n\n", ev.Content)
	case "skill":
		title := "/" + ev.SkillName
		if ev.SkillArgs != "" {
			title += " " + ev.SkillArgs
		}
		fmt.Fprintf(b, "## Skill: `%s`\n\n%s\n\n", title, ev.Content)
	case "tool_call":
		writeMarkdownToolCall(b, ev)
	case "tool_result":
		label := ev.ToolName
		if ev.IsError {
			label += " (error)"
		}
		fmt.Fprintf(b, "### Tool Result: `%s`\n\n```\n%s\n```\n\n", label, ev.Content)
	case "system_context":
		if strings.TrimSpace(ev.Content) != "" {
			fmt.Fprintf(b, "> **System Context**: %s\n\n", ev.Content)
		}
	case "out_of_band":
		if strings.TrimSpace(ev.Content) != "" {
			fmt.Fprintf(b, "> **Note**: %s\n\n", ev.Content)
		}
	default:
		fmt.Fprintf(b, "## %s\n\n%s\n\n", stored.Kind, stored.Payload)
	}
}

func writeMarkdownToolCall(b *strings.Builder, ev eventPayload) {
	if ev.ToolName == "suggest_command" {
		var sc suggestedCommandArgs
		if err := json.Unmarshal([]byte(ev.ToolArgs), &sc); err == nil && strings.TrimSpace(sc.Command) != "" {
			b.WriteString("### Suggested Command\n\n")
			if sc.Description != "" {
				fmt.Fprintf(b, "%s\n\n", sc.Description)
			}
			if sc.Danger != "" {
				fmt.Fprintf(b, "- **Danger**: %s\n\n", sc.Danger)
			}
			fmt.Fprintf(b, "```bash\n%s\n```\n\n", sc.Command)
			return
		}
	}

	fmt.Fprintf(b, "### Tool Call: `%s`\n\n", ev.ToolName)
	if strings.TrimSpace(ev.ToolArgs) != "" {
		fmt.Fprintf(b, "```json\n%s\n```\n\n", ev.ToolArgs)
	}
}

// ExportShellScript formats suggested commands and executed shell commands from the session as a bash script.
func (s *Store) ExportShellScript(sessionID string) (string, error) {
	sess, err := s.GetSession(sessionID)
	if err != nil {
		return "", err
	}
	if sess == nil {
		return "", fmt.Errorf("session %q not found", sessionID)
	}
	events, err := s.LoadEvents(sessionID)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	fmt.Fprintf(&b, "# Session: %s\n", sess.ID)
	fmt.Fprintf(&b, "# CWD: %s\n", sess.CWD)

	count := 0
	for _, stored := range events {
		var ev eventPayload
		if err := json.Unmarshal([]byte(stored.Payload), &ev); err != nil {
			continue
		}
		if written := writeScriptCommand(&b, stored.Kind, ev); written {
			count++
		}
	}

	if count == 0 {
		b.WriteString("\n# No commands found in session.\n")
	}
	return b.String(), nil
}

func writeScriptCommand(b *strings.Builder, kind string, ev eventPayload) bool {
	if kind == "tool_call" {
		switch ev.ToolName {
		case "suggest_command":
			var sc suggestedCommandArgs
			if err := json.Unmarshal([]byte(ev.ToolArgs), &sc); err != nil || strings.TrimSpace(sc.Command) == "" {
				return false
			}
			b.WriteString("\n# Suggested command")
			if sc.Danger != "" {
				fmt.Fprintf(b, " (danger: %s)", sc.Danger)
			}
			if sc.Description != "" {
				fmt.Fprintf(b, ": %s", strings.Join(strings.Fields(sc.Description), " "))
			}
			b.WriteByte('\n')
			b.WriteString(strings.TrimSpace(sc.Command))
			b.WriteByte('\n')
			return true

		case "execute_shell_command":
			var sh shellCommandArgs
			if err := json.Unmarshal([]byte(ev.ToolArgs), &sh); err != nil || strings.TrimSpace(sh.Command) == "" {
				return false
			}
			b.WriteString("\n# Executed command")
			if sh.Dir != "" {
				fmt.Fprintf(b, " (dir: %s)", sh.Dir)
			}
			b.WriteByte('\n')
			b.WriteString(strings.TrimSpace(sh.Command))
			b.WriteByte('\n')
			return true
		}
	}

	if strings.TrimSpace(ev.Command) != "" {
		b.WriteString("\n# Command\n")
		b.WriteString(strings.TrimSpace(ev.Command))
		b.WriteByte('\n')
		return true
	}
	return false
}
