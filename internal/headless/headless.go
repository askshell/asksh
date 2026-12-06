// Package headless runs asksh non-interactively as a Unix filter or pipe runner without Bubble Tea.
package headless

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/target"
	"github.com/rselbach/asksh/internal/tools"
)

const (
	maxStdinBytes  = 64 * 1024
	maxStreamTurns = 64
)

// Options configures a non-interactive headless run.
type Options struct {
	Prompt          string
	StdinText       string
	Model           string
	WorkingDir      string
	VCSRoot         string
	UserShell       string
	Target          target.Target
	Execute         bool
	JSONOutput      bool
	Yolo            bool
	Config          *config.Config
	Permissions     *permissions.Resolver
	Skills          *skills.Registry
	ToolRegistry    *tools.Registry
	LLMClient       *llm.Client
	SystemContext   llm.SystemContext
	HistoryStore    *history.Store
	SessionStore    *session.Store
	SessionID       string
	FileTracker     *tools.FileReadTracker
	SnapshotStore   *tools.SnapshotStore
	ResolveEndpoint func(context.Context, string) (config.ResolvedEndpoint, string, error)
}

// Result holds the outcome of a headless run.
type Result struct {
	Text        string                       `json:"text,omitempty"`
	Command     string                       `json:"command,omitempty"`
	Danger      string                       `json:"danger,omitempty"`
	DangerNotes string                       `json:"danger_notes,omitempty"`
	Confidence  string                       `json:"confidence,omitempty"`
	Preflight   *permissions.PreflightReport `json:"preflight,omitempty"`
	Executed    bool                         `json:"executed"`
	ExitCode    *int                         `json:"exit_code,omitempty"`
	Stdout      string                       `json:"stdout,omitempty"`
	Stderr      string                       `json:"stderr,omitempty"`
	ToolCalls   int                          `json:"tool_calls"`
}

// Run executes a single non-interactive prompt/stdin turn loop against agent.FSM.
func Run(ctx context.Context, opts Options) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	prompt, err := buildPrompt(opts.Prompt, opts.StdinText)
	if err != nil {
		return Result{}, err
	}

	cfg := effectiveConfig(opts.Config, opts.Yolo)
	tracker := opts.FileTracker
	if tracker == nil {
		tracker = tools.NewFileReadTracker()
	}

	tgt := opts.Target
	if tgt == nil {
		tgt = &target.LocalTarget{
			Tracker:   tracker,
			Snapshots: opts.SnapshotStore,
		}
	}

	fsm := agent.NewFSM(cfg, opts.Permissions, opts.Skills, opts.WorkingDir, opts.VCSRoot, "", nil, 0)
	fsm.TargetURI = tgt.URI()
	fsm.TargetEnv = tgt.Env()
	if opts.ToolRegistry != nil {
		fsm.Tools = opts.ToolRegistry
	}
	if opts.Model != "" {
		fsm.ActiveModel = opts.Model
		fsm.ModelOverridden = true
	}

	r := &runner{
		opts:    opts,
		cfg:     cfg,
		fsm:     fsm,
		tracker: tracker,
		target:  tgt,
	}

	if err := r.drive(ctx, prompt); err != nil {
		return Result{}, err
	}

	res := Result{
		Text:      extractAssistantText(fsm.Events, fsm.ViewStart),
		ToolCalls: r.toolCalls,
	}

	sc, hasCmd := fsm.LatestSuggestedCommand()
	if hasCmd {
		if sc.Preflight == nil {
			report := permissions.AnalyzeCommand(sc.Command, opts.WorkingDir)
			sc = agent.ApplyPreflight(sc, report)
		}
		res.Command = sc.Command
		res.Danger = sc.Danger
		res.DangerNotes = sc.DangerNotes
		res.Confidence = sc.Confidence
		res.Preflight = sc.Preflight
	}

	if !opts.Execute || !hasCmd {
		return res, nil
	}

	if isHighDanger(sc) && !opts.Yolo {
		return res, fmt.Errorf("refusing to execute high-danger command %q without yolo", sc.Command)
	}

	execDir := opts.WorkingDir
	execShell := opts.UserShell
	if !r.target.IsLocal() {
		execDir = ""
		execShell = ""
	}
	outcome := r.target.Exec(ctx, tools.ShellCall{
		Command: sc.Command,
		Dir:     execDir,
		Shell:   execShell,
	}, nil)
	if outcome.ExitCode == nil && outcome.IsError {
		return res, errors.New(outcome.Content)
	}

	res.Executed = true
	res.ExitCode = outcome.ExitCode
	res.Stdout, res.Stderr = parseShellOutcome(outcome)
	return res, nil
}

// FormatOutput formats res as indented JSON when jsonOut is true, or clean pipeline output otherwise.
func FormatOutput(res Result, jsonOut bool) (string, error) {
	if jsonOut {
		raw, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return "", fmt.Errorf("marshaling result: %w", err)
		}
		return string(raw), nil
	}

	if res.Executed {
		switch {
		case res.Stdout != "" && res.Stderr != "":
			return res.Stdout + "\n" + res.Stderr, nil
		case res.Stdout != "":
			return res.Stdout, nil
		case res.Stderr != "":
			return res.Stderr, nil
		default:
			return "", nil
		}
	}

	if cmd := strings.TrimSpace(res.Command); cmd != "" {
		return cmd, nil
	}
	return strings.TrimSpace(res.Text), nil
}

type runner struct {
	opts      Options
	cfg       *config.Config
	fsm       *agent.FSM
	tracker   *tools.FileReadTracker
	target    target.Target
	toolCalls int
	turns     int
}

func (r *runner) drive(ctx context.Context, prompt string) error {
	pending := r.fsm.SubmitPrompt(prompt)

	for {
		for len(pending) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			eff := pending[0]
			pending = pending[1:]

			if eff.Kind == agent.EffectExecuteTool {
				batch := []agent.PendingToolCall{eff.Tool}
				for len(pending) > 0 && pending[0].Kind == agent.EffectExecuteTool {
					batch = append(batch, pending[0].Tool)
					pending = pending[1:]
				}
				next, err := r.executeToolBatch(ctx, batch)
				if err != nil {
					return err
				}
				pending = append(pending, next...)
				continue
			}

			next, exited, err := r.handleEffect(ctx, eff)
			if err != nil {
				return err
			}
			pending = append(pending, next...)
			if exited {
				return nil
			}
		}

		switch r.fsm.State {
		case agent.StateIdle:
			return nil
		case agent.StateConfirmDanger:
			r.fsm.State = agent.StateIdle
			return nil
		case agent.StateReviewPlan:
			if r.fsm.ActivePlan != nil {
				r.fsm.Events = append(r.fsm.Events, agent.ConversationEvent{
					Kind:    agent.EventOutOfBand,
					Content: r.fsm.ActivePlan.FormatSummary(),
				})
				r.fsm.ActivePlan = nil
				r.fsm.PlanCursor = 0
			}
			r.fsm.State = agent.StateIdle
			return nil
		case agent.StateAwaitingPermission:
			pending = append(pending, r.fsm.ResolvePermission(agent.PermDeny)...)
		case agent.StateError:
			return errors.New(r.fsm.LastError)
		case agent.StateModelPicker:
			return errors.New("interactive model picker is not supported in headless mode")
		default:
			return fmt.Errorf("unexpected headless FSM state: %d", r.fsm.State)
		}
	}
}

func (r *runner) handleEffect(ctx context.Context, eff agent.Effect) ([]agent.Effect, bool, error) {
	switch eff.Kind {
	case agent.EffectPersistEvent:
		r.persistEvent(eff.Event)
		return nil, false, nil

	case agent.EffectArchiveSession:
		if r.opts.SessionStore != nil && r.opts.SessionID != "" {
			_ = r.opts.SessionStore.Archive(r.opts.SessionID)
		}
		return nil, false, nil

	case agent.EffectSaveModel:
		return nil, false, nil

	case agent.EffectSetTarget:
		if eff.Target != nil {
			r.target = eff.Target
		}
		return nil, false, nil

	case agent.EffectSavePermission:
		if eff.PermFile != "" {
			_ = permissions.WriteRule(eff.PermFile, eff.PermRule, "allow")
			if resolved, err := permissions.NewResolver(r.fsm.WorkingDir, r.fsm.GlobalPermPath); err == nil {
				r.fsm.Permissions = resolved
			}
		}
		return nil, false, nil

	case agent.EffectStartStream:
		next, err := r.runStream(ctx)
		return next, false, err

	case agent.EffectExecuteTool:
		next, err := r.executeToolBatch(ctx, []agent.PendingToolCall{eff.Tool})
		return next, false, err

	case agent.EffectFix:
		if r.opts.SessionStore == nil {
			return nil, false, errors.New("session store is unavailable")
		}
		failed, err := r.opts.SessionStore.LastFailedShellEvent(r.fsm.WorkingDir, r.fsm.VCSRoot)
		if err != nil {
			return nil, false, err
		}
		if failed == nil {
			r.fsm.Events = append(r.fsm.Events, agent.ConversationEvent{
				Kind:    agent.EventOutOfBand,
				Content: "No failed command recorded for this directory or repository.",
			})
			return nil, false, nil
		}
		return r.fsm.SubmitPrompt(session.FormatFixPrompt(*failed, eff.Args)), false, nil

	case agent.EffectExit:
		return nil, true, nil

	default:
		return nil, false, nil
	}
}

func (r *runner) executeToolBatch(ctx context.Context, batch []agent.PendingToolCall) ([]agent.Effect, error) {
	type toolResult struct {
		id      string
		outcome tools.Outcome
	}

	r.toolCalls += len(batch)
	results := make([]toolResult, len(batch))
	var wg sync.WaitGroup
	for i, tc := range batch {
		wg.Add(1)
		go func(idx int, call agent.PendingToolCall) {
			defer wg.Done()
			results[idx] = toolResult{
				id:      call.ID,
				outcome: r.executeTool(ctx, call),
			}
		}(i, tc)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var next []agent.Effect
	for _, res := range results {
		next = append(next, r.fsm.OnToolCompleted(res.id, res.outcome)...)
	}
	return next, nil
}

func (r *runner) runStream(ctx context.Context) ([]agent.Effect, error) {
	if r.opts.LLMClient == nil {
		return nil, errors.New("LLM client is not configured")
	}
	r.turns++
	if r.turns > maxStreamTurns {
		return nil, fmt.Errorf("exceeded maximum stream turns (%d)", maxStreamTurns)
	}

	activeModel := r.fsm.EffectiveModel(strings.TrimSpace(r.opts.SystemContext.CurrentBuffer) != "")
	ep, apiKey, err := r.resolveEndpoint(ctx, activeModel)
	if err != nil {
		r.persistEffects(r.fsm.OnStreamError(err))
		return nil, err
	}

	sysCtx := r.opts.SystemContext
	if r.fsm.TargetURI != "" && r.fsm.TargetURI != string(target.KindLocal) {
		sysCtx.Target = r.fsm.TargetURI
	} else {
		sysCtx.Target = ""
	}
	if len(sysCtx.Skills) == 0 && r.opts.Skills != nil {
		sysCtx.Skills, sysCtx.SkillsOverflow = r.opts.Skills.ModelSummaries(skills.DefaultBudgetChars)
	}

	sysPrompt := llm.BuildSystemPrompt(sysCtx)
	msgs := make([]llm.Message, 0, 1+len(r.fsm.Events))
	msgs = append(msgs, llm.Message{Role: "system", Content: sysPrompt})
	msgs = append(msgs, agent.EventsToLLMMessages(r.fsm.Events, agent.DefaultContextMaxChars)...)

	hasHistory := r.opts.HistoryStore != nil
	hasSkills := false
	if r.opts.Skills != nil {
		summaries, _ := r.opts.Skills.ModelSummaries(skills.DefaultBudgetChars)
		hasSkills = len(summaries) > 0
	}
	var caps config.Capabilities
	if r.cfg != nil {
		caps = r.cfg.Capabilities
	}
	toolDefs := r.fsm.ToolRegistry().Definitions(caps, hasHistory, hasSkills)

	var streamEvents []llm.StreamEvent
	err = r.opts.LLMClient.StreamChat(ctx, ep, apiKey, llm.ChatRequest{
		Messages:  msgs,
		Tools:     toolDefs,
		SessionID: r.opts.SessionID,
	}, func(ev llm.StreamEvent) {
		streamEvents = append(streamEvents, ev)
	})
	if err != nil {
		r.persistEffects(r.fsm.OnStreamError(err))
		return nil, err
	}

	var effects []agent.Effect
	for _, ev := range streamEvents {
		switch ev.Kind {
		case llm.EventTextDelta:
			r.fsm.OnTextDelta(ev.Text)
		case llm.EventToolCallsReady:
			effects = append(effects, r.fsm.OnToolCallsReady(ev.ToolCalls)...)
		case llm.EventUsage:
			if ev.Usage != nil && r.opts.SessionStore != nil && r.opts.SessionID != "" {
				prov, _ := llm.ParseProvider(ep.Provider)
				_ = r.opts.SessionStore.RecordUsage(session.UsageRecord{
					SessionID:        r.opts.SessionID,
					Model:            ep.Model,
					Provider:         string(prov),
					PromptTokens:     ev.Usage.PromptTokens,
					CompletionTokens: ev.Usage.CompletionTokens,
					CachedTokens:     ev.Usage.CachedTokens,
					CostUSD:          ev.Usage.EstimatedCostUSD,
				})
			}
		case llm.EventDone:
			effects = append(effects, r.fsm.OnStreamDone()...)
		case llm.EventError:
			r.persistEffects(r.fsm.OnStreamError(ev.Err))
			return nil, ev.Err
		}
	}
	if r.fsm.State == agent.StateStreaming {
		effects = append(effects, r.fsm.OnStreamDone()...)
	}
	return effects, nil
}

func (r *runner) resolveEndpoint(ctx context.Context, modelName string) (config.ResolvedEndpoint, string, error) {
	if r.opts.ResolveEndpoint != nil {
		return r.opts.ResolveEndpoint(ctx, modelName)
	}
	if r.cfg == nil {
		return config.ResolvedEndpoint{}, "", errors.New("LLM endpoint resolver or config is required")
	}
	ep := r.cfg.ResolveModel(modelName)
	key, err := ep.APIKey.Resolve(ctx)
	if err != nil {
		return config.ResolvedEndpoint{}, "", err
	}
	return ep, key, nil
}

func (r *runner) executeTool(ctx context.Context, tc agent.PendingToolCall) tools.Outcome {
	env := tools.ExecEnv{
		WorkDir:   r.opts.WorkingDir,
		UserShell: r.opts.UserShell,
		Target:    r.target,
		Tracker:   r.tracker,
		Snapshots: r.opts.SnapshotStore,
		History:   r.opts.HistoryStore,
		Skills:    r.opts.Skills,
	}
	out := r.fsm.ToolRegistry().Execute(ctx, tc.Name, tc.ArgsJSON, env)
	if tc.Name == "read_file" && !out.IsError && r.opts.SessionStore != nil && r.opts.SessionID != "" {
		if raw, err := r.tracker.MarshalJSON(); err == nil {
			_ = r.opts.SessionStore.SetMetadata(r.opts.SessionID, "file_tracker", string(raw))
		}
	}
	return out
}

func (r *runner) persistEffects(effects []agent.Effect) {
	for _, eff := range effects {
		if eff.Kind == agent.EffectPersistEvent {
			r.persistEvent(eff.Event)
		}
	}
}

func (r *runner) persistEvent(ev agent.ConversationEvent) {
	if r.opts.SessionStore == nil || r.opts.SessionID == "" {
		return
	}
	payload, err := ev.MarshalPayload()
	if err != nil {
		return
	}
	_ = r.opts.SessionStore.AppendEvent(r.opts.SessionID, string(ev.Kind), payload)
}

func effectiveConfig(cfg *config.Config, yolo bool) *config.Config {
	if !yolo {
		return cfg
	}
	if cfg == nil {
		return &config.Config{Yolo: true}
	}
	if cfg.Yolo {
		return cfg
	}
	copyCfg := *cfg
	copyCfg.Yolo = true
	return &copyCfg
}

func buildPrompt(rawPrompt, stdinText string) (string, error) {
	prompt := strings.TrimSpace(rawPrompt)
	if stdinText == "" {
		if prompt == "" {
			return "", errors.New("prompt or stdin is required")
		}
		return prompt, nil
	}

	bounded := boundStdin(stdinText, maxStdinBytes)
	if prompt == "" {
		return "Stdin:\n" + bounded, nil
	}
	return prompt + "\n\nStdin:\n" + bounded, nil
}

func boundStdin(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n] + "\n[stdin truncated to 64KB]"
}

func extractAssistantText(events []agent.ConversationEvent, viewStart int) string {
	start := min(viewStart, len(events))
	var parts []string
	var oob []string
	for _, ev := range events[start:] {
		switch ev.Kind {
		case agent.EventAssistantText:
			if trimmed := strings.TrimSpace(ev.Content); trimmed != "" {
				parts = append(parts, trimmed)
			}
		case agent.EventOutOfBand:
			if trimmed := strings.TrimSpace(ev.Content); trimmed != "" {
				oob = append(oob, trimmed)
			}
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	return strings.Join(oob, "\n")
}

func isHighDanger(sc agent.SuggestedCommand) bool {
	return sc.IsDangerous() && strings.EqualFold(strings.TrimSpace(sc.Danger), "high")
}

func parseShellOutcome(outcome tools.Outcome) (stdout, stderr string) {
	content := outcome.Content
	if outcome.Interrupted != "" {
		content = strings.TrimSuffix(content, "\n\n"+outcome.Interrupted)
	}

	var rest string
	if strings.HasPrefix(content, "stdout:") {
		rest = content
	} else if idx := strings.Index(content, "\n\nstdout:"); idx != -1 {
		rest = content[idx+2:]
	} else {
		if outcome.IsError {
			return "", content
		}
		return content, ""
	}

	const emptyStderr = "\n\nstderr: (empty)"
	if strings.HasSuffix(rest, emptyStderr) {
		rest = strings.TrimSuffix(rest, emptyStderr)
	} else if sIdx := strings.Index(rest, "\n\nstderr:\n"); sIdx != -1 {
		stderr = rest[sIdx+len("\n\nstderr:\n"):]
		rest = rest[:sIdx]
	}

	switch {
	case rest == "stdout: (empty)":
		stdout = ""
	case strings.HasPrefix(rest, "stdout:\n"):
		stdout = strings.TrimPrefix(rest, "stdout:\n")
	default:
		stdout = rest
	}

	if outcome.Interrupted != "" {
		if stderr == "" {
			stderr = outcome.Interrupted
		} else {
			stderr += "\n" + outcome.Interrupted
		}
	}
	return stdout, stderr
}
