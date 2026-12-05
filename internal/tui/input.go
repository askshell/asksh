package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const maxInputRows = 5

// editor is a compact multiline text input with word wrap and history recall.
type editor struct {
	lines       [][]rune
	row         int
	col         int
	scrollTop   int
	placeholder string
	history     []string
	histIdx     int // len(history) means editing fresh draft
	draft       string
}

func newEditor() editor {
	return editor{
		lines:       [][]rune{nil},
		placeholder: "Type a message...",
	}
}

func (e *editor) Value() string {
	parts := make([]string, len(e.lines))
	for i, l := range e.lines {
		parts[i] = string(l)
	}
	return strings.Join(parts, "\n")
}

func (e *editor) IsEmpty() bool {
	return len(e.lines) == 1 && len(e.lines[0]) == 0
}

func (e *editor) SetValue(s string) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	raw := strings.Split(s, "\n")
	e.lines = make([][]rune, len(raw))
	for i, line := range raw {
		e.lines[i] = []rune(line)
	}
	if len(e.lines) == 0 {
		e.lines = [][]rune{nil}
	}
	e.row = len(e.lines) - 1
	e.col = len(e.lines[e.row])
	e.scrollTop = 0
}

func (e *editor) Clear() {
	e.SetValue("")
	e.histIdx = len(e.history)
	e.draft = ""
}

func (e *editor) PushHistory(s string) {
	if s == "" {
		return
	}
	if len(e.history) == 0 || e.history[len(e.history)-1] != s {
		e.history = append(e.history, s)
	}
	e.histIdx = len(e.history)
	e.draft = ""
}

func (e *editor) InsertNewline() {
	cur := e.lines[e.row]
	before := append([]rune(nil), cur[:e.col]...)
	after := append([]rune(nil), cur[e.col:]...)
	e.lines[e.row] = before
	updated := make([][]rune, 0, len(e.lines)+1)
	updated = append(updated, e.lines[:e.row+1]...)
	updated = append(updated, after)
	updated = append(updated, e.lines[e.row+1:]...)
	e.lines = updated
	e.row++
	e.col = 0
}

func (e *editor) InsertString(s string) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	parts := strings.Split(s, "\n")
	for i, part := range parts {
		if i > 0 {
			e.InsertNewline()
		}
		runes := []rune(part)
		if len(runes) == 0 {
			continue
		}
		cur := e.lines[e.row]
		next := make([]rune, 0, len(cur)+len(runes))
		next = append(next, cur[:e.col]...)
		next = append(next, runes...)
		next = append(next, cur[e.col:]...)
		e.lines[e.row] = next
		e.col += len(runes)
	}
}

func (e *editor) HandleKey(msg tea.KeyPressMsg) {
	k := msg.Key()
	switch msg.String() {
	case "backspace":
		if e.col > 0 {
			cur := e.lines[e.row]
			e.lines[e.row] = append(cur[:e.col-1], cur[e.col:]...)
			e.col--
		} else if e.row > 0 {
			prevLen := len(e.lines[e.row-1])
			e.lines[e.row-1] = append(e.lines[e.row-1], e.lines[e.row]...)
			e.lines = append(e.lines[:e.row], e.lines[e.row+1:]...)
			e.row--
			e.col = prevLen
		}
	case "delete":
		cur := e.lines[e.row]
		if e.col < len(cur) {
			e.lines[e.row] = append(cur[:e.col], cur[e.col+1:]...)
		} else if e.row+1 < len(e.lines) {
			e.lines[e.row] = append(cur, e.lines[e.row+1]...)
			e.lines = append(e.lines[:e.row+1], e.lines[e.row+2:]...)
		}
	case "left":
		if e.col > 0 {
			e.col--
		} else if e.row > 0 {
			e.row--
			e.col = len(e.lines[e.row])
		}
	case "right":
		if e.col < len(e.lines[e.row]) {
			e.col++
		} else if e.row+1 < len(e.lines) {
			e.row++
			e.col = 0
		}
	case "up":
		if e.row > 0 {
			e.row--
			e.col = min(e.col, len(e.lines[e.row]))
		} else {
			e.recallPrev()
		}
	case "down":
		if e.row+1 < len(e.lines) {
			e.row++
			e.col = min(e.col, len(e.lines[e.row]))
		} else {
			e.recallNext()
		}
	case "home", "ctrl+a":
		e.col = 0
	case "end", "ctrl+e":
		e.col = len(e.lines[e.row])
	case "ctrl+u":
		e.lines[e.row] = append([]rune(nil), e.lines[e.row][e.col:]...)
		e.col = 0
	case "ctrl+k":
		e.lines[e.row] = append([]rune(nil), e.lines[e.row][:e.col]...)
	case "ctrl+w":
		e.deleteWordBackward()
	case "space":
		e.InsertString(" ")
	default:
		if k.Text != "" && (k.Mod == 0 || k.Mod == tea.ModShift) {
			e.InsertString(k.Text)
		}
	}
}

func (e *editor) deleteWordBackward() {
	if e.col == 0 {
		return
	}
	cur := e.lines[e.row]
	i := e.col
	for i > 0 && unicode.IsSpace(cur[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(cur[i-1]) {
		i--
	}
	e.lines[e.row] = append(cur[:i], cur[e.col:]...)
	e.col = i
}

func (e *editor) recallPrev() {
	if len(e.history) == 0 || e.histIdx == 0 {
		return
	}
	if e.histIdx == len(e.history) {
		e.draft = e.Value()
	}
	e.histIdx--
	e.SetValue(e.history[e.histIdx])
}

func (e *editor) recallNext() {
	if e.histIdx >= len(e.history) {
		return
	}
	e.histIdx++
	if e.histIdx == len(e.history) {
		e.SetValue(e.draft)
		return
	}
	e.SetValue(e.history[e.histIdx])
}

type wrappedLine struct {
	text       string
	cursorCol  int // -1 if cursor is not on this wrapped row
	hasCursor  bool
	cursorRune string
}

func (e *editor) Render(width int, active bool) string {
	if width < 8 {
		width = 8
	}
	if e.IsEmpty() {
		if !active {
			return ""
		}
		cursor := lipgloss.NewStyle().Reverse(true).Render(" ")
		ph := lipgloss.NewStyle().Foreground(lipgloss.BrightBlack).Italic(true).Render(e.placeholder)
		return cursor + ph
	}

	var rows []wrappedLine
	for rIdx, lineRunes := range e.lines {
		wrapped := wrapRunes(lineRunes, width-1, rIdx == e.row, e.col)
		rows = append(rows, wrapped...)
	}
	if len(rows) == 0 {
		rows = []wrappedLine{{}}
	}

	cursorRow := 0
	for i, wr := range rows {
		if wr.hasCursor {
			cursorRow = i
			break
		}
	}
	if cursorRow < e.scrollTop {
		e.scrollTop = cursorRow
	}
	if cursorRow >= e.scrollTop+maxInputRows {
		e.scrollTop = cursorRow - maxInputRows + 1
	}
	if e.scrollTop < 0 {
		e.scrollTop = 0
	}
	end := min(len(rows), e.scrollTop+maxInputRows)
	visible := rows[e.scrollTop:end]

	cursorStyle := lipgloss.NewStyle().Reverse(true)
	out := make([]string, len(visible))
	for i, wr := range visible {
		if !active || !wr.hasCursor {
			out[i] = wr.text
			continue
		}
		runes := []rune(wr.text)
		col := clampInt(wr.cursorCol, 0, len(runes))
		before := string(runes[:col])
		ch := " "
		after := ""
		if col < len(runes) {
			ch = string(runes[col])
			after = string(runes[col+1:])
		}
		out[i] = before + cursorStyle.Render(ch) + after
	}
	return strings.Join(out, "\n")
}

func wrapRunes(line []rune, width int, isCursorLine bool, cursorCol int) []wrappedLine {
	if width <= 1 {
		width = 1
	}
	if len(line) == 0 {
		return []wrappedLine{{text: "", cursorCol: 0, hasCursor: isCursorLine}}
	}

	var out []wrappedLine
	start := 0
	for start < len(line) {
		end := min(start+width, len(line))
		// Try word boundary break when wrapping mid-line.
		if end < len(line) {
			breakAt := end
			for breakAt > start && !unicode.IsSpace(line[breakAt-1]) {
				breakAt--
			}
			if breakAt > start {
				end = breakAt
			}
		}
		chunk := string(line[start:end])
		hasCur := isCursorLine && cursorCol >= start && (cursorCol < end || (end == len(line) && cursorCol == end))
		cCol := -1
		if hasCur {
			cCol = cursorCol - start
		}
		out = append(out, wrappedLine{
			text:      chunk,
			cursorCol: cCol,
			hasCursor: hasCur,
		})
		start = end
	}
	return out
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

var _ = utf8.RuneCountInString
