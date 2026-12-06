// Package plan parses, preflight-checks, and manages multi-step executable shell plans.
package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rselbach/asksh/internal/permissions"
)

// StepStatus represents the execution state of a plan step.
type StepStatus string

const (
	// StatusPending indicates a step waiting to run.
	StatusPending StepStatus = "pending"
	// StatusRunning indicates a step currently executing.
	StatusRunning StepStatus = "running"
	// StatusDone indicates a step that exited with code 0.
	StatusDone StepStatus = "done"
	// StatusFailed indicates a step that exited with a non-zero code.
	StatusFailed StepStatus = "failed"
	// StatusSkipped indicates a step skipped by the user.
	StatusSkipped StepStatus = "skipped"
)

// Step represents a single executable command step within a Plan.
type Step struct {
	ID              string                      `json:"id"`
	Title           string                      `json:"title"`
	Command         string                      `json:"command"`
	Description     string                      `json:"description,omitempty"`
	VerifyCommand   string                      `json:"verify_command,omitempty"`
	RollbackCommand string                      `json:"rollback_command,omitempty"`
	Status          StepStatus                  `json:"status"`
	Preflight       permissions.PreflightReport `json:"preflight"`
	ExitCode        *int                        `json:"exit_code,omitempty"`
	Output          string                      `json:"output,omitempty"`
}

// Plan represents a parsed, preflight-verified multi-step execution plan.
type Plan struct {
	Goal       string `json:"goal"`
	Steps      []Step `json:"steps"`
	CurrentIdx int    `json:"current_idx"`
}

type rawPlan struct {
	Goal  string    `json:"goal"`
	Steps []rawStep `json:"steps"`
}

type rawStep struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Command         string `json:"command"`
	Description     string `json:"description"`
	VerifyCommand   string `json:"verify_command"`
	RollbackCommand string `json:"rollback_command"`
}

// ParsePlan parses tool arguments JSON into a Plan, auto-assigning missing step IDs,
// validating non-empty commands, running AST preflight analysis, and setting steps to StatusPending.
func ParsePlan(argsJSON, workingDir string) (*Plan, error) {
	if strings.TrimSpace(argsJSON) == "" {
		return nil, errors.New("plan JSON is empty")
	}

	var raw rawPlan
	if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
		return nil, fmt.Errorf("parse plan JSON: %w", err)
	}
	if len(raw.Steps) == 0 {
		return nil, errors.New("plan must contain at least one step")
	}

	steps := make([]Step, len(raw.Steps))
	for i, rs := range raw.Steps {
		id := strings.TrimSpace(rs.ID)
		if id == "" {
			id = fmt.Sprintf("step-%d", i+1)
		}
		if strings.TrimSpace(rs.Command) == "" {
			return nil, fmt.Errorf("step %d (%s): command is required", i+1, id)
		}
		steps[i] = Step{
			ID:              id,
			Title:           rs.Title,
			Command:         rs.Command,
			Description:     rs.Description,
			VerifyCommand:   rs.VerifyCommand,
			RollbackCommand: rs.RollbackCommand,
			Status:          StatusPending,
			Preflight:       permissions.AnalyzeCommand(rs.Command, workingDir),
		}
	}

	return &Plan{
		Goal:       raw.Goal,
		Steps:      steps,
		CurrentIdx: 0,
	}, nil
}

// MaxRisk returns the highest preflight risk level across all non-skipped steps.
func (p *Plan) MaxRisk() permissions.RiskLevel {
	if p == nil {
		return permissions.RiskLow
	}
	maxLevel := permissions.RiskLow
	for _, step := range p.Steps {
		if step.Status == StatusSkipped {
			continue
		}
		if riskRank(step.Preflight.Level) > riskRank(maxLevel) {
			maxLevel = step.Preflight.Level
		}
	}
	return maxLevel
}

// ToggleSkip toggles step idx between StatusPending and StatusSkipped.
// It is a no-op returning false for done, running, failed, or out-of-range steps.
func (p *Plan) ToggleSkip(idx int) bool {
	if p == nil || idx < 0 || idx >= len(p.Steps) {
		return false
	}
	switch p.Steps[idx].Status {
	case StatusPending:
		p.Steps[idx].Status = StatusSkipped
		return true
	case StatusSkipped:
		p.Steps[idx].Status = StatusPending
		return true
	default:
		return false
	}
}

// EditCommand updates step idx's command and re-runs AST preflight verification.
func (p *Plan) EditCommand(idx int, cmd, workingDir string) error {
	if p == nil {
		return errors.New("plan is nil")
	}
	if idx < 0 || idx >= len(p.Steps) {
		return fmt.Errorf("step index %d out of range", idx)
	}
	if strings.TrimSpace(cmd) == "" {
		return errors.New("command is required")
	}
	p.Steps[idx].Command = cmd
	p.Steps[idx].Preflight = permissions.AnalyzeCommand(cmd, workingDir)
	return nil
}

// NextPending returns the index of the next StatusPending step starting from CurrentIdx
// (wrapping around), or -1 if no steps are pending.
func (p *Plan) NextPending() int {
	if p == nil || len(p.Steps) == 0 {
		return -1
	}
	start := p.CurrentIdx
	if start < 0 || start >= len(p.Steps) {
		start = 0
	}
	for i := start; i < len(p.Steps); i++ {
		if p.Steps[i].Status == StatusPending {
			return i
		}
	}
	for i := 0; i < start; i++ {
		if p.Steps[i].Status == StatusPending {
			return i
		}
	}
	return -1
}

// MarkRunning marks step idx as StatusRunning and updates CurrentIdx.
func (p *Plan) MarkRunning(idx int) {
	if p == nil || idx < 0 || idx >= len(p.Steps) {
		return
	}
	p.Steps[idx].Status = StatusRunning
	p.Steps[idx].ExitCode = nil
	p.Steps[idx].Output = ""
	p.CurrentIdx = idx
}

// MarkCompleted records the exit code and output for step idx, setting StatusDone on exit code 0
// and StatusFailed otherwise.
func (p *Plan) MarkCompleted(idx, exitCode int, output string) {
	if p == nil || idx < 0 || idx >= len(p.Steps) {
		return
	}
	code := exitCode
	p.Steps[idx].ExitCode = &code
	p.Steps[idx].Output = output
	p.CurrentIdx = idx
	if exitCode == 0 {
		p.Steps[idx].Status = StatusDone
		return
	}
	p.Steps[idx].Status = StatusFailed
}

// AllResolved reports whether every step in the plan is in a terminal state (done, failed, or skipped).
func (p *Plan) AllResolved() bool {
	if p == nil {
		return true
	}
	for _, step := range p.Steps {
		switch step.Status {
		case StatusDone, StatusFailed, StatusSkipped:
		default:
			return false
		}
	}
	return true
}

// FormatSummary renders a concise human-readable plan summary with status icons and risk badges.
func (p *Plan) FormatSummary() string {
	if p == nil {
		return ""
	}

	var b strings.Builder
	maxBadge := riskBadge(p.MaxRisk())
	header := fmt.Sprintf("Plan %s", maxBadge)
	if goal := strings.TrimSpace(p.Goal); goal != "" {
		header = fmt.Sprintf("Plan: %s %s", goal, maxBadge)
	}
	b.WriteString(header)

	for i, step := range p.Steps {
		label := strings.TrimSpace(step.Title)
		if label == "" {
			label = strings.TrimSpace(step.ID)
		}
		if label == "" {
			label = fmt.Sprintf("step-%d", i+1)
		}

		fmt.Fprintf(&b, "\n  %d. %s %s %s: %s",
			i+1,
			statusIcon(step.Status),
			riskBadge(step.Preflight.Level),
			label,
			step.Command,
		)
		switch step.Status {
		case StatusSkipped:
			b.WriteString(" (skipped)")
		case StatusFailed:
			if step.ExitCode != nil {
				fmt.Fprintf(&b, " (exit %d)", *step.ExitCode)
			}
		}
	}
	return b.String()
}

func riskRank(level permissions.RiskLevel) int {
	switch level {
	case permissions.RiskHigh:
		return 2
	case permissions.RiskMedium:
		return 1
	default:
		return 0
	}
}

func riskBadge(level permissions.RiskLevel) string {
	switch level {
	case permissions.RiskHigh, permissions.RiskMedium, permissions.RiskLow:
		return "[" + string(level) + "]"
	default:
		return "[" + string(permissions.RiskLow) + "]"
	}
}

func statusIcon(status StepStatus) string {
	switch status {
	case StatusRunning:
		return "▶"
	case StatusDone:
		return "✓"
	case StatusFailed:
		return "✗"
	case StatusSkipped:
		return "-"
	default:
		return "○"
	}
}
