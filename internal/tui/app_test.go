package tui

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/memory"
	"github.com/rselbach/asksh/internal/plan"
	"github.com/rselbach/asksh/internal/runbook"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/tools"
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
	m := NewModel(fsm, Deps{Hook: true})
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
	r.Contains(view, "[Enter] Run")

	// Tab on empty input exits with ExitInsert.
	_, quitCmd := m.Update(keySpecial(tea.KeyTab))
	r.NotNil(quitCmd)
	r.Equal(agent.ExitInsert, m.Result().Kind)
	r.Equal("kubectl get pods -A", m.Result().Command)
	r.NotContains(m.View().Content, "[Enter] Run")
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
			Arguments: `{"file_path":".env"}`,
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
	m.fsm.OnTextDelta("Okay, skipped reading .env.")
	m.fsm.OnStreamDone()
	r.Equal(agent.StateIdle, m.fsm.State)

	// /new clears conversation.
	m.ed.SetValue("/new")
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(agent.StateIdle, m.fsm.State)
	r.Empty(m.fsm.Events)
}

func TestUpdateNoticeLayoutsAndLifecycle(t *testing.T) {
	tests := map[string]struct {
		width        int
		resumeNotice string
		events       []agent.ConversationEvent
		exiting      bool
		wantContains []string
		wantAbsent   []string
	}{
		"fresh wide": {
			width:        80,
			wantContains: []string{"↑", "Update available:", "v0.1.0 →", "v0.2.0", "asksh update"},
		},
		"resumed wide groups under resume notice": {
			width:        80,
			resumeNotice: "  Continuing previous session (last active 12m ago) — type /new to start fresh",
			wantContains: []string{"Continuing previous session", "Update available:", "v0.1.0 →", "v0.2.0", "asksh update"},
		},
		"after turn wide": {
			width:        80,
			events:       []agent.ConversationEvent{{Kind: agent.EventUserMessage, Content: "find files"}},
			wantContains: []string{"find files", "Update available:", "v0.1.0 →", "v0.2.0", "asksh update"},
		},
		"narrow medium width drops current version": {
			width:        50,
			wantContains: []string{"Update available:", "v0.2.0", "asksh update"},
			wantAbsent:   []string{"v0.1.0"},
		},
		"very narrow width compact": {
			width:        36,
			wantContains: []string{"↑", "v0.2.0", "asksh update"},
			wantAbsent:   []string{"Update available:", "v0.1.0"},
		},
		"hidden when exiting": {
			width:      80,
			exiting:    true,
			wantAbsent: []string{"Update available:", "v0.2.0", "asksh update"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			fsm := agent.NewFSM(&config.Config{Model: "sonnet"}, nil, nil, t.TempDir(), "", "", tc.events, 0)
			m := NewModel(fsm, Deps{
				ResumeNotice: tc.resumeNotice,
				UpdateNotice: &UpdateNotice{Current: "0.1.0", Latest: "0.2.0"},
			})
			m.Update(tea.WindowSizeMsg{Width: tc.width, Height: 30})
			m.exiting = tc.exiting

			view := m.View().Content
			for _, sub := range tc.wantContains {
				r.Contains(view, sub)
			}
			for _, sub := range tc.wantAbsent {
				r.NotContains(view, sub)
			}

			if tc.resumeNotice != "" {
				r.Less(strings.Index(view, "Continuing previous session"), strings.Index(view, "Update available:"))
			}
			if len(tc.events) > 0 {
				r.Less(strings.Index(view, "find files"), strings.Index(view, "Update available:"))
				r.Less(strings.Index(view, "Update available:"), strings.Index(view, "Type a message..."))
			}
		})
	}
}

func TestAsyncCheckUpdatePopulatesNotice(t *testing.T) {
	r := require.New(t)
	fsm := agent.NewFSM(&config.Config{Model: "sonnet"}, nil, nil, t.TempDir(), "", "", nil, 0)
	m := NewModel(fsm, Deps{
		CheckUpdate: func(ctx context.Context) *UpdateNotice {
			return &UpdateNotice{Current: "0.1.0", Latest: "0.2.0"}
		},
	})
	r.NotContains(m.View().Content, "Update available:")

	cmd := m.Init()
	r.NotNil(cmd)
	m.Update(cmd())

	view := m.View().Content
	r.Contains(view, "Update available:")
	r.Contains(view, "v0.2.0")
}

func TestTUIPlanReviewAndStepExecution(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	fsm := agent.NewFSM(&config.Config{Model: "troy-model"}, nil, nil, tmp, tmp, "", nil, 0)
	m := NewModel(fsm, Deps{UserShell: "sh"})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.fsm.SubmitPrompt("run study plan")
	m.fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_plan",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name: "propose_plan",
			Arguments: `{
				"goal":"Study Room F check",
				"steps":[
					{"id":"s1","title":"Echo Troy","command":"echo troy-ok"},
					{"id":"s2","title":"Skip Me","command":"echo skip-me"},
					{"id":"s3","title":"Echo Abed","command":"echo abed-ok","verify_command":"true"}
				]
			}`,
		},
	}})
	m.fsm.OnStreamDone()
	r.Equal(agent.StateReviewPlan, m.fsm.State)

	view := m.View().Content
	r.Contains(view, "Plan: Study Room F check")
	r.Contains(view, "[Space] Toggle skip")

	// Move down to step 2 and toggle skip with space.
	m.Update(keySpecial(tea.KeyDown))
	r.Equal(1, m.fsm.PlanCursor)
	m.Update(keyRune(' '))
	r.Equal(plan.StatusSkipped, m.fsm.ActivePlan.Steps[1].Status)

	// Move up to step 1 and press Enter to execute.
	m.Update(keySpecial(tea.KeyUp))
	r.Equal(0, m.fsm.PlanCursor)
	_, cmd := m.Update(keySpecial(tea.KeyEnter))
	r.NotNil(cmd)
	r.Equal(agent.StateRunningTools, m.fsm.State)

	// Execute returned batch commands until planStepDoneMsg arrives.
	msg := runCmdUntilPlanDone(cmd)
	r.NotNil(msg)
	m.Update(msg)
	r.Equal(agent.StateReviewPlan, m.fsm.State)
	r.Equal(plan.StatusDone, m.fsm.ActivePlan.Steps[0].Status)
	r.Equal(2, m.fsm.PlanCursor)

	// Execute step 3 and verify plan completes to StateIdle.
	_, cmd2 := m.Update(keySpecial(tea.KeyEnter))
	msg2 := runCmdUntilPlanDone(cmd2)
	r.NotNil(msg2)
	m.Update(msg2)
	r.Equal(agent.StateIdle, m.fsm.State)
	r.Nil(m.fsm.ActivePlan)
}

func runCmdUntilPlanDone(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	switch v := msg.(type) {
	case planStepDoneMsg:
		return v
	case tea.BatchMsg:
		for _, sub := range v {
			if found := runCmdUntilPlanDone(sub); found != nil {
				return found
			}
		}
	}
	return nil
}

func TestTUISlashSaveRunbookRememberCostAndUsage(t *testing.T) {
	r := require.New(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	work := t.TempDir()
	store, err := session.Open(filepath.Join(home, "data", "sessions.db"))
	r.NoError(err)
	defer func() {
		_ = store.Close()
	}()
	_, err = store.CreateSession("sess_troy", work, work)
	r.NoError(err)

	fsm := agent.NewFSM(&config.Config{Model: "gpt-4o-mini"}, nil, nil, work, work, "", []agent.ConversationEvent{
		{Kind: agent.EventUserMessage, Content: "check go tests"},
		{Kind: agent.EventToolCall, ToolID: "tc1", ToolName: "suggest_command", ToolArgs: `{"command":"go test ./...","danger":"low","confidence":"high"}`},
		{Kind: agent.EventToolResult, ToolID: "tc1", ToolName: "suggest_command", Content: "Displayed suggested command to user."},
	}, 0)

	m := NewModel(fsm, Deps{
		SessionID:    "sess_troy",
		SessionStore: store,
		ToolRegistry: tools.NewDefaultRegistry(),
	})

	// Simulate EventUsage arriving from streamMsg.
	m.streamGen = 1
	m.streamCh = make(chan streamPacket, 1)
	m.Update(streamMsg{
		gen:      1,
		model:    "gpt-4o-mini",
		provider: "openai",
		ev: llm.StreamEvent{
			Kind: llm.EventUsage,
			Usage: &llm.Usage{
				PromptTokens:     1000,
				CompletionTokens: 200,
				CachedTokens:     100,
				EstimatedCostUSD: 0.0003,
			},
		},
	})

	// /cost renders session usage from SessionStore.
	m.ed.SetValue("/cost")
	m.Update(keySpecial(tea.KeyEnter))
	r.Contains(m.View().Content, "Session usage")
	r.Contains(m.View().Content, "Total tokens: 1200")

	// /remember updates MemoryStore and SystemContext.Memory.
	m.ed.SetValue("/remember test_runner=go test ./...")
	m.Update(keySpecial(tea.KeyEnter))
	r.Contains(m.View().Content, "Remembered")
	r.Contains(m.View().Content, "test_runner")
	r.Contains(m.deps.SystemContext.Memory, "test_runner: go test ./...")
	loadedMem, err := memory.Load(filepath.Join(work, ".asksh", "memory.toml"), filepath.Join(home, "cfg", "memory.toml"))
	r.NoError(err)
	entry, ok := loadedMem.Get("test_runner")
	r.True(ok)
	r.Equal("go test ./...", entry.Value)

	// /save-runbook writes a discoverable runbook.
	m.ed.SetValue("/save-runbook study-tests")
	m.Update(keySpecial(tea.KeyEnter))
	r.Contains(m.View().Content, "Saved runbook")
	r.Contains(m.View().Content, "study-tests")
	rbReg := runbook.Discover(work, filepath.Join(home, "cfg", "runbooks"))
	rb, ok := rbReg.Get("study-tests")
	r.True(ok)
	r.Len(rb.Steps, 1)
	r.Equal("go test ./...", rb.Steps[0].Command)
}

func TestRiskyShellPermissionPromptShowsPreflightAndRestrictsOptions(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	globalPerm := filepath.Join(t.TempDir(), "permissions.toml")
	fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, tmp, tmp, globalPerm, nil, 0)
	m := NewModel(fsm, Deps{})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.fsm.SubmitPrompt("clean paintball")
	m.fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_risky",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "execute_shell_command",
			Arguments: `{"command":"sudo rm -rf ./paintball"}`,
		},
	}})
	m.fsm.OnStreamDone()

	r.Equal(agent.StateAwaitingPermission, m.fsm.State)
	view := m.View().Content
	r.Contains(view, "Permission required:")
	r.Contains(view, "Preflight:")
	r.Contains(view, "rm_recursive_force")
	r.Contains(view, "Allow")
	r.Contains(view, "Deny")
	r.NotContains(view, "Always allow")

	// Move down once to Deny (only Allow and Deny are offered) and confirm.
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(agent.StateStreaming, m.fsm.State)
	_, err := os.Stat(globalPerm)
	r.True(os.IsNotExist(err))
}

func TestLLMDangerPromptRenderingAndOptions(t *testing.T) {
	t.Run("llm high danger renders Danger High and hides Always allow", func(t *testing.T) {
		r := require.New(t)
		tmp := t.TempDir()
		fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, tmp, tmp, filepath.Join(t.TempDir(), "permissions.toml"), nil, 0)
		m := NewModel(fsm, Deps{})
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		m.fsm.SubmitPrompt("drop")
		m.fsm.OnToolCallsReady([]llm.ToolCall{{
			ID:   "call_high",
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      "execute_shell_command",
				Arguments: `{"command":"psql -c \"DROP TABLE users\"","danger":"high","danger_notes":"Deletes production user rows"}`,
			},
		}})
		m.fsm.OnStreamDone()

		r.Equal(agent.StateAwaitingPermission, m.fsm.State)
		view := m.View().Content
		r.Contains(view, "Danger:")
		r.Contains(view, "High")
		r.Contains(view, "Deletes production user rows")
		r.NotContains(view, "Always allow")
	})

	t.Run("llm medium with low AST risk renders Danger Medium and keeps Always allow", func(t *testing.T) {
		r := require.New(t)
		tmp := t.TempDir()
		fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, tmp, tmp, filepath.Join(t.TempDir(), "permissions.toml"), nil, 0)
		m := NewModel(fsm, Deps{})
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		m.fsm.SubmitPrompt("commit")
		m.fsm.OnToolCallsReady([]llm.ToolCall{{
			ID:   "call_med",
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      "execute_shell_command",
				Arguments: `{"command":"git commit -m 'Troy Barnes'","danger":"medium","danger_notes":"Creates a local commit"}`,
			},
		}})
		m.fsm.OnStreamDone()

		r.Equal(agent.StateAwaitingPermission, m.fsm.State)
		view := m.View().Content
		r.Contains(view, "Danger:")
		r.Contains(view, "Medium")
		r.Contains(view, "Creates a local commit")
		r.Contains(view, "Always allow")
	})
}

func TestFollowUpWithoutCommand(t *testing.T) {
	for name, key := range map[string]tea.KeyPressMsg{"run": keySpecial(tea.KeyEnter), "insert": keySpecial(tea.KeyTab)} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			fsm := agent.NewFSM(&config.Config{}, nil, nil, t.TempDir(), "", "", nil, 0)
			m := NewModel(fsm, Deps{Hook: true})
			fsm.SubmitPrompt("list Go files")
			fsm.OnToolCallsReady([]llm.ToolCall{{ID: "abed", Function: llm.ToolCallFunction{Name: "suggest_command", Arguments: `{"command":"ls *.go","danger":"low"}`}}})
			fsm.OnStreamDone()
			r.Contains(m.View().Content, "ls *.go")
			m.ed.SetValue("what does the star mean?")
			m.Update(keySpecial(tea.KeyEnter))
			fsm.OnTextDelta("It matches any sequence of characters.")
			fsm.OnStreamDone()
			r.NotContains(m.View().Content, "ls *.go")
			m.Update(key)
			r.Empty(m.Result().Command)
		})
	}
}

func TestTypeAfterError(t *testing.T) {
	r := require.New(t)
	fsm := agent.NewFSM(&config.Config{}, nil, nil, t.TempDir(), "", "", nil, 0)
	m := NewModel(fsm, Deps{})
	fsm.SubmitPrompt("list files")
	fsm.OnStreamError(io.ErrUnexpectedEOF)
	_, cmd := m.Update(keyRune('r'))
	r.Nil(cmd)
	r.Equal("r", m.ed.Value())
	r.Contains(m.footerText(), "Send")
}
