// Package agent implements the conversation state and pure finite state machine for asksh.
package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/plan"
	"github.com/rselbach/asksh/internal/tools"
)

const (
	// DefaultContextMaxChars caps serialized conversation history sent to the LLM.
	DefaultContextMaxChars = 120_000

	ResultUserCancelled = "Error: user cancelled this operation"
	ResultDeniedByRules = "Permission denied on the user's system"
	ResultDeniedByUser  = "Permission denied by the user"
	ResultStreamFailed  = "Error: the response stream failed before this tool call finished"
)

// EventKind identifies the type of a ConversationEvent.
type EventKind string

const (
	EventUserMessage     EventKind = "user"
	EventAssistantText   EventKind = "text"
	EventToolCall        EventKind = "tool_call"
	EventToolResult      EventKind = "tool_result"
	EventSystemContext   EventKind = "system_context"
	EventOutOfBand       EventKind = "out_of_band"
	EventSkillInvocation EventKind = "skill"
)

// ConversationEvent is a single immutable item in the session log.
type ConversationEvent struct {
	Kind         EventKind           `json:"kind"`
	Content      string              `json:"content,omitempty"`
	ToolID       string              `json:"tool_id,omitempty"`
	ToolName     string              `json:"tool_name,omitempty"`
	ToolArgs     string              `json:"tool_args,omitempty"`
	IsError      bool                `json:"is_error,omitempty"`
	SkillName    string              `json:"skill_name,omitempty"`
	SkillArgs    string              `json:"skill_args,omitempty"`
	Command      string                       `json:"command,omitempty"`
	Preflight    *permissions.PreflightReport `json:"preflight,omitempty"`
	EditPreview  *tools.EditPreview           `json:"-"`
	WritePreview *tools.WritePreview `json:"-"`
	ShellPreview []string            `json:"-"`
	ExitCode     *int                `json:"-"`
	Interrupted  string              `json:"-"`
}

// IsAPIContent reports whether this event is included when building LLM messages.
func (e ConversationEvent) IsAPIContent() bool {
	switch e.Kind {
	case EventUserMessage, EventAssistantText, EventToolCall, EventToolResult, EventSystemContext, EventSkillInvocation:
		return true
	default:
		return false
	}
}

// SuggestedCommand represents a structured command suggestion emitted by suggest_command.
type SuggestedCommand struct {
	Command         string                       `json:"command"`
	Description     string                       `json:"description"`
	Danger          string                       `json:"danger"`
	DangerNotes     string                       `json:"danger_notes"`
	Confidence      string                       `json:"confidence"`
	ConfidenceNotes string                       `json:"confidence_notes"`
	Preflight       *permissions.PreflightReport `json:"preflight,omitempty"`
}

// ApplyPreflight merges an AST preflight report into sc, escalating Danger and DangerNotes when needed.
func ApplyPreflight(sc SuggestedCommand, report permissions.PreflightReport) SuggestedCommand {
	mergedDanger, astNotes := permissions.MergeDanger(sc.Danger, report)
	sc.Danger = mergedDanger
	if astNotes != "" {
		existing := strings.TrimSpace(sc.DangerNotes)
		switch {
		case existing == "":
			sc.DangerNotes = astNotes
		case !strings.Contains(existing, astNotes):
			sc.DangerNotes = existing + "; " + astNotes
		}
	}
	reportCopy := report
	sc.Preflight = &reportCopy
	return sc
}

// IsDangerous reports whether the command's danger level requires confirmation.
func (s SuggestedCommand) IsDangerous() bool {
	switch strings.ToLower(strings.TrimSpace(s.Danger)) {
	case "high", "medium", "med":
		return true
	default:
		return false
	}
}

// ParseSuggestedCommand extracts SuggestedCommand from suggest_command tool arguments JSON.
func ParseSuggestedCommand(argsJSON string) (SuggestedCommand, bool) {
	var sc SuggestedCommand
	if err := json.Unmarshal([]byte(argsJSON), &sc); err != nil {
		return SuggestedCommand{}, false
	}
	if strings.TrimSpace(sc.Command) == "" {
		return SuggestedCommand{}, false
	}
	return sc, true
}

// AsSuggestedCommand extracts SuggestedCommand if e is a suggest_command ToolCall.
func (e ConversationEvent) AsSuggestedCommand() (SuggestedCommand, bool) {
	if e.Kind != EventToolCall || e.ToolName != "suggest_command" {
		return SuggestedCommand{}, false
	}
	sc, ok := ParseSuggestedCommand(e.ToolArgs)
	if !ok {
		return SuggestedCommand{}, false
	}
	if e.Preflight != nil {
		sc = ApplyPreflight(sc, *e.Preflight)
	}
	return sc, true
}

// AsProposedPlan extracts a parsed Plan if e is a valid propose_plan ToolCall.
func (e ConversationEvent) AsProposedPlan() (*plan.Plan, bool) {
	if e.Kind != EventToolCall || e.ToolName != "propose_plan" {
		return nil, false
	}
	p, err := plan.ParsePlan(e.ToolArgs, "")
	if err != nil {
		return nil, false
	}
	return p, true
}

// MarshalPayload serializes an event's JSON payload for SQLite persistence.
func (e ConversationEvent) MarshalPayload() (string, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// UnmarshalConversationEvent deserializes a stored event payload.
func UnmarshalConversationEvent(payload string) (ConversationEvent, error) {
	var ev ConversationEvent
	err := json.Unmarshal([]byte(payload), &ev)
	return ev, err
}

// EventsToLLMMessages converts events into OpenAI Chat Completions messages, trimming old turns
// on user-turn boundaries if the character budget is exceeded.
func EventsToLLMMessages(events []ConversationEvent, maxChars int) []llm.Message {
	if maxChars <= 0 {
		maxChars = DefaultContextMaxChars
	}

	type msgGroup struct {
		isUserTurnStart bool
		msgs            []llm.Message
		chars           int
	}

	var groups []msgGroup
	i := 0
	for i < len(events) {
		ev := events[i]
		switch ev.Kind {
		case EventUserMessage, EventSystemContext:
			if ev.Content == "" {
				i++
				continue
			}
			m := llm.Message{Role: "user", Content: ev.Content}
			groups = append(groups, msgGroup{
				isUserTurnStart: true,
				msgs:            []llm.Message{m},
				chars:           len(ev.Content),
			})
			i++

		case EventSkillInvocation:
			header := fmt.Sprintf("[Loaded skill: %s]", ev.SkillName)
			if ev.SkillArgs != "" {
				header += fmt.Sprintf("\n[Arguments: %s]", ev.SkillArgs)
			}
			body := header + "\n\n" + ev.Content
			m := llm.Message{Role: "user", Content: body}
			groups = append(groups, msgGroup{
				isUserTurnStart: true,
				msgs:            []llm.Message{m},
				chars:           len(body),
			})
			i++

		case EventAssistantText, EventToolCall:
			var textParts []string
			var calls []llm.ToolCall
			for i < len(events) && (events[i].Kind == EventAssistantText || events[i].Kind == EventToolCall) {
				if events[i].Kind == EventAssistantText && events[i].Content != "" {
					textParts = append(textParts, events[i].Content)
				}
				if events[i].Kind == EventToolCall {
					calls = append(calls, llm.ToolCall{
						ID:   events[i].ToolID,
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      events[i].ToolName,
							Arguments: events[i].ToolArgs,
						},
					})
				}
				i++
			}
			content := strings.Join(textParts, "")
			if content == "" && len(calls) == 0 {
				continue
			}
			m := llm.Message{
				Role:      "assistant",
				Content:   content,
				ToolCalls: calls,
			}
			c := len(content)
			for _, tc := range calls {
				c += len(tc.Function.Name) + len(tc.Function.Arguments)
			}
			groups = append(groups, msgGroup{
				msgs:  []llm.Message{m},
				chars: c,
			})

		case EventToolResult:
			var toolMsgs []llm.Message
			chars := 0
			for i < len(events) && events[i].Kind == EventToolResult {
				toolMsgs = append(toolMsgs, llm.Message{
					Role:       "tool",
					ToolCallID: events[i].ToolID,
					Content:    events[i].Content,
				})
				chars += len(events[i].Content)
				i++
			}
			if len(groups) > 0 {
				last := groups[len(groups)-1].msgs
				if len(last) == 1 && len(last[0].ToolCalls) > 0 {
					toolMsgs = orderToolResults(last[0].ToolCalls, toolMsgs)
				}
			}
			groups = append(groups, msgGroup{
				msgs:  toolMsgs,
				chars: chars,
			})

		default:
			i++
		}
	}

	if len(groups) == 0 {
		return nil
	}

	// Walk backward keeping whole user-turn boundaries within maxChars.
	total := 0
	startIdx := len(groups) - 1
	lastValidStart := 0
	hasUserBoundary := false

	for idx := len(groups) - 1; idx >= 0; idx-- {
		if total+groups[idx].chars > maxChars && hasUserBoundary {
			break
		}
		total += groups[idx].chars
		startIdx = idx
		if groups[idx].isUserTurnStart {
			lastValidStart = idx
			hasUserBoundary = true
		}
	}
	if hasUserBoundary {
		startIdx = lastValidStart
	}

	var out []llm.Message
	for idx := startIdx; idx < len(groups); idx++ {
		out = append(out, groups[idx].msgs...)
	}
	return out
}

// orderToolResults aligns consecutive tool_result messages with the preceding assistant tool_calls order
// so parallel tool completions preserve deterministic OpenAI pairing.
func orderToolResults(calls []llm.ToolCall, results []llm.Message) []llm.Message {
	if len(results) <= 1 || len(calls) == 0 {
		return results
	}
	byID := make(map[string][]llm.Message, len(results))
	for _, msg := range results {
		byID[msg.ToolCallID] = append(byID[msg.ToolCallID], msg)
	}
	ordered := make([]llm.Message, 0, len(results))
	seen := make(map[string]bool, len(calls))
	for _, tc := range calls {
		if seen[tc.ID] {
			continue
		}
		seen[tc.ID] = true
		ordered = append(ordered, byID[tc.ID]...)
		delete(byID, tc.ID)
	}
	for _, msg := range results {
		if rem := byID[msg.ToolCallID]; len(rem) > 0 {
			ordered = append(ordered, rem...)
			delete(byID, msg.ToolCallID)
		}
	}
	return ordered
}
