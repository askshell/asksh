// Package tui implements the inline Bubble Tea v2 terminal UI for asksh.
package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/memory"
	"github.com/rselbach/asksh/internal/paths"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/plan"
	"github.com/rselbach/asksh/internal/runbook"
	"github.com/rselbach/asksh/internal/sandbox"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/target"
	"github.com/rselbach/asksh/internal/tools"
)

// ExitKind describes how the user exited the TUI.
type ExitKind int

const (
	ExitCancel ExitKind = iota
	ExitExecute
	ExitInsert
)

// Result is returned by Run with the chosen shell command (if any).
type Result struct {
	Kind    ExitKind
	Command string
}

// Deps bundles external dependencies used by the TUI driver.
type Deps struct {
	ConfigPath      string
	SessionID       string
	ResumeNotice    string
	InitialPrompt   string
	ModelOverridden bool
	LLMClient       *llm.Client
	SystemContext   llm.SystemContext
	HistoryStore    *history.Store
	SessionStore    *session.Store
	MemoryStore     *memory.Store
	ToolRegistry    *tools.Registry
	FileTracker     *tools.FileReadTracker
	SnapshotStore   *tools.SnapshotStore
	UserShell       string
	Target          target.Target
	DryRunFn        func(ctx context.Context, command, workDir, userShell string) (sandbox.DryRunResult, error)
	ResolvedAuthor  func(ctx context.Context, model string) (config.ResolvedEndpoint, string, error)
	UpdateNotice    *UpdateNotice
	CheckUpdate     func(ctx context.Context) *UpdateNotice
}

type slashCommand struct {
	name        string
	description string
}

type streamPacket struct {
	ev       llm.StreamEvent
	model    string
	provider string
}

type streamMsg struct {
	gen      int
	model    string
	provider string
	ev       llm.StreamEvent
}

type streamWatchClosedMsg struct {
	gen int
}

type toolPreviewMsg struct {
	toolID string
	lines  []string
}

type toolDoneMsg struct {
	toolID  string
	outcome tools.Outcome
}

type planStepDoneMsg struct {
	stepIdx  int
	exitCode int
	output   string
}

type dangerTimeoutMsg struct {
	id uint64
}

type spinnerTickMsg struct{}

type updateCheckMsg struct {
	notice *UpdateNotice
}

type sandboxDryRunMsg struct {
	command string
	res     sandbox.DryRunResult
	err     error
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Model is the Bubble Tea v2 model driving the inline TUI.
type Model struct {
	fsm          *agent.FSM
	deps         Deps
	ed           editor
	width        int
	permCursor   int
	modelCursor  int
	spinnerIdx   int
	exiting      bool
	result       Result
	pushedEvents int
	updateNotice *UpdateNotice

	slashCmds    []slashCommand
	slashMatches []slashCommand

	streamGen    int
	streamCancel context.CancelFunc
	streamCh     chan streamPacket

	sessionUsage session.UsageSummary
	toolCancels  map[string]context.CancelFunc
	toolPreviews map[string]chan toolPreviewMsg
}

// NewModel creates a TUI Model ready for tea.NewProgram or headless testing.
func NewModel(fsm *agent.FSM, deps Deps) *Model {
	if deps.ToolRegistry != nil {
		fsm.Tools = deps.ToolRegistry
	} else if fsm.Tools == nil {
		fsm.Tools = tools.NewDefaultRegistry()
	}
	if deps.ModelOverridden {
		fsm.ModelOverridden = true
	}
	if deps.Target != nil {
		fsm.TargetURI = deps.Target.URI()
		fsm.TargetEnv = deps.Target.Env()
	} else if fsm.TargetURI != "" && fsm.TargetURI != string(target.KindLocal) {
		if parsed, err := target.ParseTarget(fsm.TargetURI); err == nil {
			deps.Target = parsed
			fsm.TargetEnv = parsed.Env()
		}
	}
	if deps.Target == nil {
		deps.Target = &target.LocalTarget{
			EnvName:   fsm.TargetEnv,
			Tracker:   deps.FileTracker,
			Snapshots: deps.SnapshotStore,
		}
	}
	if fsm.TargetURI != "" && fsm.TargetURI != string(target.KindLocal) {
		deps.SystemContext.Target = fsm.TargetURI
	}

	cmds := []slashCommand{
		{name: "help", description: "Show commands and keybindings"},
		{name: "new", description: "Archive the current session and start fresh"},
		{name: "model", description: "Switch model profile or set model ID"},
		{name: "target", description: "Show or switch execution target (local, ssh://, docker://, k8s://)"},
		{name: "diff", description: "Show diffs for files modified in this session"},
		{name: "undo", description: "Restore snapshotted file(s) from this session"},
		{name: "fix", description: "Diagnose and fix the last failed shell command"},
		{name: "sessions", description: "List recent sessions"},
		{name: "resume", description: "Resume a previous session"},
		{name: "fork", description: "Fork the current session into a new session"},
		{name: "export", description: "Export session as Markdown or shell script"},
		{name: "save-runbook", description: "Save session commands as a reusable runbook"},
		{name: "remember", description: "Save a procedural memory entry (key=value)"},
		{name: "cost", description: "Show token usage and estimated cost"},
	}
	if fsm.Skills != nil {
		for _, s := range fsm.Skills.All() {
			cmds = append(cmds, slashCommand{
				name:        s.Name,
				description: s.Description,
			})
		}
	}

	m := &Model{
		fsm:          fsm,
		deps:         deps,
		ed:           newEditor(),
		width:        80,
		pushedEvents: min(fsm.ViewStart, len(fsm.Events)),
		updateNotice: deps.UpdateNotice,
		slashCmds:    cmds,
		toolCancels:  make(map[string]context.CancelFunc),
		toolPreviews: make(map[string]chan toolPreviewMsg),
	}
	return m
}

// Result returns the exit outcome after the Bubble Tea program finishes.
func (m *Model) Result() Result {
	return m.result
}

// Init submits any initial prompt and starts background checks.
func (m *Model) Init() tea.Cmd {
	var cmds []tea.Cmd
	if strings.TrimSpace(m.deps.InitialPrompt) != "" {
		m.ed.PushHistory(strings.TrimSpace(m.deps.InitialPrompt))
		cmds = append(cmds, m.applyEffects(m.fsm.SubmitPrompt(m.deps.InitialPrompt))...)
	}
	if m.deps.CheckUpdate != nil {
		cmds = append(cmds, m.checkUpdateCmd())
	}
	return tea.Batch(cmds...)
}

// Update processes Bubble Tea messages and drives FSM transitions and effects.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		return m, nil

	case spinnerTickMsg:
		if m.fsm.State == agent.StateStreaming || m.fsm.State == agent.StateRunningTools {
			m.spinnerIdx = (m.spinnerIdx + 1) % len(spinnerFrames)
			return m, tickSpinner()
		}
		return m, nil

	case updateCheckMsg:
		if msg.notice != nil {
			m.updateNotice = msg.notice
		}
		return m, nil

	case sandboxDryRunMsg:
		m.appendOutOfBand(formatDryRunReport(msg.command, msg.res, msg.err))
		return m, nil

	case dangerTimeoutMsg:
		return m, tea.Batch(m.applyEffects(m.fsm.OnDangerTimeout(msg.id))...)

	case streamMsg:
		if msg.gen != m.streamGen {
			return m, nil
		}
		switch msg.ev.Kind {
		case llm.EventTextDelta:
			m.fsm.OnTextDelta(msg.ev.Text)
			return m, waitStreamMsg(msg.gen, m.streamCh)
		case llm.EventToolCallsReady:
			effs := m.fsm.OnToolCallsReady(msg.ev.ToolCalls)
			cmds := m.applyEffects(effs)
			cmds = append(cmds, waitStreamMsg(msg.gen, m.streamCh))
			return m, tea.Batch(cmds...)
		case llm.EventUsage:
			if msg.ev.Usage != nil {
				m.recordUsage(msg.model, msg.provider, *msg.ev.Usage)
			}
			return m, waitStreamMsg(msg.gen, m.streamCh)
		case llm.EventDone:
			m.streamCancel = nil
			effs := m.fsm.OnStreamDone()
			return m, tea.Batch(m.applyEffects(effs)...)
		case llm.EventError:
			m.streamCancel = nil
			effs := m.fsm.OnStreamError(msg.ev.Err)
			return m, tea.Batch(m.applyEffects(effs)...)
		}
		return m, nil

	case streamWatchClosedMsg:
		return m, nil

	case toolPreviewMsg:
		for i := range m.fsm.Queue {
			if m.fsm.Queue[i].ID == msg.toolID {
				m.fsm.Queue[i].ShellLines = msg.lines
				break
			}
		}
		if prevCh, ok := m.toolPreviews[msg.toolID]; ok {
			return m, waitToolPreview(prevCh)
		}
		return m, nil

	case toolDoneMsg:
		delete(m.toolCancels, msg.toolID)
		delete(m.toolPreviews, msg.toolID)
		effs := m.fsm.OnToolCompleted(msg.toolID, msg.outcome)
		return m, tea.Batch(m.applyEffects(effs)...)

	case planStepDoneMsg:
		delete(m.toolCancels, "plan")
		effs := m.fsm.OnPlanStepCompleted(msg.stepIdx, msg.exitCode, msg.output)
		return m, tea.Batch(m.applyEffects(effs)...)

	case tea.PasteMsg:
		if m.inputActive() {
			m.ed.InsertString(msg.Content)
			m.updateSlashMatches()
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

func (m *Model) inputActive() bool {
	return m.fsm.State == agent.StateIdle || m.fsm.State == agent.StateConfirmDanger || m.fsm.State == agent.StateError
}

func (m *Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	keyStr := msg.String()

	if keyStr == "ctrl+c" {
		if m.fsm.State == agent.StateRunningTools || m.fsm.State == agent.StateStreaming {
			return m, tea.Batch(m.applyEffects(m.fsm.Cancel())...)
		}
		m.result = Result{Kind: ExitCancel}
		m.exiting = true
		return m, tea.Quit
	}

	switch m.fsm.State {
	case agent.StateAwaitingPermission:
		tc, ok := m.fsm.CurrentPermissionTool()
		if !ok {
			return m, nil
		}
		opts := permissionOptionsFor(tc, m.fsm.ProjectScope)
		switch keyStr {
		case "up", "k":
			if m.permCursor > 0 {
				m.permCursor--
			}
		case "down", "j":
			if m.permCursor+1 < len(opts) {
				m.permCursor++
			}
		case "enter":
			choice := opts[m.permCursor].choice
			m.permCursor = 0
			return m, tea.Batch(m.applyEffects(m.fsm.ResolvePermission(choice))...)
		case "esc":
			m.permCursor = 0
			return m, tea.Batch(m.applyEffects(m.fsm.Cancel())...)
		}
		return m, nil

	case agent.StateModelPicker:
		models := m.fsm.Config.Models
		switch keyStr {
		case "up", "k":
			if m.modelCursor > 0 {
				m.modelCursor--
			}
		case "down", "j":
			if m.modelCursor+1 < len(models) {
				m.modelCursor++
			}
		case "enter":
			if m.modelCursor >= 0 && m.modelCursor < len(models) {
				chosen := models[m.modelCursor].Alias
				if chosen == "" {
					chosen = models[m.modelCursor].Model
				}
				return m, tea.Batch(m.applyEffects(m.fsm.SelectModel(chosen))...)
			}
		case "esc":
			return m, tea.Batch(m.applyEffects(m.fsm.Cancel())...)
		}
		return m, nil

	case agent.StateReviewPlan:
		switch keyStr {
		case "up", "k":
			m.fsm.MovePlanCursor(-1)
		case "down", "j":
			m.fsm.MovePlanCursor(1)
		case "space", " ":
			m.fsm.TogglePlanSkip()
		case "enter":
			return m, tea.Batch(m.applyEffects(m.fsm.ExecutePlanStep())...)
		case "esc":
			return m, tea.Batch(m.applyEffects(m.fsm.Cancel())...)
		}
		return m, nil

	case agent.StateStreaming, agent.StateRunningTools:
		if keyStr == "esc" {
			return m, tea.Batch(m.applyEffects(m.fsm.Cancel())...)
		}
		return m, nil

	case agent.StateError:
		switch keyStr {
		case "enter", "r":
			if m.ed.IsEmpty() {
				return m, tea.Batch(m.applyEffects(m.fsm.Retry())...)
			}
		case "esc":
			return m, tea.Batch(m.applyEffects(m.fsm.Cancel())...)
		}
	}

	// Idle / ConfirmDanger / Error with editable input.
	switch keyStr {
	case "esc":
		return m, tea.Batch(m.applyEffects(m.fsm.Cancel())...)

	case "shift+enter", "ctrl+j":
		m.ed.InsertNewline()
		m.updateSlashMatches()
		return m, nil

	case "tab":
		if len(m.slashMatches) > 0 && strings.HasPrefix(strings.TrimSpace(m.ed.Value()), "/") {
			m.ed.SetValue("/" + m.slashMatches[0].name + " ")
			m.updateSlashMatches()
			return m, nil
		}
		if m.ed.IsEmpty() {
			return m, tea.Batch(m.applyEffects(m.fsm.InsertSuggested())...)
		}
		return m, nil

	case "enter":
		if m.ed.IsEmpty() {
			return m, tea.Batch(m.applyEffects(m.fsm.ExecuteSuggested())...)
		}
		prompt := strings.TrimSpace(m.ed.Value())
		if prompt == "" {
			return m, nil
		}
		var cmds []tea.Cmd
		if cmd := m.flushCompletedToScrollback(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		m.ed.PushHistory(prompt)
		m.ed.Clear()
		m.slashMatches = nil
		cmds = append(cmds, m.applyEffects(m.fsm.SubmitPrompt(prompt))...)
		return m, tea.Batch(cmds...)

	case "s":
		if m.ed.IsEmpty() && (m.fsm.State == agent.StateIdle || m.fsm.State == agent.StateConfirmDanger) {
			if sc, ok := m.fsm.LatestSuggestedCommand(); ok && sc.IsDangerous() {
				if m.fsm.State == agent.StateConfirmDanger {
					m.fsm.State = agent.StateIdle
				}
				return m, m.runSandboxDryRunCmd(sc.Command)
			}
		}
	}

	if m.fsm.State == agent.StateConfirmDanger {
		m.fsm.State = agent.StateIdle
	}
	m.ed.HandleKey(msg)
	m.updateSlashMatches()
	return m, nil
}

func (m *Model) flushCompletedToScrollback() tea.Cmd {
	if m.pushedEvents >= len(m.fsm.Events) {
		return nil
	}
	slice := m.fsm.Events[m.pushedEvents:]
	rendered := renderTurns(slice, "", nil, m.width, spinnerFrames[0], "", false)
	m.pushedEvents = len(m.fsm.Events)
	if strings.TrimSpace(rendered) == "" {
		return nil
	}
	return tea.Println(rendered)
}

func (m *Model) updateSlashMatches() {
	val := strings.TrimSpace(m.ed.Value())
	if !strings.HasPrefix(val, "/") || strings.Contains(val, " ") || strings.Contains(val, "\n") {
		m.slashMatches = nil
		return
	}
	prefix := strings.ToLower(strings.TrimPrefix(val, "/"))
	var matches []slashCommand
	for _, cmd := range m.slashCmds {
		if prefix == "" || strings.Contains(strings.ToLower(cmd.name), prefix) {
			matches = append(matches, cmd)
		}
	}
	if len(matches) > 4 {
		matches = matches[:4]
	}
	m.slashMatches = matches
}

func (m *Model) applyEffects(effects []agent.Effect) []tea.Cmd {
	var cmds []tea.Cmd
	startedSpinner := false
	for _, eff := range effects {
		switch eff.Kind {
		case agent.EffectPersistEvent:
			if m.deps.SessionStore != nil && m.deps.SessionID != "" {
				if payload, err := eff.Event.MarshalPayload(); err == nil {
					_ = m.deps.SessionStore.AppendEvent(m.deps.SessionID, string(eff.Event.Kind), payload)
				}
			}

		case agent.EffectArchiveSession:
			m.pushedEvents = 0
			m.sessionUsage = session.UsageSummary{}
			if m.deps.SessionStore != nil && m.deps.SessionID != "" {
				oldID := m.deps.SessionID
				_ = m.deps.SessionStore.Archive(oldID)
				newID := fmt.Sprintf("sess_%d", time.Now().UnixNano())
				m.deps.SessionID = newID
				_, _ = m.deps.SessionStore.CreateSession(newID, m.fsm.WorkingDir, m.fsm.VCSRoot)
				m.switchSnapshotSession(oldID, newID)
			}
			if m.deps.FileTracker != nil {
				_ = m.deps.FileTracker.UnmarshalJSON(nil)
			}

		case agent.EffectDiff:
			m.handleDiffEffect(eff.TargetPath)

		case agent.EffectUndo:
			m.handleUndoEffect(eff.TargetPath)

		case agent.EffectListSessions:
			m.handleListSessionsEffect()

		case agent.EffectResumeSession:
			m.handleResumeSessionEffect(eff.SessionID)

		case agent.EffectForkSession:
			m.handleForkSessionEffect()

		case agent.EffectExportSession:
			m.handleExportSessionEffect(eff.Format)

		case agent.EffectFix:
			cmds = append(cmds, m.handleFixEffect(eff.Args)...)

		case agent.EffectSaveRunbook:
			m.handleSaveRunbookEffect(eff.Args)

		case agent.EffectRemember:
			m.handleRememberEffect(eff.Args)

		case agent.EffectCost:
			m.handleCostEffect()

		case agent.EffectExecutePlanStep:
			cmds = append(cmds, m.executePlanStepCmd(eff.PlanStepIdx, eff.PlanStep))
			if !startedSpinner {
				cmds = append(cmds, tickSpinner())
				startedSpinner = true
			}

		case agent.EffectSaveModel:
			if m.deps.ConfigPath != "" {
				_ = config.SaveModel(m.deps.ConfigPath, eff.Model)
			}

		case agent.EffectSetTarget:
			tgt := eff.Target
			if tgt == nil && eff.TargetURI != "" {
				tgt, _ = target.ParseTarget(eff.TargetURI)
			}
			if lt, ok := tgt.(*target.LocalTarget); ok {
				lt.Tracker = m.deps.FileTracker
				lt.Snapshots = m.deps.SnapshotStore
			}
			if tgt != nil {
				m.deps.Target = tgt
			}
			if eff.TargetURI != "" && eff.TargetURI != string(target.KindLocal) {
				m.deps.SystemContext.Target = eff.TargetURI
			} else {
				m.deps.SystemContext.Target = ""
			}

		case agent.EffectSavePermission:
			if eff.PermFile != "" {
				_ = permissions.WriteRule(eff.PermFile, eff.PermRule, "allow")
				if resolved, err := permissions.NewResolver(m.fsm.WorkingDir, m.fsm.GlobalPermPath); err == nil {
					m.fsm.Permissions = resolved
				}
			}

		case agent.EffectScheduleDangerTimeout:
			id := eff.TimeoutID
			cmds = append(cmds, tea.Tick(5*time.Second, func(time.Time) tea.Msg {
				return dangerTimeoutMsg{id: id}
			}))

		case agent.EffectCancelStream:
			if m.streamCancel != nil {
				m.streamCancel()
				m.streamCancel = nil
			}
			m.streamGen++

		case agent.EffectCancelTools:
			for id, cancel := range m.toolCancels {
				cancel()
				delete(m.toolCancels, id)
			}
			clear(m.toolPreviews)

		case agent.EffectStartStream:
			cmds = append(cmds, m.startStreamCmd())
			if !startedSpinner {
				cmds = append(cmds, tickSpinner())
				startedSpinner = true
			}

		case agent.EffectExecuteTool:
			m.permCursor = 0
			cmds = append(cmds, m.executeToolCmd(eff.Tool))
			if !startedSpinner {
				cmds = append(cmds, tickSpinner())
				startedSpinner = true
			}

		case agent.EffectExit:
			m.exiting = true
			switch eff.ExitAction {
			case agent.ExitExecute:
				m.result = Result{Kind: ExitExecute, Command: eff.ExitCmd}
			case agent.ExitInsert:
				m.result = Result{Kind: ExitInsert, Command: eff.ExitCmd}
			default:
				m.result = Result{Kind: ExitCancel}
			}
			cmds = append(cmds, tea.Quit)
		}
	}
	return cmds
}

func (m *Model) appendOutOfBand(content string) {
	m.fsm.Events = append(m.fsm.Events, agent.ConversationEvent{
		Kind:    agent.EventOutOfBand,
		Content: content,
	})
}

func (m *Model) switchSnapshotSession(oldID, newID string) {
	if m.deps.SnapshotStore == nil || newID == "" {
		return
	}
	dir := m.deps.SnapshotStore.Dir()
	if dir != "" && filepath.Base(dir) == oldID {
		m.deps.SnapshotStore = tools.NewSnapshotStore(filepath.Join(filepath.Dir(dir), newID))
	}
}

func resolvePathForWorkingDir(raw, workingDir string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && workingDir != "" && !filepath.IsAbs(trimmed) &&
		trimmed != "~" && !strings.HasPrefix(trimmed, "~/") && !strings.HasPrefix(trimmed, "$") {
		trimmed = filepath.Join(workingDir, trimmed)
	}
	return tools.ResolveToolPath(trimmed)
}

func (m *Model) handleDiffEffect(targetPath string) {
	if m.deps.SnapshotStore == nil {
		m.appendOutOfBand("No snapshot store configured for this session.")
		return
	}
	if strings.TrimSpace(targetPath) != "" {
		resolved := resolvePathForWorkingDir(targetPath, m.fsm.WorkingDir)
		diff, err := m.deps.SnapshotStore.Diff(resolved)
		if err != nil {
			m.appendOutOfBand(fmt.Sprintf("Diff failed: %v", err))
			return
		}
		if diff == "" {
			m.appendOutOfBand(fmt.Sprintf("No changes for `%s`.", paths.DisplayFromHome(resolved)))
			return
		}
		m.appendOutOfBand("```diff\n" + strings.TrimRight(diff, "\n") + "\n```")
		return
	}

	diffs, err := m.deps.SnapshotStore.DiffAll()
	if err != nil {
		m.appendOutOfBand(fmt.Sprintf("Diff failed: %v", err))
		return
	}
	if len(diffs) == 0 {
		m.appendOutOfBand("No modified snapshotted files in this session.")
		return
	}

	var b strings.Builder
	b.WriteString("```diff\n")
	for i, d := range diffs {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRight(d.UnifiedDiff, "\n"))
		b.WriteByte('\n')
	}
	b.WriteString("```")
	m.appendOutOfBand(b.String())
}

func (m *Model) handleUndoEffect(targetPath string) {
	if m.deps.SnapshotStore == nil {
		m.appendOutOfBand("No snapshot store configured for this session.")
		return
	}

	var restored []string
	if strings.TrimSpace(targetPath) != "" {
		resolved := resolvePathForWorkingDir(targetPath, m.fsm.WorkingDir)
		if err := m.deps.SnapshotStore.Restore(resolved); err != nil {
			m.appendOutOfBand(fmt.Sprintf("Undo failed: %v", err))
			return
		}
		restored = []string{resolved}
	} else {
		var err error
		restored, err = m.deps.SnapshotStore.RestoreAll()
		if err != nil {
			m.appendOutOfBand(fmt.Sprintf("Undo failed: %v", err))
			return
		}
		if len(restored) == 0 {
			m.appendOutOfBand("No snapshotted files to restore in this session.")
			return
		}
	}

	m.syncTrackerAfterRestore(restored)

	var b strings.Builder
	fmt.Fprintf(&b, "Restored %d file(s):", len(restored))
	for _, p := range restored {
		fmt.Fprintf(&b, "\n- `%s`", paths.DisplayFromHome(p))
	}
	m.appendOutOfBand(b.String())
}

func (m *Model) syncTrackerAfterRestore(restored []string) {
	if m.deps.FileTracker == nil {
		return
	}
	for _, p := range restored {
		resolved := tools.ResolveToolPath(p)
		data, err := os.ReadFile(resolved)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			continue
		}
		m.deps.FileTracker.Record(resolved, data, info.ModTime())
	}
	if m.deps.SessionStore != nil && m.deps.SessionID != "" {
		if raw, err := m.deps.FileTracker.MarshalJSON(); err == nil {
			_ = m.deps.SessionStore.SetMetadata(m.deps.SessionID, "file_tracker", string(raw))
		}
	}
}

func (m *Model) handleListSessionsEffect() {
	if m.deps.SessionStore == nil {
		m.appendOutOfBand("Session store is unavailable.")
		return
	}
	summaries, err := m.deps.SessionStore.ListSessions(20, false)
	if err != nil {
		m.appendOutOfBand(fmt.Sprintf("Failed to list sessions: %v", err))
		return
	}
	if len(summaries) == 0 {
		m.appendOutOfBand("No sessions found.")
		return
	}

	var b strings.Builder
	b.WriteString("**Recent sessions**")
	for _, s := range summaries {
		tag := ""
		if s.ID == m.deps.SessionID {
			tag = " _(current)_"
		}
		line := fmt.Sprintf("\n- `%s`%s — %d events, %s (%s)",
			s.ID, tag, s.EventCount, s.UpdatedAt.Local().Format("2006-01-02 15:04"), paths.DisplayFromHome(s.CWD))
		if s.Preview != "" {
			line += " — " + s.Preview
		}
		b.WriteString(line)
	}
	m.appendOutOfBand(b.String())
}

func (m *Model) handleResumeSessionEffect(targetID string) {
	if m.deps.SessionStore == nil {
		m.appendOutOfBand("Session store is unavailable.")
		return
	}
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		var err error
		targetID, err = m.findLatestOtherSession()
		if err != nil {
			m.appendOutOfBand(fmt.Sprintf("Failed to find session: %v", err))
			return
		}
		if targetID == "" {
			m.appendOutOfBand("No other session found to resume.")
			return
		}
	}

	sess, err := m.deps.SessionStore.GetSession(targetID)
	if err != nil {
		m.appendOutOfBand(fmt.Sprintf("Failed to load session `%s`: %v", targetID, err))
		return
	}
	if sess == nil {
		m.appendOutOfBand(fmt.Sprintf("Session `%s` not found.", targetID))
		return
	}

	stored, err := m.deps.SessionStore.LoadEvents(targetID)
	if err != nil {
		m.appendOutOfBand(fmt.Sprintf("Failed to load events for `%s`: %v", targetID, err))
		return
	}

	loaded := make([]agent.ConversationEvent, 0, len(stored))
	for _, se := range stored {
		ev, uErr := agent.UnmarshalConversationEvent(se.Payload)
		if uErr != nil {
			continue
		}
		loaded = append(loaded, ev)
	}

	if m.deps.FileTracker == nil {
		m.deps.FileTracker = tools.NewFileReadTracker()
	}
	_ = m.deps.FileTracker.UnmarshalJSON(nil)
	if rawTracker, ok, err := m.deps.SessionStore.GetMetadata(targetID, "file_tracker"); err == nil && ok && rawTracker != "" {
		_ = m.deps.FileTracker.UnmarshalJSON([]byte(rawTracker))
	}

	oldID := m.deps.SessionID
	m.deps.SessionID = targetID
	m.switchSnapshotSession(oldID, targetID)
	m.fsm.Events = loaded
	m.fsm.ViewStart = 0
	m.pushedEvents = 0
	m.fsm.StreamingText = ""
	m.fsm.LastError = ""
	m.fsm.Queue = nil
	m.fsm.CurrentToolIdx = 0
	m.fsm.ActivePlan = nil
	m.fsm.PlanCursor = 0
	m.sessionUsage = session.UsageSummary{}
	m.fsm.SessionFileAllowed = make(map[string]bool)
	m.fsm.State = agent.StateIdle

	m.appendOutOfBand(fmt.Sprintf("Resumed session `%s` (%d events).", targetID, len(loaded)))
}

func (m *Model) findLatestOtherSession() (string, error) {
	for _, includeArchived := range []bool{false, true} {
		summaries, err := m.deps.SessionStore.ListSessions(20, includeArchived)
		if err != nil {
			return "", err
		}
		for _, s := range summaries {
			if s.ID != m.deps.SessionID {
				return s.ID, nil
			}
		}
	}
	return "", nil
}

func (m *Model) handleForkSessionEffect() {
	if m.deps.SessionStore == nil || m.deps.SessionID == "" {
		m.appendOutOfBand("Session store is unavailable.")
		return
	}
	oldID := m.deps.SessionID
	newID := fmt.Sprintf("sess_%d", time.Now().UnixNano())
	if newID == oldID {
		newID = fmt.Sprintf("sess_%d", time.Now().UnixNano()+1)
	}
	if _, err := m.deps.SessionStore.ForkSession(oldID, newID, m.fsm.WorkingDir, m.fsm.VCSRoot); err != nil {
		m.appendOutOfBand(fmt.Sprintf("Failed to fork session: %v", err))
		return
	}
	m.deps.SessionID = newID
	m.switchSnapshotSession(oldID, newID)
	m.appendOutOfBand(fmt.Sprintf("Forked session `%s` into `%s`.", oldID, newID))
}

func (m *Model) handleFixEffect(args string) []tea.Cmd {
	if m.deps.SessionStore == nil {
		m.appendOutOfBand("Session store is unavailable.")
		return nil
	}
	failed, err := m.deps.SessionStore.LastFailedShellEvent(m.fsm.WorkingDir, m.fsm.VCSRoot)
	if err != nil {
		m.appendOutOfBand(fmt.Sprintf("Failed to look up failed command: %v", err))
		return nil
	}
	if failed == nil {
		m.appendOutOfBand("No failed command recorded for this directory or repository.")
		return nil
	}
	return m.applyEffects(m.fsm.SubmitPrompt(session.FormatFixPrompt(*failed, args)))
}

func (m *Model) handleExportSessionEffect(format string) {
	if m.deps.SessionStore == nil || m.deps.SessionID == "" {
		m.appendOutOfBand("Session store is unavailable.")
		return
	}
	switch format {
	case "sh":
		script, err := m.deps.SessionStore.ExportShellScript(m.deps.SessionID)
		if err != nil {
			m.appendOutOfBand(fmt.Sprintf("Export failed: %v", err))
			return
		}
		m.appendOutOfBand("```bash\n" + strings.TrimRight(script, "\n") + "\n```")
	default:
		md, err := m.deps.SessionStore.ExportMarkdown(m.deps.SessionID)
		if err != nil {
			m.appendOutOfBand(fmt.Sprintf("Export failed: %v", err))
			return
		}
		m.appendOutOfBand(strings.TrimRight(md, "\n"))
	}
}

func (m *Model) recordUsage(model, provider string, u llm.Usage) {
	m.sessionUsage.PromptTokens += u.PromptTokens
	m.sessionUsage.CompletionTokens += u.CompletionTokens
	m.sessionUsage.CachedTokens += u.CachedTokens
	m.sessionUsage.TotalTokens += u.PromptTokens + u.CompletionTokens
	m.sessionUsage.CostUSD += u.EstimatedCostUSD
	m.sessionUsage.RequestCount++

	if m.deps.SessionStore != nil && m.deps.SessionID != "" {
		_ = m.deps.SessionStore.RecordUsage(session.UsageRecord{
			SessionID:        m.deps.SessionID,
			Model:            model,
			Provider:         provider,
			PromptTokens:     u.PromptTokens,
			CompletionTokens: u.CompletionTokens,
			CachedTokens:     u.CachedTokens,
			CostUSD:          u.EstimatedCostUSD,
		})
	}
}

func (m *Model) handleSaveRunbookEffect(name string) {
	cmds := extractSessionCommands(m.fsm.Events)
	if len(cmds) == 0 {
		m.appendOutOfBand("No commands found in this session to save as a runbook.")
		return
	}
	desc := firstUserPrompt(m.fsm.Events)
	rb := runbook.Distill(name, desc, cmds)
	dir := m.targetRunbookDir()
	savedPath, err := runbook.Save(dir, rb)
	if err != nil {
		m.appendOutOfBand(fmt.Sprintf("Failed to save runbook: %v", err))
		return
	}
	m.appendOutOfBand(fmt.Sprintf("Saved runbook `%s` (%d steps) to `%s`.", rb.Name, len(rb.Steps), paths.DisplayFromHome(savedPath)))
}

func (m *Model) targetRunbookDir() string {
	if m.fsm.ProjectScope != permissions.ScopeHome {
		root := m.fsm.VCSRoot
		if root == "" {
			root = m.fsm.WorkingDir
		}
		if dir := paths.ProjectRunbooksDir(root); dir != "" {
			return dir
		}
	}
	return paths.GlobalRunbooksDir()
}

func (m *Model) handleRememberEffect(args string) {
	rawKey, rawVal, ok := strings.Cut(args, "=")
	key := strings.TrimSpace(rawKey)
	val := strings.TrimSpace(rawVal)
	if !ok || key == "" {
		m.appendOutOfBand("Usage: `/remember <key>=<value>`.")
		return
	}

	var projectFile string
	if m.fsm.ProjectScope != permissions.ScopeHome {
		root := m.fsm.VCSRoot
		if root == "" {
			root = m.fsm.WorkingDir
		}
		projectFile = paths.ProjectMemoryFile(root)
	}
	globalFile := paths.GlobalMemoryFile()

	store := m.deps.MemoryStore
	if store == nil {
		loaded, err := memory.Load(projectFile, globalFile)
		if err != nil {
			m.appendOutOfBand(fmt.Sprintf("Failed to load memory: %v", err))
			return
		}
		store = loaded
		m.deps.MemoryStore = store
	}

	targetFile := globalFile
	scopeLabel := memory.ScopeGlobal
	if projectFile != "" {
		targetFile = projectFile
		scopeLabel = memory.ScopeProject
	}

	if err := store.Set(targetFile, key, val); err != nil {
		m.appendOutOfBand(fmt.Sprintf("Failed to save memory: %v", err))
		return
	}
	m.deps.SystemContext.Memory = store.FormatForPrompt(memory.DefaultPromptBudgetChars)
	m.appendOutOfBand(fmt.Sprintf("Remembered `%s` = %q (%s).", key, val, scopeLabel))
}

func (m *Model) handleCostEffect() {
	sum := m.sessionUsage
	var total session.UsageSummary
	var hasTotal bool

	if m.deps.SessionStore != nil && m.deps.SessionID != "" {
		if sSum, err := m.deps.SessionStore.SessionUsage(m.deps.SessionID); err == nil && sSum.RequestCount > 0 {
			sum = sSum
		}
		if tSum, err := m.deps.SessionStore.TotalUsage(); err == nil && tSum.RequestCount > 0 {
			total = tSum
			hasTotal = true
		}
	}

	if sum.RequestCount == 0 && !hasTotal {
		m.appendOutOfBand("No token usage recorded yet.")
		return
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**Session usage** (%d requests)\n", sum.RequestCount)
	fmt.Fprintf(&b, "- Prompt tokens: %d (cached: %d)\n", sum.PromptTokens, sum.CachedTokens)
	fmt.Fprintf(&b, "- Completion tokens: %d\n", sum.CompletionTokens)
	fmt.Fprintf(&b, "- Total tokens: %d\n", sum.TotalTokens)
	fmt.Fprintf(&b, "- Estimated cost: $%.4f", sum.CostUSD)
	if hasTotal {
		fmt.Fprintf(&b, "\n\n**All-time total** (%d requests, %d tokens): $%.4f", total.RequestCount, total.TotalTokens, total.CostUSD)
	}
	m.appendOutOfBand(b.String())
}

func extractSessionCommands(events []agent.ConversationEvent) []string {
	resultsByID := make(map[string]agent.ConversationEvent)
	for _, ev := range events {
		if ev.Kind == agent.EventToolResult {
			resultsByID[ev.ToolID] = ev
		}
	}

	var cmds []string
	for _, ev := range events {
		if ev.Kind != agent.EventToolCall {
			continue
		}
		if sc, ok := ev.AsSuggestedCommand(); ok {
			cmds = append(cmds, sc.Command)
			continue
		}
		if ev.ToolName == "execute_shell_command" {
			res, done := resultsByID[ev.ToolID]
			if !done || res.IsError || (res.ExitCode != nil && *res.ExitCode != 0) {
				continue
			}
			var args struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal([]byte(ev.ToolArgs), &args); err == nil && strings.TrimSpace(args.Command) != "" {
				cmds = append(cmds, args.Command)
			}
		}
	}
	return cmds
}

func firstUserPrompt(events []agent.ConversationEvent) string {
	for _, ev := range events {
		if ev.Kind == agent.EventUserMessage && strings.TrimSpace(ev.Content) != "" {
			line := strings.TrimSpace(ev.Content)
			if idx := strings.IndexByte(line, '\n'); idx >= 0 {
				line = line[:idx]
			}
			return line
		}
	}
	return "Distilled from asksh session"
}

func (m *Model) executePlanStepCmd(stepIdx int, step plan.Step) tea.Cmd {
	if m.toolCancels == nil {
		m.toolCancels = make(map[string]context.CancelFunc)
	}
	if prevCancel, exists := m.toolCancels["plan"]; exists {
		prevCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.toolCancels["plan"] = cancel

	workDir := m.fsm.WorkingDir
	userShell := m.deps.UserShell
	tgt := m.deps.Target

	execCmd := func(command string) tools.Outcome {
		if tgt != nil && !tgt.IsLocal() {
			return tgt.Exec(ctx, tools.ShellCall{Command: command}, nil)
		}
		return tools.ExecuteShellStreaming(ctx, tools.ShellCall{
			Command: command,
			Dir:     workDir,
			Shell:   userShell,
		}, nil)
	}

	return func() tea.Msg {
		out := execCmd(step.Command)
		exitCode := 0
		if out.ExitCode != nil {
			exitCode = *out.ExitCode
		} else if out.IsError {
			exitCode = 1
		}
		output := out.Content

		if exitCode == 0 && strings.TrimSpace(step.VerifyCommand) != "" {
			vOut := execCmd(step.VerifyCommand)
			vCode := 0
			if vOut.ExitCode != nil {
				vCode = *vOut.ExitCode
			} else if vOut.IsError {
				vCode = 1
			}
			if vCode != 0 {
				exitCode = vCode
				if output != "" && vOut.Content != "" {
					output += "\nverify: " + vOut.Content
				} else if vOut.Content != "" {
					output = "verify: " + vOut.Content
				}
			}
		}

		return planStepDoneMsg{
			stepIdx:  stepIdx,
			exitCode: exitCode,
			output:   output,
		}
	}
}

func (m *Model) startStreamCmd() tea.Cmd {
	if m.streamCancel != nil {
		m.streamCancel()
	}
	m.streamGen++
	gen := m.streamGen
	ctx, cancel := context.WithCancel(context.Background())
	m.streamCancel = cancel
	ch := make(chan streamPacket, 32)
	m.streamCh = ch

	// Build messages and tool definitions synchronously on model goroutine.
	sysPrompt := llm.BuildSystemPrompt(m.deps.SystemContext)
	msgs := make([]llm.Message, 0, 1+len(m.fsm.Events))
	msgs = append(msgs, llm.Message{Role: "system", Content: sysPrompt})
	msgs = append(msgs, agent.EventsToLLMMessages(m.fsm.Events, agent.DefaultContextMaxChars)...)

	hasHistory := m.deps.HistoryStore != nil
	hasSkills := false
	if m.fsm.Skills != nil {
		summaries, _ := m.fsm.Skills.ModelSummaries(skills.DefaultBudgetChars)
		hasSkills = len(summaries) > 0
	}
	var caps config.Capabilities
	if m.fsm.Config != nil {
		caps = m.fsm.Config.Capabilities
	}
	toolDefs := m.fsm.ToolRegistry().Definitions(caps, hasHistory, hasSkills)
	activeModel := m.fsm.EffectiveModel(strings.TrimSpace(m.deps.SystemContext.CurrentBuffer) != "")
	sessID := m.deps.SessionID

	go func() {
		defer close(ch)
		if m.deps.LLMClient == nil || m.deps.ResolvedAuthor == nil {
			ch <- streamPacket{ev: llm.StreamEvent{Kind: llm.EventError, Err: fmt.Errorf("LLM client not configured")}}
			return
		}
		ep, apiKey, err := m.deps.ResolvedAuthor(ctx, activeModel)
		if err != nil {
			ch <- streamPacket{ev: llm.StreamEvent{Kind: llm.EventError, Err: err}}
			return
		}
		prov, _ := llm.ParseProvider(ep.Provider)
		err = m.deps.LLMClient.StreamChat(ctx, ep, apiKey, llm.ChatRequest{
			Messages:  msgs,
			Tools:     toolDefs,
			SessionID: sessID,
		}, func(ev llm.StreamEvent) {
			select {
			case ch <- streamPacket{ev: ev, model: ep.Model, provider: string(prov)}:
			case <-ctx.Done():
			}
		})
		if err != nil && ctx.Err() == nil {
			ch <- streamPacket{ev: llm.StreamEvent{Kind: llm.EventError, Err: err}}
		}
	}()

	return waitStreamMsg(gen, ch)
}

func waitStreamMsg(gen int, ch <-chan streamPacket) tea.Cmd {
	return func() tea.Msg {
		pkt, ok := <-ch
		if !ok {
			return streamWatchClosedMsg{gen: gen}
		}
		return streamMsg{
			gen:      gen,
			model:    pkt.model,
			provider: pkt.provider,
			ev:       pkt.ev,
		}
	}
}

func (m *Model) executeToolCmd(tc agent.PendingToolCall) tea.Cmd {
	if m.toolCancels == nil {
		m.toolCancels = make(map[string]context.CancelFunc)
	}
	if m.toolPreviews == nil {
		m.toolPreviews = make(map[string]chan toolPreviewMsg)
	}
	if prevCancel, exists := m.toolCancels[tc.ID]; exists {
		prevCancel()
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.toolCancels[tc.ID] = cancel
	prevCh := make(chan toolPreviewMsg, 16)
	doneCh := make(chan toolDoneMsg, 1)
	m.toolPreviews[tc.ID] = prevCh

	deps := m.deps
	reg := m.fsm.ToolRegistry()
	skillReg := m.fsm.Skills
	workDir := m.fsm.WorkingDir

	go func() {
		out := executeTUITool(ctx, reg, tc, deps, skillReg, workDir, prevCh)
		close(prevCh)
		doneCh <- toolDoneMsg{toolID: tc.ID, outcome: out}
	}()

	return tea.Batch(waitToolDone(doneCh), waitToolPreview(prevCh))
}

func executeTUITool(
	ctx context.Context,
	reg *tools.Registry,
	tc agent.PendingToolCall,
	deps Deps,
	skillReg *skills.Registry,
	workDir string,
	prevCh chan<- toolPreviewMsg,
) tools.Outcome {
	if reg == nil {
		reg = tools.NewDefaultRegistry()
	}
	env := tools.ExecEnv{
		WorkDir:   workDir,
		UserShell: deps.UserShell,
		Target:    deps.Target,
		Tracker:   deps.FileTracker,
		Snapshots: deps.SnapshotStore,
		History:   deps.HistoryStore,
		Skills:    skillReg,
		OnPreview: func(lines []string) {
			select {
			case prevCh <- toolPreviewMsg{toolID: tc.ID, lines: lines}:
			default:
			}
		},
	}
	out := reg.Execute(ctx, tc.Name, tc.ArgsJSON, env)
	if tc.Name == "read_file" && !out.IsError && deps.SessionStore != nil && deps.SessionID != "" && deps.FileTracker != nil {
		if raw, err := deps.FileTracker.MarshalJSON(); err == nil {
			_ = deps.SessionStore.SetMetadata(deps.SessionID, "file_tracker", string(raw))
		}
	}
	return out
}

func waitToolPreview(ch <-chan toolPreviewMsg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func waitToolDone(ch <-chan toolDoneMsg) tea.Cmd {
	return func() tea.Msg {
		return <-ch
	}
}

func tickSpinner() tea.Cmd {
	return tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg {
		return spinnerTickMsg{}
	})
}

func (m *Model) checkUpdateCmd() tea.Cmd {
	fn := m.deps.CheckUpdate
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return updateCheckMsg{notice: fn(ctx)}
	}
}

func (m *Model) runSandboxDryRunCmd(command string) tea.Cmd {
	workDir := m.fsm.WorkingDir
	userShell := m.deps.UserShell
	dryRunFn := m.deps.DryRunFn
	if dryRunFn == nil {
		dryRunFn = sandbox.RunDryRun
	}
	return func() tea.Msg {
		res, err := dryRunFn(context.Background(), command, workDir, userShell)
		return sandboxDryRunMsg{
			command: command,
			res:     res,
			err:     err,
		}
	}
}

// View renders the inline terminal UI.
func (m *Model) View() tea.View {
	var sections []string

	showResume := m.deps.ResumeNotice != "" && m.pushedEvents == m.fsm.ViewStart

	unpushed := m.fsm.Events
	if m.pushedEvents < len(m.fsm.Events) {
		unpushed = m.fsm.Events[m.pushedEvents:]
	} else {
		unpushed = nil
	}

	showSpinner := !m.exiting && (m.fsm.State == agent.StateStreaming || m.fsm.State == agent.StateRunningTools)
	statusLabel := ""
	if m.fsm.State == agent.StateStreaming {
		statusLabel = "Thinking..."
	} else if m.fsm.State == agent.StateRunningTools {
		statusLabel = "Running tool..."
	}

	conv := renderTurns(
		unpushed,
		m.fsm.StreamingText,
		m.fsm.Queue,
		m.width,
		spinnerFrames[m.spinnerIdx],
		statusLabel,
		showSpinner,
	)

	if m.exiting {
		if showResume {
			sections = append(sections, dimStyle.Render(m.deps.ResumeNotice))
		}
		if conv != "" {
			sections = append(sections, conv)
		}
		return tea.NewView(strings.Join(sections, "\n\n"))
	}

	updateRendered := ""
	if m.updateNotice != nil {
		updateRendered = renderUpdateNotice(*m.updateNotice, m.width)
	}

	if showResume && conv == "" && updateRendered != "" {
		sections = append(sections, dimStyle.Render(m.deps.ResumeNotice)+"\n"+updateRendered)
		updateRendered = ""
	} else if showResume {
		sections = append(sections, dimStyle.Render(m.deps.ResumeNotice))
	}

	if conv != "" {
		sections = append(sections, conv)
	}

	if m.fsm.State == agent.StateError && m.fsm.LastError != "" {
		sections = append(sections, "  "+boldRedStyle.Render("Error: ")+redStyle.Render(m.fsm.LastError))
	}

	if updateRendered != "" {
		sections = append(sections, updateRendered)
	}

	switch m.fsm.State {
	case agent.StateAwaitingPermission:
		if tc, ok := m.fsm.CurrentPermissionTool(); ok {
			sections = append(sections, renderPermissionPrompt(tc, m.fsm.ProjectScope, m.permCursor, m.width))
		}
	case agent.StateModelPicker:
		sections = append(sections, renderModelPicker(m, m.width))
	case agent.StateReviewPlan:
		if m.fsm.ActivePlan != nil {
			sections = append(sections, renderPlanReview(m.fsm.ActivePlan, m.fsm.PlanCursor, m.width))
		}
	default:
		sections = append(sections, m.renderInputBox())
	}

	return tea.NewView(strings.Join(sections, "\n\n"))
}

func (m *Model) renderInputBox() string {
	boxWidth := max(24, m.width-2)
	innerWidth := max(16, boxWidth-4)
	body := m.ed.Render(innerWidth, m.inputActive())
	box := boxBorderStyle.Width(boxWidth).Render(body)

	header := dimStyle.Render("  asksh")
	if m.fsm.ActiveModel != "" {
		header += dimStyle.Render(" (" + m.fsm.ActiveModel + ")")
	}
	if m.fsm.TargetURI != "" && m.fsm.TargetURI != string(target.KindLocal) {
		header += dimStyle.Render(" [" + m.fsm.TargetURI + "]")
	}
	footer := dimStyle.Render("  " + m.footerText())

	out := header + "\n" + box + "\n" + footer
	if len(m.slashMatches) > 0 {
		var rows []string
		for i, sc := range m.slashMatches {
			row := "  " + blueStyle.Render("/"+sc.name) + " - " + sc.description
			if i == 0 {
				row += dimStyle.Italic(true).Render(" [Tab] Insert")
			}
			rows = append(rows, row)
		}
		out += "\n" + strings.Join(rows, "\n")
	}
	return out
}

func (m *Model) footerText() string {
	switch m.fsm.State {
	case agent.StateConfirmDanger:
		return "[Enter] Confirm dangerous command  [s] Dry-run  [Esc] Cancel"
	case agent.StateStreaming, agent.StateRunningTools:
		return "[Esc] Cancel"
	case agent.StateError:
		return "[Enter]/[r] Retry  [Esc] Exit"
	default:
		if sc, ok := m.fsm.LatestSuggestedCommand(); ok && m.ed.IsEmpty() {
			if sc.IsDangerous() {
				return "[Enter] Execute suggested command  [Tab] Insert command  [s] Dry-run"
			}
			return "[Enter] Execute suggested command  [Tab] Insert command"
		}
		return "[Enter] Send  [Shift+Enter] New line  [Esc] Exit"
	}
}

// Run starts Bubble Tea in inline mode and returns the final Result.
func Run(fsm *agent.FSM, deps Deps) (Result, error) {
	model := NewModel(fsm, deps)
	p := tea.NewProgram(model)
	finalModel, err := p.Run()
	if err != nil {
		return Result{Kind: ExitCancel}, err
	}
	if m, ok := finalModel.(*Model); ok {
		return m.Result(), nil
	}
	return Result{Kind: ExitCancel}, nil
}
