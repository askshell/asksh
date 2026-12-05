package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

var (
	mdHeadingStyle    = lipgloss.NewStyle().Foreground(lipgloss.Cyan).Bold(true)
	mdCodeBlockStyle  = lipgloss.NewStyle().Foreground(lipgloss.Green)
	mdCodeInlineStyle = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	mdBoldStyle       = lipgloss.NewStyle().Bold(true)
	mdItalicStyle     = lipgloss.NewStyle().Italic(true)
)

// renderMarkdown formats a streaming markdown subset into ANSI-styled terminal text.
func renderMarkdown(src string, width int) string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")
	inCodeBlock := false
	out := make([]string, 0, len(lines))

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inCodeBlock = !inCodeBlock
			if inCodeBlock {
				lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				if lang != "" {
					out = append(out, lipgloss.NewStyle().Foreground(lipgloss.BrightBlack).Render("  ["+lang+"]"))
				}
			}
			continue
		}
		if inCodeBlock {
			out = append(out, "  "+mdCodeBlockStyle.Render(line))
			continue
		}

		if strings.HasPrefix(trimmed, "#") {
			level := 0
			for level < len(trimmed) && trimmed[level] == '#' {
				level++
			}
			if level > 0 && level <= 6 && (level == len(trimmed) || trimmed[level] == ' ') {
				heading := strings.TrimSpace(trimmed[level:])
				out = append(out, mdHeadingStyle.Render(heading))
				continue
			}
		}

		styled := renderInlineMarkdown(line)
		if width > 0 {
			styled = lipgloss.NewStyle().Width(width).Render(styled)
		}
		out = append(out, styled)
	}
	return strings.Join(out, "\n")
}

func renderInlineMarkdown(line string) string {
	var b strings.Builder
	i := 0
	for i < len(line) {
		switch {
		case line[i] == '`':
			end := strings.IndexByte(line[i+1:], '`')
			if end >= 0 {
				b.WriteString(mdCodeInlineStyle.Render(line[i+1 : i+1+end]))
				i += end + 2
				continue
			}
		case strings.HasPrefix(line[i:], "**"):
			end := strings.Index(line[i+2:], "**")
			if end > 0 {
				b.WriteString(mdBoldStyle.Render(line[i+2 : i+2+end]))
				i += end + 4
				continue
			}
		case line[i] == '*' && (i+1 < len(line) && line[i+1] != ' '):
			end := strings.IndexByte(line[i+1:], '*')
			if end > 0 {
				b.WriteString(mdItalicStyle.Render(line[i+1 : i+1+end]))
				i += end + 2
				continue
			}
		}
		b.WriteByte(line[i])
		i++
	}
	return b.String()
}
