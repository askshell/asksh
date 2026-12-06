package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/skills"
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
	PermReq    permissions.Request
	Rule       permissions.Rule
	Summary    string
	Done       bool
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
)

// Effect is a data-only side-effect command returned by FSM transitions for the driver to execute.
type Effect struct {
	Kind       EffectKind
	Event      ConversationEvent
	Tool       PendingToolCall
	PermFile   string
	PermRule   permissions.Rule
	Model      string
	TimeoutID  uint64
	ExitAction ExitAction
	ExitCmd    string
	TargetPath string
	SessionID  string
	Format     string
	Args       string
}

// FSM is the pure state machine controlling conversation turns, tool approvals, and commands.
type FSM struct {
	State          State
	Events         []ConversationEvent
	ViewStart      int
	StreamingText  string
	ActiveModel    string
	LastError      string
	DangerTimeout  uint64
	nextTimeoutID  uint64
	Queue          []PendingToolCall
	CurrentToolIdx int
	InFlight       map[string]bool

	// Dependencies injected for pure decision checks (read-only during Handle).
	Config             *config.Config
	Permissions        *permissions.Resolver
	Skills             *skills.Registry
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
		InFlight:           make(map[string]bool),
		Config:             cfg,
		Permissions:        perms,
		Skills:             reg,
		WorkingDir:         workingDir,
		VCSRoot:            vcsRoot,
		SessionFileAllowed: make(map[string]bool),
		ProjectScope:       scope,
		ProjectPermPath:    projectPermPath,
		GlobalPermPath:     globalPermPath,
	}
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
			"",
			"**Keybindings**",
			"- `Enter` — send prompt, or run suggested command when input is empty",
			"- `Tab` — insert suggested command onto your shell prompt (or accept slash completion)",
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
		f.SessionFileAllowed = make(map[string]bool)
		f.State = StateIdle
		return []Effect{{Kind: EffectArchiveSession}}

	case "model":
		if args != "" {
			f.ActiveModel = args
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
	f.State = StateIdle
	f.Events = append(f.Events, ConversationEvent{
		Kind:    EventOutOfBand,
		Content: fmt.Sprintf("Switched model to `%s`.", aliasOrModel),
	})
	return []Effect{{Kind: EffectSaveModel, Model: aliasOrModel}}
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

		pending := f.buildPendingToolCall(tc)
		f.Queue = append(f.Queue, pending)
	}

	return effects
}

// OnStreamDone finishes the streaming phase: goes Idle if no tools remain, or starts tool processing.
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
			effects = append(effects, Effect{
				Kind:     EffectSavePermission,
				PermFile: f.ProjectPermPath,
				PermRule: tc.Rule,
			})
		}

	case PermAlwaysAllowGlobal:
		if f.GlobalPermPath != "" {
			effects = append(effects, Effect{
				Kind:     EffectSavePermission,
				PermFile: f.GlobalPermPath,
				PermRule: tc.Rule,
			})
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

func (f *FSM) checkPermission(tc PendingToolCall) permissions.Decision {
	if f.Config != nil && f.Config.Yolo {
		return permissions.Allow
	}
	if tc.PermReq.Kind == permissions.ToolRead || tc.PermReq.Kind == permissions.ToolWrite {
		if tc.PermReq.FilePath != "" && f.SessionFileAllowed[tools.ResolveToolPath(tc.PermReq.FilePath)] {
			return permissions.Allow
		}
	}
	if f.Permissions == nil {
		if tc.PermReq.Kind == permissions.ToolLoadSkill && !tc.PermReq.HasDynamic {
			return permissions.Allow
		}
		return permissions.Ask
	}
	return f.Permissions.Check(tc.PermReq)
}

func (f *FSM) buildPendingToolCall(tc llm.ToolCall) PendingToolCall {
	var args map[string]any
	_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
	strArg := func(k string) string {
		if v, ok := args[k].(string); ok {
			return v
		}
		return ""
	}

	switch tc.Function.Name {
	case "read_file":
		p := strArg("file_path")
		resolved := tools.ResolveToolPath(p)
		return PendingToolCall{
			ID:       tc.ID,
			Name:     tc.Function.Name,
			ArgsJSON: tc.Function.Arguments,
			ReadOnly: true,
			PermReq: permissions.Request{
				Kind:      permissions.ToolRead,
				FilePath:  p,
				TargetDir: filepath.Dir(resolved),
			},
			Rule:    permissions.Rule{Tool: "Read", Scope: resolved, HasScope: true},
			Summary: fmt.Sprintf("read %s", p),
		}

	case "edit_file", "write_file":
		p := strArg("file_path")
		resolved := tools.ResolveToolPath(p)
		verb := "edit"
		if tc.Function.Name == "write_file" {
			verb = "write to"
		}
		return PendingToolCall{
			ID:       tc.ID,
			Name:     tc.Function.Name,
			ArgsJSON: tc.Function.Arguments,
			PermReq: permissions.Request{
				Kind:      permissions.ToolWrite,
				FilePath:  p,
				TargetDir: filepath.Dir(resolved),
			},
			Rule:    permissions.Rule{Tool: "Write", Scope: resolved, HasScope: true},
			Summary: fmt.Sprintf("%s %s", verb, p),
		}

	case "execute_shell_command":
		cmd := strArg("command")
		return PendingToolCall{
			ID:       tc.ID,
			Name:     tc.Function.Name,
			ArgsJSON: tc.Function.Arguments,
			PermReq: permissions.Request{
				Kind:    permissions.ToolShell,
				Command: cmd,
			},
			Rule:    permissions.Rule{Tool: "Shell", Scope: cmd, HasScope: cmd != ""},
			Summary: fmt.Sprintf("run `%s`", cmd),
		}

	case "shell_history":
		q := strArg("query")
		return PendingToolCall{
			ID:       tc.ID,
			Name:     tc.Function.Name,
			ArgsJSON: tc.Function.Arguments,
			ReadOnly: true,
			PermReq:  permissions.Request{Kind: permissions.ToolShellHistory},
			Rule:     permissions.Rule{Tool: "ShellHistory"},
			Summary:  fmt.Sprintf("search your shell history for %q", q),
		}

	case "load_skill":
		name := strArg("name")
		hasDyn := false
		if f.Skills != nil {
			if s, ok := f.Skills.Get(name); ok {
				hasDyn = skills.HasDynamicCommands(s.Body)
			}
		}
		return PendingToolCall{
			ID:       tc.ID,
			Name:     tc.Function.Name,
			ArgsJSON: tc.Function.Arguments,
			ReadOnly: true,
			PermReq: permissions.Request{
				Kind:       permissions.ToolLoadSkill,
				HasDynamic: hasDyn,
			},
			Rule:    permissions.Rule{Tool: "LoadSkill"},
			Summary: fmt.Sprintf("load skill %s", name),
		}

	default:
		return PendingToolCall{
			ID:       tc.ID,
			Name:     tc.Function.Name,
			ArgsJSON: tc.Function.Arguments,
			Rule:     permissions.Rule{Tool: tc.Function.Name},
			Summary:  tc.Function.Name,
		}
	}
}
