// Package tui implements the inline Bubble Tea v2 terminal UI for asksh.
package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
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
	ConfigPath     string
	SessionID      string
	ResumeNotice   string
	InitialPrompt  string
	LLMClient      *llm.Client
	SystemContext  llm.SystemContext
	HistoryStore   *history.Store
	SessionStore   *session.Store
	FileTracker    *tools.FileReadTracker
	SnapshotStore  *tools.SnapshotStore
	UserShell      string
	ResolvedAuthor func(ctx context.Context, model string) (config.ResolvedEndpoint, string, error)
	UpdateNotice   *UpdateNotice
	CheckUpdate    func(ctx context.Context) *UpdateNotice
}

type slashCommand struct {
	name        string
	description string
}

type streamMsg struct {
	gen int
	ev  llm.StreamEvent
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

type dangerTimeoutMsg struct {
	id uint64
}

type spinnerTickMsg struct{}

type updateCheckMsg struct {
	notice *UpdateNotice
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
	streamCh     chan llm.StreamEvent

	toolCancel  context.CancelFunc
	toolPreview chan toolPreviewMsg
	toolDoneCh  chan toolDoneMsg
}

// NewModel creates a TUI Model ready for tea.NewProgram or headless testing.
func NewModel(fsm *agent.FSM, deps Deps) *Model {
	cmds := []slashCommand{
		{name: "help", description: "Show commands and keybindings"},
		{name: "new", description: "Archive the current session and start fresh"},
		{name: "model", description: "Switch model profile or set model ID"},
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
		return m, waitToolPreview(m.toolPreview)

	case toolDoneMsg:
		m.toolCancel = nil
		effs := m.fsm.OnToolCompleted(msg.toolID, msg.outcome)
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
			if m.deps.SessionStore != nil && m.deps.SessionID != "" {
				_ = m.deps.SessionStore.Archive(m.deps.SessionID)
				newID := fmt.Sprintf("sess_%d", time.Now().UnixNano())
				m.deps.SessionID = newID
				_, _ = m.deps.SessionStore.CreateSession(newID, m.fsm.WorkingDir, m.fsm.VCSRoot)
			}

		case agent.EffectSaveModel:
			if m.deps.ConfigPath != "" {
				_ = config.SaveModel(m.deps.ConfigPath, eff.Model)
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
			if m.toolCancel != nil {
				m.toolCancel()
				m.toolCancel = nil
			}

		case agent.EffectStartStream:
			cmds = append(cmds, m.startStreamCmd(), tickSpinner())

		case agent.EffectExecuteTool:
			m.permCursor = 0
			cmds = append(cmds, m.executeToolCmd(eff.Tool), tickSpinner())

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

func (m *Model) startStreamCmd() tea.Cmd {
	if m.streamCancel != nil {
		m.streamCancel()
	}
	m.streamGen++
	gen := m.streamGen
	ctx, cancel := context.WithCancel(context.Background())
	m.streamCancel = cancel
	ch := make(chan llm.StreamEvent, 32)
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
	toolDefs := llm.ToolDefinitions(caps, hasHistory, hasSkills)
	activeModel := m.fsm.ActiveModel
	sessID := m.deps.SessionID

	go func() {
		defer close(ch)
		if m.deps.LLMClient == nil || m.deps.ResolvedAuthor == nil {
			ch <- llm.StreamEvent{Kind: llm.EventError, Err: fmt.Errorf("LLM client not configured")}
			return
		}
		ep, apiKey, err := m.deps.ResolvedAuthor(ctx, activeModel)
		if err != nil {
			ch <- llm.StreamEvent{Kind: llm.EventError, Err: err}
			return
		}
		err = m.deps.LLMClient.StreamChat(ctx, ep, apiKey, llm.ChatRequest{
			Messages:  msgs,
			Tools:     toolDefs,
			SessionID: sessID,
		}, func(ev llm.StreamEvent) {
			select {
			case ch <- ev:
			case <-ctx.Done():
			}
		})
		if err != nil && ctx.Err() == nil {
			ch <- llm.StreamEvent{Kind: llm.EventError, Err: err}
		}
	}()

	return waitStreamMsg(gen, ch)
}

func waitStreamMsg(gen int, ch <-chan llm.StreamEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return streamWatchClosedMsg{gen: gen}
		}
		return streamMsg{gen: gen, ev: ev}
	}
}

func (m *Model) executeToolCmd(tc agent.PendingToolCall) tea.Cmd {
	if m.toolCancel != nil {
		m.toolCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.toolCancel = cancel
	prevCh := make(chan toolPreviewMsg, 16)
	doneCh := make(chan toolDoneMsg, 1)
	m.toolPreview = prevCh
	m.toolDoneCh = doneCh

	tracker := m.deps.FileTracker
	snapshots := m.deps.SnapshotStore
	histStore := m.deps.HistoryStore
	skillReg := m.fsm.Skills
	workDir := m.fsm.WorkingDir
	sessStore := m.deps.SessionStore
	sessID := m.deps.SessionID
	userShell := m.deps.UserShell

	go func() {
		defer close(prevCh)
		var out tools.Outcome
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.ArgsJSON), &args)

		switch tc.Name {
		case "read_file":
			p, _ := args["file_path"].(string)
			offset := intArg(args, "offset", 0)
			limit := intArg(args, "limit", 100)
			out = tools.ReadFile(p, offset, limit, tracker)
			if !out.IsError && sessStore != nil && sessID != "" && tracker != nil {
				if raw, err := tracker.MarshalJSON(); err == nil {
					_ = sessStore.SetMetadata(sessID, "file_tracker", string(raw))
				}
			}

		case "edit_file":
			p, _ := args["file_path"].(string)
			oldS, _ := args["old_string"].(string)
			newS, _ := args["new_string"].(string)
			replaceAll, _ := args["replace_all"].(bool)
			out = tools.EditFile(p, oldS, newS, replaceAll, tracker, snapshots)

		case "write_file":
			p, _ := args["file_path"].(string)
			content, _ := args["content"].(string)
			overwrite, _ := args["overwrite"].(bool)
			out = tools.WriteFile(p, content, overwrite, tracker, snapshots)

		case "shell_history":
			q, _ := args["query"].(string)
			limit := intArg(args, "limit", 10)
			out = tools.SearchHistory(q, limit, histStore)

		case "load_skill":
			name, _ := args["name"].(string)
			out = tools.LoadSkill(ctx, name, skillReg, workDir)

		case "execute_shell_command":
			cmdStr, _ := args["command"].(string)
			dir, _ := args["dir"].(string)
			sh, _ := args["shell"].(string)
			if sh == "" {
				sh = userShell
			}
			timeout := intArg(args, "timeout", 30)
			out = tools.ExecuteShellStreaming(ctx, tools.ShellCall{
				Command:     cmdStr,
				Dir:         dir,
				Shell:       sh,
				TimeoutSecs: timeout,
			}, func(lines []string) {
				select {
				case prevCh <- toolPreviewMsg{toolID: tc.ID, lines: lines}:
				default:
				}
			})

		default:
			out = tools.Outcome{Content: fmt.Sprintf("Unknown tool: %s", tc.Name), IsError: true}
		}

		doneCh <- toolDoneMsg{toolID: tc.ID, outcome: out}
	}()

	return tea.Batch(waitToolDone(doneCh), waitToolPreview(prevCh))
}

func intArg(m map[string]any, key string, def int) int {
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return def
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
		return "[Enter] Confirm dangerous command  [Esc] Cancel"
	case agent.StateStreaming, agent.StateRunningTools:
		return "[Esc] Cancel"
	case agent.StateError:
		return "[Enter]/[r] Retry  [Esc] Exit"
	default:
		if _, ok := m.fsm.LatestSuggestedCommand(); ok && m.ed.IsEmpty() {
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
