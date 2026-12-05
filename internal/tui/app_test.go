package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/stretchr/testify/require"
)

func keyRune(ch rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: ch, Text: string(ch)}
}

func keySpecial(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code}
}

func TestHeadlessPromptStreamingAndInsert(t *testing.T) {
	r := require.New(t)
	cfg := &config.Config{
		Model: "sonnet",
		Models: []config.ModelEntry{
			{Alias: "sonnet", Name: "Claude Sonnet", Model: "anthropic/claude-sonnet-4"},
			{Alias: "haiku", Name: "Claude Haiku", Model: "anthropic/claude-haiku"},
		},
	}
	fsm := agent.NewFSM(cfg, nil, skills.Discover("", ""), t.TempDir(), "", "", nil, 0)
	m := NewModel(fsm, Deps{})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// Slash autocomplete appears for "/mo" and Tab expands "/model ".
	m.Update(keyRune('/'))
	m.Update(keyRune('m'))
	m.Update(keyRune('o'))
	r.NotEmpty(m.slashMatches)
	r.Equal("model", m.slashMatches[0].name)
	m.Update(keySpecial(tea.KeyTab))
	r.Equal("/model ", m.ed.Value())

	// Clear and type a natural language prompt.
	m.ed.Clear()
	for _, ch := range "list pods" {
		m.Update(keyRune(ch))
	}
	r.Equal("list pods", m.ed.Value())

	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(agent.StateStreaming, m.fsm.State)
	r.Equal("", m.ed.Value())

	// Simulate streaming text + suggest_command.
	m.fsm.OnTextDelta("Lists all Kubernetes pods across namespaces.")
	m.fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_1",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "suggest_command",
			Arguments: `{"command":"kubectl get pods -A","danger":"low","confidence":"high"}`,
		},
	}})
	m.fsm.OnStreamDone()
	r.Equal(agent.StateIdle, m.fsm.State)

	view := m.View().Content
	r.Contains(view, "kubectl get pods -A")
	r.Contains(view, "[Enter] Execute suggested command")

	// Tab on empty input exits with ExitInsert.
	_, quitCmd := m.Update(keySpecial(tea.KeyTab))
	r.NotNil(quitCmd)
	r.Equal(ExitInsert, m.Result().Kind)
	r.Equal("kubectl get pods -A", m.Result().Command)
	r.NotContains(m.View().Content, "[Enter] Execute suggested command")
}

func TestHeadlessPermissionSelectionAndSlashNew(t *testing.T) {
	r := require.New(t)
	fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, t.TempDir(), "", "", nil, 0)
	m := NewModel(fsm, Deps{})

	m.fsm.SubmitPrompt("check secret")
	m.fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_read",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "read_file",
			Arguments: `{"file_path":"README.md"}`,
		},
	}})
	m.fsm.OnStreamDone()
	r.Equal(agent.StateAwaitingPermission, m.fsm.State)
	r.Contains(m.View().Content, "Permission required:")

	// Move down to Deny (last option: Allow, Allow file, Always allow, Deny).
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyEnter))

	// Denied tool resumes streaming to let the model respond.
	r.Equal(agent.StateStreaming, m.fsm.State)
	m.fsm.OnTextDelta("Okay, skipped reading README.md.")
	m.fsm.OnStreamDone()
	r.Equal(agent.StateIdle, m.fsm.State)

	// /new clears conversation.
	m.ed.SetValue("/new")
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(agent.StateIdle, m.fsm.State)
	r.Empty(m.fsm.Events)
}
