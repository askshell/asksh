package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/paths"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/plan"
	"github.com/rselbach/asksh/internal/sandbox"
	"github.com/rselbach/asksh/internal/tools"
)

var (
	youBadgeStyle    = lipgloss.NewStyle().Foreground(lipgloss.Cyan).Bold(true).Reverse(true)
	agentBadgeStyle  = lipgloss.NewStyle().Foreground(lipgloss.Yellow).Bold(true).Reverse(true)
	sysBadgeStyle    = lipgloss.NewStyle().Foreground(lipgloss.Blue).Bold(true).Reverse(true)
	dimStyle         = lipgloss.NewStyle().Foreground(lipgloss.BrightBlack)
	yellowStyle      = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	greenStyle       = lipgloss.NewStyle().Foreground(lipgloss.Green)
	redStyle         = lipgloss.NewStyle().Foreground(lipgloss.Red)
	cyanStyle        = lipgloss.NewStyle().Foreground(lipgloss.Cyan)
	blueStyle        = lipgloss.NewStyle().Foreground(lipgloss.Blue)
	boldGreenStyle   = lipgloss.NewStyle().Foreground(lipgloss.Green).Bold(true)
	boldRedStyle     = lipgloss.NewStyle().Foreground(lipgloss.Red).Bold(true)
	boldYellowStyle  = lipgloss.NewStyle().Foreground(lipgloss.Yellow).Bold(true)
	boldBlueStyle    = lipgloss.NewStyle().Foreground(lipgloss.Blue).Bold(true)
	boxBorderStyle   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.BrightBlack).Padding(0, 1)
	promptPanelStyle = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Yellow).Padding(0, 1)
)

type turnKind int

const (
	turnUser turnKind = iota
	turnAgent
	turnSystem
)

type uiTurn struct {
	kind   turnKind
	events []agent.ConversationEvent
}

func buildTurns(events []agent.ConversationEvent, streamingText string, pendingTools []agent.PendingToolCall) []uiTurn {
	var turns []uiTurn
	var cur *uiTurn

	flush := func() {
		if cur != nil && len(cur.events) > 0 {
			turns = append(turns, *cur)
		}
		cur = nil
	}
	ensureKind := func(k turnKind) {
		if cur == nil || cur.kind != k {
			flush()
			cur = &uiTurn{kind: k}
		}
	}

	resultByID := make(map[string]agent.ConversationEvent)
	for _, ev := range events {
		if ev.Kind == agent.EventToolResult {
			resultByID[ev.ToolID] = ev
		}
	}
	_ = resultByID

	for _, ev := range events {
		switch ev.Kind {
		case agent.EventUserMessage:
			ensureKind(turnUser)
			cur.events = append(cur.events, ev)
		case agent.EventSkillInvocation:
			ensureKind(turnUser)
			display := "/" + ev.SkillName
			if ev.SkillArgs != "" {
				display += " " + ev.SkillArgs
			}
			cur.events = append(cur.events, agent.ConversationEvent{
				Kind:    agent.EventUserMessage,
				Content: display,
			})
		case agent.EventAssistantText:
			if strings.TrimSpace(ev.Content) == "" {
				continue
			}
			ensureKind(turnAgent)
			cur.events = append(cur.events, ev)
		case agent.EventToolCall:
			ensureKind(turnAgent)
			cur.events = append(cur.events, ev)
		case agent.EventOutOfBand:
			ensureKind(turnSystem)
			cur.events = append(cur.events, ev)
		case agent.EventSystemContext, agent.EventToolResult:
			// Tool results are paired onto their ToolCall during rendering.
		}
	}

	if streamingText != "" {
		ensureKind(turnAgent)
		cur.events = append(cur.events, agent.ConversationEvent{
			Kind:    agent.EventAssistantText,
			Content: streamingText,
		})
	}
	_ = pendingTools
	flush()
	return turns
}

func renderTurns(
	events []agent.ConversationEvent,
	streamingText string,
	pendingTools []agent.PendingToolCall,
	width int,
	spinnerFrame string,
	statusLabel string,
	showSpinner bool,
) string {
	resultByID := make(map[string]agent.ConversationEvent)
	for _, ev := range events {
		if ev.Kind == agent.EventToolResult {
			resultByID[ev.ToolID] = ev
		}
	}
	livePreviewByID := make(map[string]agent.PendingToolCall)
	for _, pt := range pendingTools {
		livePreviewByID[pt.ID] = pt
	}

	turns := buildTurns(events, streamingText, pendingTools)
	contentWidth := max(20, width-4)
	blocks := make([]string, 0, len(turns))

	for tIdx, turn := range turns {
		var b strings.Builder
		switch turn.kind {
		case turnUser:
			b.WriteString(youBadgeStyle.Render(" You "))
			for _, ev := range turn.events {
				b.WriteByte('\n')
				b.WriteString(indentLines(ev.Content, "  "))
			}

		case turnSystem:
			b.WriteString(sysBadgeStyle.Render(" System "))
			for _, ev := range turn.events {
				b.WriteByte('\n')
				b.WriteString(indentLines(renderMarkdown(ev.Content, contentWidth), "  "))
			}

		case turnAgent:
			b.WriteString(agentBadgeStyle.Render(" asksh "))
			renderedParts := renderAgentEvents(turn.events, resultByID, livePreviewByID, contentWidth, spinnerFrame)
			for _, part := range renderedParts {
				if part == "" {
					continue
				}
				b.WriteString("\n")
				b.WriteString(part)
			}
			if showSpinner && tIdx == len(turns)-1 {
				b.WriteString("\n\n  ")
				b.WriteString(boldYellowStyle.Render(spinnerFrame))
				if statusLabel != "" {
					b.WriteString(" " + dimStyle.Render(statusLabel))
				}
			}
		}
		blocks = append(blocks, b.String())
	}

	if showSpinner && (len(turns) == 0 || turns[len(turns)-1].kind != turnAgent) {
		var b strings.Builder
		b.WriteString(agentBadgeStyle.Render(" asksh "))
		b.WriteString("\n\n  ")
		b.WriteString(boldYellowStyle.Render(spinnerFrame))
		if statusLabel != "" {
			b.WriteString(" " + dimStyle.Render(statusLabel))
		}
		blocks = append(blocks, b.String())
	}

	return strings.Join(blocks, "\n\n")
}

func renderAgentEvents(
	events []agent.ConversationEvent,
	results map[string]agent.ConversationEvent,
	live map[string]agent.PendingToolCall,
	width int,
	spinnerFrame string,
) []string {
	var parts []string
	i := 0
	for i < len(events) {
		ev := events[i]
		if ev.Kind == agent.EventAssistantText {
			parts = append(parts, indentLines(renderMarkdown(ev.Content, width), "  "))
			i++
			continue
		}
		if ev.Kind != agent.EventToolCall {
			i++
			continue
		}

		if sc, ok := ev.AsSuggestedCommand(); ok {
			parts = append(parts, renderSuggestedCommand(sc))
			i++
			continue
		}

		if p, ok := ev.AsProposedPlan(); ok {
			parts = append(parts, indentLines(p.FormatSummary(), "  "))
			i++
			continue
		}

		// Group consecutive read_file or shell_history calls.
		if ev.ToolName == "read_file" || ev.ToolName == "shell_history" {
			groupName := ev.ToolName
			var group []agent.ConversationEvent
			for i < len(events) && events[i].Kind == agent.EventToolCall && events[i].ToolName == groupName {
				group = append(group, events[i])
				i++
			}
			parts = append(parts, renderToolGroup(groupName, group, results, spinnerFrame))
			continue
		}

		parts = append(parts, renderSingleToolCall(ev, results[ev.ToolID], live[ev.ToolID], spinnerFrame))
		i++
	}
	return parts
}

func renderToolGroup(
	kind string,
	calls []agent.ConversationEvent,
	results map[string]agent.ConversationEvent,
	spinnerFrame string,
) string {
	anyPending := false
	for _, c := range calls {
		if _, ok := results[c.ToolID]; !ok {
			anyPending = true
			break
		}
	}

	var header string
	if kind == "read_file" {
		if len(calls) == 1 {
			header = "Read 1 file"
		} else {
			header = fmt.Sprintf("Read %d files", len(calls))
		}
	} else {
		header = "Searched shell history:"
	}

	var b strings.Builder
	if anyPending {
		b.WriteString("  " + yellowStyle.Render(spinnerFrame+" "+header))
	} else {
		b.WriteString("  " + greenStyle.Render(header))
	}

	start := max(0, len(calls)-5)
	for idx, c := range calls[start:] {
		res, done := results[c.ToolID]
		prefix := "  "
		if idx == 0 {
			prefix = "└ "
		}
		mark := "  "
		if done {
			if res.IsError {
				mark = redStyle.Render("✗ ")
			} else {
				mark = greenStyle.Render("✓ ")
			}
		}
		label := extractToolSummaryArg(kind, c.ToolArgs)
		b.WriteString("\n  " + dimStyle.Render(prefix) + mark + label)
	}
	return b.String()
}

func extractToolSummaryArg(toolName, argsJSON string) string {
	var m map[string]any
	_ = json.Unmarshal([]byte(argsJSON), &m)
	switch toolName {
	case "read_file", "edit_file", "write_file":
		if p, ok := m["file_path"].(string); ok {
			return paths.DisplayFromHome(p)
		}
	case "shell_history":
		if q, ok := m["query"].(string); ok && strings.TrimSpace(q) != "" {
			return q
		}
		return "recent commands"
	case "execute_shell_command":
		if c, ok := m["command"].(string); ok {
			return c
		}
	case "load_skill":
		if n, ok := m["name"].(string); ok {
			return n
		}
	}
	return toolName
}

func renderSingleToolCall(
	call agent.ConversationEvent,
	res agent.ConversationEvent,
	live agent.PendingToolCall,
	spinnerFrame string,
) string {
	done := res.ToolID != ""
	subject := extractToolSummaryArg(call.ToolName, call.ToolArgs)

	switch call.ToolName {
	case "execute_shell_command":
		var b strings.Builder
		if !done {
			b.WriteString("  " + yellowStyle.Render(spinnerFrame+" Running: "+subject))
			if len(live.ShellLines) > 0 {
				b.WriteString("\n" + renderShellLines(live.ShellLines))
				b.WriteString("\n  " + dimStyle.Render("[Ctrl+C] Interrupt"))
			}
			return b.String()
		}
		if res.IsError && res.ExitCode == nil {
			return "  " + redStyle.Render("✗ "+subject+": "+errorLabel(res.Content))
		}
		b.WriteString("  " + greenStyle.Render("✓ Ran: "+subject))
		if len(res.ShellPreview) > 0 {
			b.WriteString("\n" + renderShellLines(res.ShellPreview))
		}
		if res.Interrupted != "" {
			b.WriteString("\n  " + boldRedStyle.Render(res.Interrupted))
		} else if res.ExitCode != nil {
			if *res.ExitCode == 0 {
				b.WriteString("\n  " + greenStyle.Render("Exit code: 0"))
			} else {
				b.WriteString("\n  " + redStyle.Render(fmt.Sprintf("Exit code: %d", *res.ExitCode)))
			}
		}
		return b.String()

	case "edit_file":
		if !done {
			return "  " + yellowStyle.Render(spinnerFrame+" Editing: "+subject)
		}
		if res.IsError {
			return "  " + redStyle.Render("✗ Edit "+subject+": "+errorLabel(res.Content))
		}
		var b strings.Builder
		b.WriteString("  " + greenStyle.Render("✓ Edited: "+subject))
		if res.EditPreview != nil {
			for _, h := range res.EditPreview.Hunks {
				bLine := h.BeforeStart
				aLine := h.AfterStart
				for _, dl := range h.Lines {
					switch dl.Kind {
					case tools.DiffContext:
						b.WriteString("\n    " + dimStyle.Render(fmt.Sprintf("%3d  %s", aLine, dl.Text)))
						bLine++
						aLine++
					case tools.DiffRemoved:
						b.WriteString("\n    " + redStyle.Render(fmt.Sprintf("%3d -%s", bLine, dl.Text)))
						bLine++
					case tools.DiffAdded:
						b.WriteString("\n    " + greenStyle.Render(fmt.Sprintf("%3d +%s", aLine, dl.Text)))
						aLine++
					}
				}
			}
		}
		return b.String()

	case "write_file":
		if !done {
			return "  " + yellowStyle.Render(spinnerFrame+" Writing: "+subject)
		}
		if res.IsError {
			return "  " + redStyle.Render("✗ Write "+subject+": "+errorLabel(res.Content))
		}
		var b strings.Builder
		lineInfo := ""
		if res.WritePreview != nil {
			lineInfo = fmt.Sprintf(" (%d lines)", res.WritePreview.TotalLines)
		}
		b.WriteString("  " + greenStyle.Render("✓ Wrote: "+subject+lineInfo))
		if res.WritePreview != nil {
			for idx, l := range res.WritePreview.Lines {
				b.WriteString("\n    " + dimStyle.Render(fmt.Sprintf("%3d %s", idx+1, l)))
			}
			if rem := res.WritePreview.TotalLines - len(res.WritePreview.Lines); rem > 0 {
				b.WriteString("\n    " + dimStyle.Render(fmt.Sprintf("... +%d more lines", rem)))
			}
		}
		return b.String()

	default:
		if !done {
			return "  " + yellowStyle.Render(spinnerFrame+" Running: "+call.ToolName)
		}
		if res.IsError {
			return "  " + redStyle.Render("✗ "+call.ToolName+": "+errorLabel(res.Content))
		}
		return "  " + greenStyle.Render("✓ Ran: "+call.ToolName)
	}
}

func renderShellLines(lines []string) string {
	tail := lines
	if len(tail) > 5 {
		tail = tail[len(tail)-5:]
	}
	var b strings.Builder
	for i, l := range tail {
		if i > 0 {
			b.WriteByte('\n')
		}
		prefix := "    "
		if i == 0 {
			prefix = "  " + dimStyle.Render("└ ")
		}
		b.WriteString(prefix + l)
	}
	return b.String()
}

func errorLabel(content string) string {
	switch content {
	case agent.ResultDeniedByUser, agent.ResultDeniedByRules:
		return "denied"
	case agent.ResultUserCancelled:
		return "cancelled"
	default:
		return "failed"
	}
}

func renderSuggestedCommand(sc agent.SuggestedCommand) string {
	conf := strings.ToLower(strings.TrimSpace(sc.Confidence))
	isDangerous := sc.IsDangerous()
	lowConf := conf == "low" || conf == "medium" || conf == "med"

	var b strings.Builder
	b.WriteString("  " + cyanStyle.Render("Suggested command:") + "\n")
	if isDangerous || lowConf {
		b.WriteString("  " + yellowStyle.Render("! ") + greenStyle.Render(sc.Command))
	} else {
		b.WriteString("  " + blueStyle.Render("$ ") + greenStyle.Render(sc.Command))
	}

	if isDangerous {
		if details := renderDangerDetails(sc.Danger, sc.DangerNotes, "  "); details != "" {
			b.WriteString("\n" + details)
		}
	}
	if details := renderPreflightDetails(sc.Preflight, "  "); details != "" {
		b.WriteString("\n" + details)
	}
	if lowConf {
		label := "Medium"
		if conf == "low" {
			label = "Low"
		}
		b.WriteString("\n  " + blueStyle.Render("Confidence: ") + boldBlueStyle.Render(label))
		if sc.ConfidenceNotes != "" {
			b.WriteString("\n  " + dimStyle.Render("└ ") + sc.ConfidenceNotes)
		}
	}
	return b.String()
}

type permOption struct {
	label  string
	choice agent.PermissionChoice
}

func renderDangerDetails(danger, notes, indent string) string {
	norm := strings.ToLower(strings.TrimSpace(danger))
	if norm != "medium" && norm != "med" && norm != "high" {
		return ""
	}
	style := yellowStyle
	label := "Medium"
	if norm == "high" {
		style = redStyle
		label = "High"
	}
	out := indent + style.Render("Danger: ") + style.Bold(true).Render(label)
	if trimmed := strings.TrimSpace(notes); trimmed != "" {
		out += "\n" + indent + dimStyle.Render("└ ") + trimmed
	}
	return out
}

func renderPreflightDetails(report *permissions.PreflightReport, indent string) string {
	if report == nil || (len(report.Findings) == 0 && len(report.ExpandedTargets) == 0) {
		return ""
	}
	var lines []string
	if len(report.Findings) > 0 {
		lines = append(lines, indent+dimStyle.Render("Preflight:"))
		for _, f := range report.Findings {
			badge := yellowStyle.Render("[" + string(f.Level) + "]")
			if f.Level == permissions.RiskHigh {
				badge = redStyle.Render("[" + string(f.Level) + "]")
			}
			line := badge + " " + f.Reason
			if f.Rule != "" {
				line = badge + " " + dimStyle.Render(f.Rule+":") + " " + f.Reason
			}
			lines = append(lines, indent+dimStyle.Render("└ ")+line)
		}
	}
	if len(report.ExpandedTargets) > 0 {
		const maxTargetSample = 5
		countLabel := fmt.Sprintf("%d", len(report.ExpandedTargets))
		if report.TruncatedTargets {
			countLabel += "+"
		}
		sampleCount := min(maxTargetSample, len(report.ExpandedTargets))
		samples := make([]string, 0, sampleCount)
		for _, p := range report.ExpandedTargets[:sampleCount] {
			samples = append(samples, paths.DisplayFromHome(p))
		}
		targetLine := fmt.Sprintf("Targets (%s): %s", countLabel, strings.Join(samples, ", "))
		if rem := len(report.ExpandedTargets) - sampleCount; rem > 0 {
			targetLine += fmt.Sprintf(" (+%d more)", rem)
		} else if report.TruncatedTargets {
			targetLine += " (truncated)"
		}
		lines = append(lines, indent+dimStyle.Render("└ "+targetLine))
	}
	return strings.Join(lines, "\n")
}

func permissionOptionsFor(tc agent.PendingToolCall, scope permissions.ProjectScope) []permOption {
	if tc.RestrictsAlwaysAllow() {
		return []permOption{
			{label: "Allow", choice: agent.PermAllowOnce},
			{label: "Deny", choice: agent.PermDeny},
		}
	}

	if tc.Name == "edit_file" || tc.Name == "write_file" {
		return []permOption{
			{label: "Allow", choice: agent.PermAllowOnce},
			{label: "Allow this file for this session", choice: agent.PermAllowFileSession},
			{label: "Always allow", choice: agent.PermAlwaysAllowGlobal},
			{label: "Deny", choice: agent.PermDeny},
		}
	}

	opts := []permOption{
		{label: "Allow", choice: agent.PermAllowOnce},
	}
	switch scope {
	case permissions.ScopeWorkspace:
		opts = append(opts, permOption{label: "Always allow in this workspace", choice: agent.PermAlwaysAllowProject})
	case permissions.ScopeDirectory:
		opts = append(opts, permOption{label: "Always allow in this directory", choice: agent.PermAlwaysAllowProject})
	}
	opts = append(opts,
		permOption{label: "Always allow", choice: agent.PermAlwaysAllowGlobal},
		permOption{label: "Deny", choice: agent.PermDeny},
	)
	return opts
}

func renderPermissionPrompt(tc agent.PendingToolCall, scope permissions.ProjectScope, cursor int, width int) string {
	opts := permissionOptionsFor(tc, scope)
	var b strings.Builder
	b.WriteString(boldYellowStyle.Render("Permission required: ") + "Allow assistant to " + tc.Summary + "?\n")
	if dangerDetails := renderDangerDetails(tc.Danger, tc.DangerNotes, "  "); dangerDetails != "" {
		b.WriteString(dangerDetails + "\n")
	}
	if details := renderPreflightDetails(tc.Preflight, "  "); details != "" {
		b.WriteString(details + "\n")
	}
	for i, opt := range opts {
		if i == cursor {
			b.WriteString(cyanStyle.Bold(true).Render("› "+opt.label) + "\n")
		} else {
			b.WriteString("  " + opt.label + "\n")
		}
	}
	b.WriteString(dimStyle.Render("[↑/↓] Move  [Enter] Confirm  [Esc] Cancel"))
	return promptPanelStyle.Width(max(30, width-2)).Render(b.String())
}

func renderModelPicker(m *Model, width int) string {
	var b strings.Builder
	b.WriteString(cyanStyle.Bold(true).Render("Select model:") + "\n")
	for i, entry := range m.fsm.Config.Models {
		active := entry.Alias == m.fsm.ActiveModel || entry.Model == m.fsm.ActiveModel
		tag := ""
		if active {
			tag = greenStyle.Render(" (active)")
		}
		title := entry.Name
		if title == "" {
			title = entry.Model
		}
		line := title + tag
		if entry.Description != "" {
			line += " — " + dimStyle.Render(entry.Description)
		}
		if i == m.modelCursor {
			b.WriteString(cyanStyle.Bold(true).Render("› ") + line + "\n")
		} else {
			b.WriteString("  " + line + "\n")
		}
	}
	b.WriteString(dimStyle.Render("[↑/↓] Move  [Enter] Select  [Esc] Cancel"))
	return promptPanelStyle.Width(max(30, width-2)).Render(b.String())
}

func renderPlanReview(p *plan.Plan, cursor, width int) string {
	var b strings.Builder
	title := "Proposed Plan"
	if goal := strings.TrimSpace(p.Goal); goal != "" {
		title = "Plan: " + goal
	}
	b.WriteString(cyanStyle.Bold(true).Render(title) + " " + renderPlanRiskBadge(p.MaxRisk()) + "\n")

	for i, step := range p.Steps {
		prefix := "  "
		if i == cursor {
			prefix = cyanStyle.Bold(true).Render("› ")
		}

		label := strings.TrimSpace(step.Title)
		if label == "" {
			label = step.ID
		}
		if label == "" {
			label = fmt.Sprintf("step-%d", i+1)
		}

		statusStr := renderPlanStepStatus(step.Status)
		badge := renderPlanRiskBadge(step.Preflight.Level)
		line := fmt.Sprintf("%s%d. %s %s %s: %s", prefix, i+1, statusStr, badge, label, step.Command)
		switch step.Status {
		case plan.StatusSkipped:
			line += dimStyle.Render(" (skipped)")
		case plan.StatusFailed:
			if step.ExitCode != nil {
				line += redStyle.Render(fmt.Sprintf(" (exit %d)", *step.ExitCode))
			}
		}
		b.WriteString(line + "\n")

		if i == cursor {
			if step.Description != "" {
				b.WriteString("     " + dimStyle.Render(step.Description) + "\n")
			}
			if step.VerifyCommand != "" {
				b.WriteString("     " + dimStyle.Render("verify: "+step.VerifyCommand) + "\n")
			}
			if step.RollbackCommand != "" {
				b.WriteString("     " + dimStyle.Render("rollback: "+step.RollbackCommand) + "\n")
			}
			if step.Output != "" {
				b.WriteString("     " + dimStyle.Render("output: "+singleLinePreview(step.Output, max(20, width-16))) + "\n")
			}
		}
	}

	b.WriteString(dimStyle.Render("[↑/↓] Select  [Space] Toggle skip  [Enter] Execute step  [Esc] Cancel"))
	return promptPanelStyle.Width(max(30, width-2)).Render(b.String())
}

func renderPlanRiskBadge(level permissions.RiskLevel) string {
	switch level {
	case permissions.RiskHigh:
		return boldRedStyle.Render("[high]")
	case permissions.RiskMedium:
		return boldYellowStyle.Render("[medium]")
	default:
		return greenStyle.Render("[low]")
	}
}

func renderPlanStepStatus(status plan.StepStatus) string {
	switch status {
	case plan.StatusRunning:
		return boldYellowStyle.Render("▶")
	case plan.StatusDone:
		return greenStyle.Render("✓")
	case plan.StatusFailed:
		return redStyle.Render("✗")
	case plan.StatusSkipped:
		return dimStyle.Render("-")
	default:
		return dimStyle.Render("○")
	}
}

func singleLinePreview(s string, maxRunes int) string {
	line := strings.ReplaceAll(strings.TrimSpace(s), "\n", " | ")
	runes := []rune(line)
	if len(runes) <= maxRunes {
		return line
	}
	return string(runes[:maxRunes]) + "…"
}

// UpdateNotice holds version details shown in the inline update notice.
type UpdateNotice struct {
	Current string
	Latest  string
}

func renderUpdateNotice(n UpdateNotice, width int) string {
	cur := strings.TrimPrefix(strings.TrimSpace(n.Current), "v")
	lat := strings.TrimPrefix(strings.TrimSpace(n.Latest), "v")
	if lat == "" {
		return ""
	}
	if width <= 0 || width >= 58 {
		prefix := "  " + boldYellowStyle.Render("↑ ") + yellowStyle.Render("Update available: ")
		if cur != "" {
			prefix += dimStyle.Render("v" + cur + " → ")
		}
		return prefix + boldGreenStyle.Render("v"+lat) + dimStyle.Render(" — run ") + cyanStyle.Render("asksh update")
	}
	if width >= 44 {
		return "  " + boldYellowStyle.Render("↑ ") + yellowStyle.Render("Update available: ") + boldGreenStyle.Render("v"+lat) + dimStyle.Render(" — ") + cyanStyle.Render("asksh update")
	}
	return "  " + boldYellowStyle.Render("↑ ") + boldGreenStyle.Render("v"+lat) + dimStyle.Render(" — ") + cyanStyle.Render("asksh update")
}

func indentLines(s, prefix string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

func formatDryRunReport(command string, res sandbox.DryRunResult, runErr error) string {
	const (
		maxStreamBytes = 2048
		maxStreamLines = 25
		maxModFiles    = 20
	)

	kind := res.SandboxKind
	if kind == "" {
		kind = "sandbox"
	}
	cmd := res.Command
	if cmd == "" {
		cmd = command
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**Dry-run** `%s` (`%s`, exit %d, %s)", cmd, kind, res.ExitCode, res.Duration.Round(time.Millisecond))
	if res.Degraded {
		b.WriteString(" — degraded")
	}
	if res.Note != "" {
		fmt.Fprintf(&b, "\n- Note: %s", res.Note)
	}
	if runErr != nil {
		fmt.Fprintf(&b, "\n- Error: %v", runErr)
	}
	if len(res.ModifiedFiles) == 0 {
		b.WriteString("\n- Modified files: none")
	} else {
		shown := res.ModifiedFiles
		extra := 0
		if len(shown) > maxModFiles {
			extra = len(shown) - maxModFiles
			shown = shown[:maxModFiles]
		}
		fmt.Fprintf(&b, "\n- Modified files (%d): `%s`", len(res.ModifiedFiles), strings.Join(shown, "`, `"))
		if extra > 0 {
			fmt.Fprintf(&b, " (+%d more)", extra)
		}
	}

	if out := boundPreviewText(res.Stdout, maxStreamBytes, maxStreamLines); out != "" {
		b.WriteString("\n\nStdout:\n```\n" + out + "\n```")
	}
	if errOut := boundPreviewText(res.Stderr, maxStreamBytes, maxStreamLines); errOut != "" {
		b.WriteString("\n\nStderr:\n```\n" + errOut + "\n```")
	}
	return b.String()
}

func boundPreviewText(s string, maxBytes, maxLines int) string {
	trimmed := strings.TrimRight(s, "\r\n")
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	truncated := false
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		truncated = true
	}
	joined := strings.Join(lines, "\n")
	if len(joined) > maxBytes {
		cut := maxBytes
		for cut > 0 && (joined[cut]&0xc0) == 0x80 {
			cut--
		}
		joined = joined[:cut]
		truncated = true
	}
	if truncated {
		joined += "\n... [truncated]"
	}
	return joined
}
