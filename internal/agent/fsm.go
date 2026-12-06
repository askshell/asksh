package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/plan"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/target"
	"github.com/rselbach/asksh/internal/tools"
)

// State represents the discrete phase of the agent FSM.
type State int

const (
	StateIdle State = iota
	StateConfirmDanger
	StateStreaming
	StateAwaitingPermission
	StateRunningTools
	StateModelPicker
	StateReviewPlan
	StateError
)

// PermissionChoice represents a user selection on a permission prompt.
type PermissionChoice int

const (
	PermAllowOnce PermissionChoice = iota
	PermAllowFileSession
	PermAlwaysAllowProject
	PermAlwaysAllowGlobal
	PermDeny
)

// ExitAction indicates how the application should exit.
type ExitAction int

const (
	ExitNone ExitAction = iota
	ExitExecute
	ExitInsert
	ExitCancel
)

// PendingToolCall describes a non-suggest tool call queued or executing in the current turn.
type PendingToolCall struct {
	ID         string
	Name       string
	ArgsJSON   string
	ReadOnly   bool
	PermReq     permissions.Request
	Rule        permissions.Rule
	Summary     string
	Danger      string
	DangerNotes string
	Preflight   *permissions.PreflightReport
	Done        bool
	Outcome    tools.Outcome
	ShellLines []string
}

// EffectKind identifies a side effect requested by the FSM.
type EffectKind int

const (
	EffectStartStream EffectKind = iota
	EffectExecuteTool
	EffectSavePermission
	EffectPersistEvent
	EffectArchiveSession
	EffectSaveModel
	EffectScheduleDangerTimeout
	EffectCancelStream
	EffectCancelTools
	EffectExit
	EffectDiff
	EffectUndo
	EffectListSessions
	EffectResumeSession
	EffectForkSession
	EffectExportSession
	EffectFix
	EffectSaveRunbook
	EffectRemember
	EffectCost
	EffectExecutePlanStep
	EffectSetTarget
)

// Effect is a data-only side-effect command returned by FSM transitions for the driver to execute.
type Effect struct {
	Kind        EffectKind
	Event       ConversationEvent
	Tool        PendingToolCall
	PermFile    string
	PermRule    permissions.Rule
	Model       string
	TimeoutID   uint64
	ExitAction  ExitAction
	ExitCmd     string
	TargetPath  string
	TargetURI   string
	Target      target.Target
	SessionID   string
	Format      string
	Args        string
	PlanStepIdx int
	PlanStep    plan.Step
}

// FSM is the pure state machine controlling conversation turns, tool approvals, and commands.
type FSM struct {
	State           State
	Events          []ConversationEvent
	ViewStart       int
	StreamingText   string
	ActiveModel     string
	ModelOverridden bool
	LastError       string
	DangerTimeout   uint64
	nextTimeoutID   uint64
	Queue           []PendingToolCall
	CurrentToolIdx  int
	InFlight        map[string]bool
	ActivePlan      *plan.Plan
	PlanCursor      int
	TargetURI       string
	TargetEnv       string

	// Dependencies injected for pure decision checks (read-only during Handle).
	Config             *config.Config
	Permissions        *permissions.Resolver
	Skills             *skills.Registry
	Tools              *tools.Registry
	WorkingDir         string
	VCSRoot            string
	SessionFileAllowed map[string]bool
	ProjectScope       permissions.ProjectScope
	ProjectPermPath    string
	GlobalPermPath     string
}

// NewFSM constructs an initialized FSM.
func NewFSM(
	cfg *config.Config,
	perms *permissions.Resolver,
	reg *skills.Registry,
	workingDir, vcsRoot, globalPermPath string,
	events []ConversationEvent,
	viewStart int,
) *FSM {
	scope := permissions.DetectProjectScope(vcsRoot, workingDir)
	projectRoot := vcsRoot
	if projectRoot == "" {
		projectRoot = workingDir
	}
	var projectPermPath string
	if scope != permissions.ScopeHome && projectRoot != "" {
		projectPermPath = permissions.ProjectPermissionsFile(projectRoot)
	}

	activeModel := ""
	if cfg != nil {
		activeModel = cfg.Model
	}

	return &FSM{
		State:              StateIdle,
		Events:             events,
		ViewStart:          viewStart,
		ActiveModel:        activeModel,
		TargetURI:          "local",
		InFlight:           make(map[string]bool),
		Config:             cfg,
		Permissions:        perms,
		Skills:             reg,
		Tools:              tools.NewDefaultRegistry(),
		WorkingDir:         workingDir,
		VCSRoot:            vcsRoot,
		SessionFileAllowed: make(map[string]bool),
		ProjectScope:       scope,
		ProjectPermPath:    projectPermPath,
		GlobalPermPath:     globalPermPath,
	}
}

// ActiveTargetURI returns the active target URI, defaulting to "local".
func (f *FSM) ActiveTargetURI() string {
	if f == nil || strings.TrimSpace(f.TargetURI) == "" {
		return string(target.KindLocal)
	}
	return f.TargetURI
}

// ToolRegistry returns the FSM's tool registry, defaulting to a new default registry if nil.
func (f *FSM) ToolRegistry() *tools.Registry {
	if f != nil && f.Tools != nil {
		return f.Tools
	}
	return tools.NewDefaultRegistry()
}

// EffectiveModel returns the model ID or alias for the next stream turn,
// applying opt-in routing when enabled unless overridden via --model or /model.
func (f *FSM) EffectiveModel(hasBuffer bool) string {
	if f == nil {
		return ""
	}
	if f.ModelOverridden || f.Config == nil || !f.Config.Routing.Enabled {
		return f.ActiveModel
	}
	prompt, hasPriorTools := latestTurnRoutingInput(f.Events, f.ViewStart)
	return llm.SelectModel(prompt, hasPriorTools, hasBuffer, llm.RoutingOptions{
		Enabled:     f.Config.Routing.Enabled,
		FastModel:   f.Config.Routing.FastModel,
		StrongModel: f.Config.Routing.StrongModel,
	}, f.ActiveModel)
}

func latestTurnRoutingInput(events []ConversationEvent, viewStart int) (string, bool) {
	start := min(max(viewStart, 0), len(events))
	hasPriorTools := false
	for i := len(events) - 1; i >= start; i-- {
		ev := events[i]
		switch ev.Kind {
		case EventToolCall, EventToolResult:
			hasPriorTools = true
		case EventUserMessage, EventSkillInvocation:
			return ev.Content, hasPriorTools
		}
	}
	return "", hasPriorTools
}

// LatestSuggestedCommand returns the most recent visible suggested command, if any.
func (f *FSM) LatestSuggestedCommand() (SuggestedCommand, bool) {
	start := min(f.ViewStart, len(f.Events))
	for i := len(f.Events) - 1; i >= start; i-- {
		if sc, ok := f.Events[i].AsSuggestedCommand(); ok {
			return sc, true
		}
	}
	return SuggestedCommand{}, false
}

// CurrentPermissionTool returns the tool call currently awaiting permission, if any.
func (f *FSM) CurrentPermissionTool() (PendingToolCall, bool) {
	if f.State != StateAwaitingPermission || f.CurrentToolIdx < 0 || f.CurrentToolIdx >= len(f.Queue) {
		return PendingToolCall{}, false
	}
	return f.Queue[f.CurrentToolIdx], true
}

func (f *FSM) recordEvent(ev ConversationEvent) Effect {
	f.Events = append(f.Events, ev)
	return Effect{Kind: EffectPersistEvent, Event: ev}
}

// SubmitPrompt processes user input (either a slash command or a natural language prompt).
func (f *FSM) SubmitPrompt(raw string) []Effect {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if f.State != StateIdle && f.State != StateConfirmDanger && f.State != StateError {
		return nil
	}

	if strings.HasPrefix(trimmed, "/") {
		return f.handleSlashCommand(trimmed)
	}

	eff := f.recordEvent(ConversationEvent{
		Kind:    EventUserMessage,
		Content: trimmed,
	})
	f.StreamingText = ""
	f.LastError = ""
	f.State = StateStreaming
	return []Effect{eff, {Kind: EffectStartStream}}
}

func (f *FSM) handleSlashCommand(trimmed string) []Effect {
	fields := strings.Fields(trimmed)
	cmd := strings.TrimPrefix(fields[0], "/")
	args := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))

	switch cmd {
	case "help":
		helpText := strings.Join([]string{
			"**Built-in commands**",
			"- `/help` — show commands and keybindings",
			"- `/new` — archive the current session and start fresh",
			"- `/model [name]` — switch model profile or set model ID",
			"- `/diff [path]` — show diffs for files modified in this session",
			"- `/undo [path]` — restore snapshotted file(s) from this session",
			"- `/fix` — diagnose and fix the last failed shell command",
			"- `/sessions` — list recent sessions",
			"- `/resume [id]` — resume a previous session",
			"- `/fork` — fork the current session into a new session",
			"- `/export [md|sh]` — export session as Markdown or shell script",
			"- `/save-runbook <name>` — save session commands as a reusable runbook",
			"- `/remember <key>=<value>` — save a procedural memory entry",
			"- `/cost` — show token usage and estimated cost",
			"- `/target [uri]` — show or switch execution target (local, ssh://, docker://, k8s://)",
			"",
			"**Keybindings**",
			"- `Enter` — send prompt, or run suggested command when input is empty",
			"- `Tab` — insert suggested command onto your shell prompt (or accept slash completion)",
			"- `s` — run a dangerous suggested command in an ephemeral dry-run sandbox (when input is empty)",
			"- `Shift+Enter` / `Ctrl+J` — insert a newline",
			"- `Esc` — cancel streaming/confirmation or exit",
		}, "\n")
		if all := f.Skills.All(); len(all) > 0 {
			helpText += "\n\n**Skills**\n"
			for _, s := range all {
				helpText += fmt.Sprintf("- `/%s` — %s\n", s.Name, s.Description)
			}
			helpText = strings.TrimRight(helpText, "\n")
		}
		f.Events = append(f.Events, ConversationEvent{
			Kind:    EventOutOfBand,
			Content: helpText,
		})
		f.State = StateIdle
		return nil

	case "new":
		f.Events = nil
		f.ViewStart = 0
		f.StreamingText = ""
		f.Queue = nil
		f.CurrentToolIdx = 0
		f.InFlight = make(map[string]bool)
		f.ActivePlan = nil
		f.PlanCursor = 0
		f.SessionFileAllowed = make(map[string]bool)
		f.State = StateIdle
		return []Effect{{Kind: EffectArchiveSession}}

	case "model":
		if args != "" {
			f.ActiveModel = args
			f.ModelOverridden = true
			f.Events = append(f.Events, ConversationEvent{
				Kind:    EventOutOfBand,
				Content: fmt.Sprintf("Model set to `%s`.", args),
			})
			f.State = StateIdle
			return []Effect{{Kind: EffectSaveModel, Model: args}}
		}
		if f.Config != nil && len(f.Config.Models) > 0 {
			f.State = StateModelPicker
			return nil
		}
		f.Events = append(f.Events, ConversationEvent{
			Kind:    EventOutOfBand,
			Content: "No `[[models]]` configured in `config.toml`. Use `/model <model-id>` to set one.",
		})
		f.State = StateIdle
		return nil

	case "diff":
		f.State = StateIdle
		return []Effect{{Kind: EffectDiff, TargetPath: args}}

	case "undo":
		f.State = StateIdle
		return []Effect{{Kind: EffectUndo, TargetPath: args}}

	case "sessions":
		f.State = StateIdle
		return []Effect{{Kind: EffectListSessions}}

	case "resume":
		f.State = StateIdle
		return []Effect{{Kind: EffectResumeSession, SessionID: args}}

	case "fork":
		f.State = StateIdle
		return []Effect{{Kind: EffectForkSession}}

	case "export":
		format := strings.ToLower(strings.TrimSpace(args))
		switch format {
		case "", "md", "markdown":
			format = "md"
		case "sh", "bash", "shell":
			format = "sh"
		default:
			f.Events = append(f.Events, ConversationEvent{
				Kind:    EventOutOfBand,
				Content: fmt.Sprintf("Unsupported export format %q. Usage: `/export [md|sh]`.", args),
			})
			f.State = StateIdle
			return nil
		}
		f.State = StateIdle
		return []Effect{{Kind: EffectExportSession, Format: format}}

	case "fix":
		f.State = StateIdle
		return []Effect{{Kind: EffectFix, Args: args}}

	case "save-runbook":
		name := strings.TrimSpace(args)
		if name == "" {
			f.Events = append(f.Events, ConversationEvent{
				Kind:    EventOutOfBand,
				Content: "Usage: `/save-runbook <name>`.",
			})
			f.State = StateIdle
			return nil
		}
		f.State = StateIdle
		return []Effect{{Kind: EffectSaveRunbook, Args: name}}

	case "remember":
		key, _, ok := strings.Cut(args, "=")
		if !ok || strings.TrimSpace(key) == "" {
			f.Events = append(f.Events, ConversationEvent{
				Kind:    EventOutOfBand,
				Content: "Usage: `/remember <key>=<value>`.",
			})
			f.State = StateIdle
			return nil
		}
		f.State = StateIdle
		return []Effect{{Kind: EffectRemember, Args: args}}

	case "cost":
		f.State = StateIdle
		return []Effect{{Kind: EffectCost}}

	case "target":
		return f.handleTargetCommand(args)

	default:
		if f.Skills != nil {
			if skill, ok := f.Skills.Get(cmd); ok {
				return f.invokeSkill(skill, args)
			}
		}
		f.Events = append(f.Events, ConversationEvent{
			Kind:    EventOutOfBand,
			Content: fmt.Sprintf("Unknown command `/%s`. Type `/help` for available commands.", cmd),
		})
		f.State = StateIdle
		return nil
	}
}

func (f *FSM) handleTargetCommand(args string) []Effect {
	raw := strings.TrimSpace(args)
	if raw == "" {
		msg := fmt.Sprintf("Active target: `%s`.", f.ActiveTargetURI())
		if f.TargetEnv != "" {
			msg = fmt.Sprintf("Active target: `%s` (env: `%s`).", f.ActiveTargetURI(), f.TargetEnv)
		}
		f.Events = append(f.Events, ConversationEvent{
			Kind:    EventOutOfBand,
			Content: msg,
		})
		f.State = StateIdle
		return nil
	}

	tgt, err := target.ParseTarget(raw)
	if err != nil {
		f.Events = append(f.Events, ConversationEvent{
			Kind:    EventOutOfBand,
			Content: fmt.Sprintf("Invalid target %q: %v", raw, err),
		})
		f.State = StateIdle
		return nil
	}

	f.TargetURI = tgt.URI()
	f.TargetEnv = tgt.Env()
	f.SessionFileAllowed = make(map[string]bool)
	f.State = StateIdle

	msg := fmt.Sprintf("Switched target to `%s`.", f.TargetURI)
	if f.TargetEnv != "" {
		msg = fmt.Sprintf("Switched target to `%s` (env: `%s`).", f.TargetURI, f.TargetEnv)
	}
	f.Events = append(f.Events, ConversationEvent{
		Kind:    EventOutOfBand,
		Content: msg,
	})
	return []Effect{{
		Kind:      EffectSetTarget,
		TargetURI: f.TargetURI,
		Target:    tgt,
	}}
}

func (f *FSM) invokeSkill(skill skills.Skill, args string) []Effect {
	rendered, err := skills.Render(context.Background(), skill, args, f.WorkingDir)
	if err != nil {
		f.Events = append(f.Events, ConversationEvent{
			Kind:    EventOutOfBand,
			Content: fmt.Sprintf("Failed to load skill `/%s`: %v", skill.Name, err),
		})
		f.State = StateIdle
		return nil
	}
	f.StreamingText = ""
	f.LastError = ""
	f.State = StateStreaming
	eff := f.recordEvent(ConversationEvent{
		Kind:      EventSkillInvocation,
		SkillName: skill.Name,
		SkillArgs: args,
		Content:   rendered,
	})
	return []Effect{eff, {Kind: EffectStartStream}}
}

// SelectModel selects a model from the picker and returns to Idle.
func (f *FSM) SelectModel(aliasOrModel string) []Effect {
	if f.State != StateModelPicker {
		return nil
	}
	f.ActiveModel = aliasOrModel
	f.ModelOverridden = true
	f.State = StateIdle
	f.Events = append(f.Events, ConversationEvent{
		Kind:    EventOutOfBand,
		Content: fmt.Sprintf("Switched model to `%s`.", aliasOrModel),
	})
	return []Effect{{Kind: EffectSaveModel, Model: aliasOrModel}}
}

// MovePlanCursor moves the selected step cursor in StateReviewPlan by delta.
func (f *FSM) MovePlanCursor(delta int) {
	if f.State != StateReviewPlan || f.ActivePlan == nil || len(f.ActivePlan.Steps) == 0 {
		return
	}
	next := min(max(f.PlanCursor+delta, 0), len(f.ActivePlan.Steps)-1)
	f.PlanCursor = next
	f.ActivePlan.CurrentIdx = next
}

// TogglePlanSkip toggles the currently selected plan step between pending and skipped.
func (f *FSM) TogglePlanSkip() bool {
	if f.State != StateReviewPlan || f.ActivePlan == nil {
		return false
	}
	return f.ActivePlan.ToggleSkip(f.PlanCursor)
}

// ExecutePlanStep starts execution of the selected pending plan step (or next pending step).
func (f *FSM) ExecutePlanStep() []Effect {
	if f.State != StateReviewPlan || f.ActivePlan == nil || len(f.ActivePlan.Steps) == 0 {
		return nil
	}
	idx := f.PlanCursor
	if idx < 0 || idx >= len(f.ActivePlan.Steps) {
		idx = 0
	}
	if f.ActivePlan.Steps[idx].Status != plan.StatusPending {
		next := f.ActivePlan.NextPending()
		if next == -1 {
			if f.ActivePlan.AllResolved() {
				return f.finishPlan()
			}
			return nil
		}
		idx = next
	}
	f.PlanCursor = idx
	f.ActivePlan.MarkRunning(idx)
	f.State = StateRunningTools
	return []Effect{{
		Kind:        EffectExecutePlanStep,
		PlanStepIdx: idx,
		PlanStep:    f.ActivePlan.Steps[idx],
	}}
}

// OnPlanStepCompleted records the result of an executed plan step and advances or completes the plan.
func (f *FSM) OnPlanStepCompleted(idx, exitCode int, output string) []Effect {
	if f.ActivePlan == nil || idx < 0 || idx >= len(f.ActivePlan.Steps) {
		return nil
	}
	f.ActivePlan.MarkCompleted(idx, exitCode, output)
	if f.ActivePlan.AllResolved() {
		return f.finishPlan()
	}
	if next := f.ActivePlan.NextPending(); next >= 0 {
		f.PlanCursor = next
		f.ActivePlan.CurrentIdx = next
	}
	f.State = StateReviewPlan
	return nil
}

func (f *FSM) finishPlan() []Effect {
	if f.ActivePlan != nil {
		f.Events = append(f.Events, ConversationEvent{
			Kind:    EventOutOfBand,
			Content: f.ActivePlan.FormatSummary(),
		})
	}
	f.ActivePlan = nil
	f.PlanCursor = 0
	f.State = StateIdle
	return nil
}

// ExecuteSuggested handles pressing Enter when the input is blank and a command was suggested.
func (f *FSM) ExecuteSuggested() []Effect {
	switch f.State {
	case StateIdle:
		sc, ok := f.LatestSuggestedCommand()
		if !ok {
			return []Effect{{Kind: EffectExit, ExitAction: ExitCancel}}
		}
		if sc.IsDangerous() {
			f.nextTimeoutID++
			f.DangerTimeout = f.nextTimeoutID
			f.State = StateConfirmDanger
			return []Effect{{
				Kind:      EffectScheduleDangerTimeout,
				TimeoutID: f.DangerTimeout,
			}}
		}
		return []Effect{{Kind: EffectExit, ExitAction: ExitExecute, ExitCmd: sc.Command}}

	case StateConfirmDanger:
		sc, ok := f.LatestSuggestedCommand()
		if !ok {
			f.State = StateIdle
			return nil
		}
		return []Effect{{Kind: EffectExit, ExitAction: ExitExecute, ExitCmd: sc.Command}}

	default:
		return nil
	}
}

// InsertSuggested handles pressing Tab when a command was suggested.
func (f *FSM) InsertSuggested() []Effect {
	if f.State != StateIdle && f.State != StateConfirmDanger {
		return nil
	}
	sc, ok := f.LatestSuggestedCommand()
	if !ok {
		return nil
	}
	return []Effect{{Kind: EffectExit, ExitAction: ExitInsert, ExitCmd: sc.Command}}
}

// OnDangerTimeout cancels dangerous command confirmation if the timeout ID matches.
func (f *FSM) OnDangerTimeout(id uint64) []Effect {
	if f.State == StateConfirmDanger && f.DangerTimeout == id {
		f.State = StateIdle
	}
	return nil
}

// Cancel handles Esc/Cancel across states.
func (f *FSM) Cancel() []Effect {
	switch f.State {
	case StateConfirmDanger, StateModelPicker:
		f.State = StateIdle
		return nil

	case StateReviewPlan:
		f.ActivePlan = nil
		f.PlanCursor = 0
		f.State = StateIdle
		return nil

	case StateStreaming:
		var effects []Effect
		if f.StreamingText != "" {
			effects = append(effects, f.recordEvent(ConversationEvent{
				Kind:    EventAssistantText,
				Content: f.StreamingText,
			}))
			f.StreamingText = ""
		}
		f.State = StateIdle
		effects = append(effects, Effect{Kind: EffectCancelStream})
		return effects

	case StateAwaitingPermission, StateRunningTools:
		var effects []Effect
		for i := range f.Queue {
			if !f.Queue[i].Done {
				f.Queue[i].Done = true
				f.Queue[i].Outcome = tools.Outcome{Content: ResultUserCancelled, IsError: true}
				effects = append(effects, f.recordEvent(ConversationEvent{
					Kind:     EventToolResult,
					ToolID:   f.Queue[i].ID,
					ToolName: f.Queue[i].Name,
					Content:  ResultUserCancelled,
					IsError:  true,
				}))
			}
		}
		f.Queue = nil
		f.CurrentToolIdx = 0
		f.InFlight = make(map[string]bool)
		if f.ActivePlan != nil {
			for i := range f.ActivePlan.Steps {
				if f.ActivePlan.Steps[i].Status == plan.StatusRunning {
					f.ActivePlan.MarkCompleted(i, -1, ResultUserCancelled)
				}
			}
			f.ActivePlan = nil
			f.PlanCursor = 0
		}
		f.State = StateIdle
		effects = append(effects, Effect{Kind: EffectCancelTools})
		return effects

	case StateIdle, StateError:
		return []Effect{{Kind: EffectExit, ExitAction: ExitCancel}}

	default:
		return nil
	}
}

// OnTextDelta appends streamed assistant text.
func (f *FSM) OnTextDelta(delta string) {
	if f.State != StateStreaming {
		return
	}
	f.StreamingText += delta
}

// OnToolCallsReady commits accumulated text and queues tool calls from the LLM stream.
func (f *FSM) OnToolCallsReady(calls []llm.ToolCall) []Effect {
	if f.State != StateStreaming {
		return nil
	}

	var effects []Effect
	if f.StreamingText != "" {
		effects = append(effects, f.recordEvent(ConversationEvent{
			Kind:    EventAssistantText,
			Content: f.StreamingText,
		}))
		f.StreamingText = ""
	}

	f.Queue = nil
	f.CurrentToolIdx = 0
	f.InFlight = make(map[string]bool)

	for _, tc := range calls {
		ev := ConversationEvent{
			Kind:     EventToolCall,
			ToolID:   tc.ID,
			ToolName: tc.Function.Name,
			ToolArgs: tc.Function.Arguments,
		}
		if tc.Function.Name == "suggest_command" {
			if sc, ok := ParseSuggestedCommand(tc.Function.Arguments); ok {
				report := permissions.AnalyzeCommand(sc.Command, f.WorkingDir)
				ev.Preflight = &report
			}
		}
		effects = append(effects, f.recordEvent(ev))

		if tc.Function.Name == "suggest_command" {
			// Immediately record synthetic tool_result to preserve OpenAI tool_call/tool_result pairing.
			effects = append(effects, f.recordEvent(ConversationEvent{
				Kind:     EventToolResult,
				ToolID:   tc.ID,
				ToolName: tc.Function.Name,
				Content:  "Displayed suggested command to user.",
			}))
			continue
		}

		if tc.Function.Name == "propose_plan" {
			p, err := plan.ParsePlan(tc.Function.Arguments, f.WorkingDir)
			if err != nil {
				effects = append(effects, f.recordEvent(ConversationEvent{
					Kind:     EventToolResult,
					ToolID:   tc.ID,
					ToolName: tc.Function.Name,
					Content:  fmt.Sprintf("Invalid plan: %v", err),
					IsError:  true,
				}))
				continue
			}
			f.ActivePlan = p
			f.PlanCursor = 0
			// Immediately record synthetic tool_result to preserve OpenAI tool_call/tool_result pairing.
			effects = append(effects, f.recordEvent(ConversationEvent{
				Kind:     EventToolResult,
				ToolID:   tc.ID,
				ToolName: tc.Function.Name,
				Content:  "Displayed proposed plan to user.",
			}))
			continue
		}

		pending := f.buildPendingToolCall(tc)
		f.Queue = append(f.Queue, pending)
	}

	return effects
}

// OnStreamDone finishes the streaming phase: goes Idle (or ReviewPlan) if no tools remain, or starts tool processing.
func (f *FSM) OnStreamDone() []Effect {
	if f.State != StateStreaming {
		return nil
	}

	var effects []Effect
	if f.StreamingText != "" {
		effects = append(effects, f.recordEvent(ConversationEvent{
			Kind:    EventAssistantText,
			Content: f.StreamingText,
		}))
		f.StreamingText = ""
	}

	if len(f.Queue) == 0 {
		if f.ActivePlan != nil {
			f.State = StateReviewPlan
			return effects
		}
		f.State = StateIdle
		return effects
	}

	return append(effects, f.advanceToolQueue()...)
}

// OnStreamError transitions to StateError, resolving any unfinished tool calls cleanly.
func (f *FSM) OnStreamError(err error) []Effect {
	if f.State != StateStreaming {
		return nil
	}
	var effects []Effect
	if f.StreamingText != "" {
		effects = append(effects, f.recordEvent(ConversationEvent{
			Kind:    EventAssistantText,
			Content: f.StreamingText,
		}))
		f.StreamingText = ""
	}
	for i := range f.Queue {
		if !f.Queue[i].Done {
			f.Queue[i].Done = true
			effects = append(effects, f.recordEvent(ConversationEvent{
				Kind:     EventToolResult,
				ToolID:   f.Queue[i].ID,
				ToolName: f.Queue[i].Name,
				Content:  ResultStreamFailed,
				IsError:  true,
			}))
		}
	}
	f.Queue = nil
	f.CurrentToolIdx = 0
	f.InFlight = make(map[string]bool)
	f.LastError = err.Error()
	f.State = StateError
	return effects
}

// Retry restarts streaming after an error.
func (f *FSM) Retry() []Effect {
	if f.State != StateError {
		return nil
	}
	f.LastError = ""
	f.StreamingText = ""
	f.State = StateStreaming
	return []Effect{{Kind: EffectStartStream}}
}

// ResolvePermission handles user input for the currently prompted tool call.
func (f *FSM) ResolvePermission(choice PermissionChoice) []Effect {
	if f.State != StateAwaitingPermission || f.CurrentToolIdx < 0 || f.CurrentToolIdx >= len(f.Queue) {
		return nil
	}
	tc := &f.Queue[f.CurrentToolIdx]
	var effects []Effect

	switch choice {
	case PermDeny:
		tc.Done = true
		tc.Outcome = tools.Outcome{Content: ResultDeniedByUser, IsError: true}
		effects = append(effects, f.recordEvent(ConversationEvent{
			Kind:     EventToolResult,
			ToolID:   tc.ID,
			ToolName: tc.Name,
			Content:  ResultDeniedByUser,
			IsError:  true,
		}))
		f.CurrentToolIdx++
		return append(effects, f.advanceToolQueue()...)

	case PermAllowOnce:
		// Dispatch without saving a rule.

	case PermAllowFileSession:
		if tc.PermReq.FilePath != "" {
			f.SessionFileAllowed[tools.ResolveToolPath(tc.PermReq.FilePath)] = true
		}

	case PermAlwaysAllowProject:
		if f.ProjectPermPath != "" {
			if rule, ok := ruleForSave(*tc, true); ok {
				effects = append(effects, Effect{
					Kind:     EffectSavePermission,
					PermFile: f.ProjectPermPath,
					PermRule: rule,
				})
			}
		}

	case PermAlwaysAllowGlobal:
		if f.GlobalPermPath != "" {
			if rule, ok := ruleForSave(*tc, false); ok {
				effects = append(effects, Effect{
					Kind:     EffectSavePermission,
					PermFile: f.GlobalPermPath,
					PermRule: rule,
				})
			}
		}

	default:
		return nil
	}

	f.markInFlight(tc.ID)
	f.State = StateRunningTools
	f.CurrentToolIdx++
	effects = append(effects, Effect{Kind: EffectExecuteTool, Tool: *tc})
	return effects
}

// OnToolCompleted records the outcome of an executed tool and continues the queue or LLM turn.
func (f *FSM) OnToolCompleted(toolID string, outcome tools.Outcome) []Effect {
	idx := -1
	for i := range f.Queue {
		if f.Queue[i].ID == toolID {
			idx = i
			break
		}
	}
	if idx == -1 || f.Queue[idx].Done {
		return nil
	}

	f.Queue[idx].Done = true
	f.Queue[idx].Outcome = outcome
	delete(f.InFlight, toolID)
	eff := f.recordEvent(ConversationEvent{
		Kind:         EventToolResult,
		ToolID:       toolID,
		ToolName:     f.Queue[idx].Name,
		Content:      outcome.Content,
		IsError:      outcome.IsError,
		EditPreview:  outcome.EditPreview,
		WritePreview: outcome.WritePreview,
		ShellPreview: outcome.ShellPreview,
		ExitCode:     outcome.ExitCode,
		Interrupted:  outcome.Interrupted,
	})

	effects := []Effect{eff}
	if len(f.InFlight) > 0 {
		return effects
	}
	return append(effects, f.advanceToolQueue()...)
}

func (f *FSM) markInFlight(id string) {
	if f.InFlight == nil {
		f.InFlight = make(map[string]bool)
	}
	f.InFlight[id] = true
}

func (f *FSM) advanceToolQueue() []Effect {
	if len(f.InFlight) > 0 {
		return nil
	}

	var effects []Effect
	batchStarted := false
	for f.CurrentToolIdx < len(f.Queue) {
		tc := &f.Queue[f.CurrentToolIdx]
		if tc.Done {
			f.CurrentToolIdx++
			continue
		}

		decision := f.checkPermission(*tc)
		if decision == permissions.Allow && tc.ReadOnly {
			batchStarted = true
			f.markInFlight(tc.ID)
			f.State = StateRunningTools
			effects = append(effects, Effect{Kind: EffectExecuteTool, Tool: *tc})
			f.CurrentToolIdx++
			continue
		}
		if batchStarted {
			return effects
		}

		switch decision {
		case permissions.Allow:
			f.markInFlight(tc.ID)
			f.State = StateRunningTools
			effects = append(effects, Effect{Kind: EffectExecuteTool, Tool: *tc})
			f.CurrentToolIdx++
			return effects

		case permissions.Deny:
			tc.Done = true
			tc.Outcome = tools.Outcome{Content: ResultDeniedByRules, IsError: true}
			effects = append(effects, f.recordEvent(ConversationEvent{
				Kind:     EventToolResult,
				ToolID:   tc.ID,
				ToolName: tc.Name,
				Content:  ResultDeniedByRules,
				IsError:  true,
			}))
			f.CurrentToolIdx++

		case permissions.Ask:
			f.State = StateAwaitingPermission
			return effects
		}
	}

	if batchStarted {
		return effects
	}

	// All queued tools completed; continue conversation with the LLM.
	f.Queue = nil
	f.CurrentToolIdx = 0
	f.InFlight = make(map[string]bool)
	f.StreamingText = ""
	f.State = StateStreaming
	return append(effects, Effect{Kind: EffectStartStream})
}

// RestrictsAlwaysAllow reports whether the permission prompt should omit "Always allow" options.
func (tc PendingToolCall) RestrictsAlwaysAllow() bool {
	if tc.PermReq.Kind != permissions.ToolShell {
		return false
	}
	if tc.Preflight != nil && tc.Preflight.Level != permissions.RiskLow {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(tc.Danger), string(permissions.RiskHigh))
}

func ruleForSave(tc PendingToolCall, projectScoped bool) (permissions.Rule, bool) {
	if tc.RestrictsAlwaysAllow() {
		return permissions.Rule{}, false
	}
	switch tc.PermReq.Kind {
	case permissions.ToolShell, permissions.ToolShellHistory, permissions.ToolLoadSkill, permissions.ToolCommandHelp:
		return permissions.Rule{Tool: string(tc.PermReq.Kind)}, true
	case permissions.ToolRead, permissions.ToolWrite:
		if projectScoped {
			return permissions.Rule{Tool: string(tc.PermReq.Kind)}, true
		}
		return tc.Rule, true
	default:
		return tc.Rule, true
	}
}

func (f *FSM) checkPermission(tc PendingToolCall) permissions.Decision {
	if f.Config != nil && f.Config.Yolo {
		return permissions.Allow
	}
	if tc.PermReq.Kind == permissions.ToolRead || tc.PermReq.Kind == permissions.ToolWrite {
		if tc.PermReq.FilePath != "" && f.SessionFileAllowed[tools.ResolveToolPath(tc.PermReq.FilePath)] {
			return permissions.Allow
		}
	}
	req := tc.PermReq
	if req.TargetEnv == "" {
		req.TargetEnv = f.TargetEnv
	}
	if req.WorkingDir == "" {
		req.WorkingDir = f.WorkingDir
	}
	if !req.IsRemote {
		req.IsRemote = f.ActiveTargetURI() != string(target.KindLocal)
	}
	if req.AutoApproveRisk == "" {
		req.AutoApproveRisk = f.Config.EffectiveAutoApproveRisk()
	}
	return f.Permissions.Check(req)
}

func (f *FSM) buildPendingToolCall(tc llm.ToolCall) PendingToolCall {
	reg := f.ToolRegistry()
	isRemote := f.ActiveTargetURI() != string(target.KindLocal)
	autoApproveRisk := f.Config.EffectiveAutoApproveRisk()
	req, rule, summary, ok := reg.PermissionFor(tc.Function.Name, tc.Function.Arguments, f.WorkingDir)
	if !ok {
		return PendingToolCall{
			ID:       tc.ID,
			Name:     tc.Function.Name,
			ArgsJSON: tc.Function.Arguments,
			PermReq: permissions.Request{
				TargetEnv:       f.TargetEnv,
				WorkingDir:      f.WorkingDir,
				IsRemote:        isRemote,
				AutoApproveRisk: autoApproveRisk,
			},
			Rule:    permissions.Rule{Tool: tc.Function.Name},
			Summary: tc.Function.Name,
		}
	}
	req.TargetEnv = f.TargetEnv
	req.WorkingDir = f.WorkingDir
	req.IsRemote = isRemote
	req.AutoApproveRisk = autoApproveRisk
	if req.Kind == permissions.ToolLoadSkill && f.Skills != nil {
		var args struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		if s, found := f.Skills.Get(args.Name); found {
			req.HasDynamic = skills.HasDynamicCommands(s.Body)
		}
	}
	var preflight *permissions.PreflightReport
	var danger, dangerNotes string
	if req.Kind == permissions.ToolShell {
		var shellArgs struct {
			Danger      string `json:"danger"`
			DangerNotes string `json:"danger_notes"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &shellArgs)
		danger = strings.ToLower(strings.TrimSpace(shellArgs.Danger))
		dangerNotes = strings.TrimSpace(shellArgs.DangerNotes)
		if req.LLMDanger == "" {
			req.LLMDanger = danger
		}
		if strings.TrimSpace(req.Command) != "" {
			report := permissions.AnalyzeCommand(req.Command, f.WorkingDir)
			preflight = &report
		}
	}
	return PendingToolCall{
		ID:          tc.ID,
		Name:        tc.Function.Name,
		ArgsJSON:    tc.Function.Arguments,
		ReadOnly:    reg.IsReadOnly(tc.Function.Name),
		PermReq:     req,
		Rule:        rule,
		Summary:     summary,
		Danger:      danger,
		DangerNotes: dangerNotes,
		Preflight:   preflight,
	}
}
