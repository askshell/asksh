package plan

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rselbach/asksh/internal/permissions"
	"github.com/stretchr/testify/require"
)

func TestParsePlan(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	notePath := filepath.Join(dir, "troy_barnes_notes.txt")
	r.NoError(os.WriteFile(notePath, []byte("Greendale Community College"), 0o600))

	tests := map[string]struct {
		argsJSON   string
		workingDir string
		wantGoal   string
		wantIDs    []string
		wantRisks  []permissions.RiskLevel
		wantTarget string
		wantErr    string
	}{
		"valid_multi_step_with_auto_ids": {
			argsJSON: `{
				"goal": "Prepare Study Room F for Greendale finals",
				"steps": [
					{
						"title": "Check schedule",
						"command": "cat troy_barnes_notes.txt",
						"description": "Read study notes",
						"verify_command": "test -f troy_barnes_notes.txt",
						"rollback_command": "echo noop"
					},
					{
						"id": "restart-dean-svc",
						"title": "Restart campus service",
						"command": "sudo systemctl restart greendale-radio"
					},
					{
						"id": "   ",
						"title": "Clean cache",
						"command": "rm -rf ./cache"
					}
				]
			}`,
			workingDir: dir,
			wantGoal:   "Prepare Study Room F for Greendale finals",
			wantIDs:    []string{"step-1", "restart-dean-svc", "step-3"},
			wantRisks:  []permissions.RiskLevel{permissions.RiskLow, permissions.RiskMedium, permissions.RiskHigh},
		},
		"preflight_expands_targets_and_ignores_spoofed_state": {
			argsJSON: `{
				"goal": "Clean Troy notes",
				"steps": [
					{
						"id": "clean-notes",
						"title": "Force delete notes",
						"command": "rm -f troy_barnes_notes.txt",
						"status": "done",
						"output": "spoofed"
					}
				]
			}`,
			workingDir: dir,
			wantGoal:   "Clean Troy notes",
			wantIDs:    []string{"clean-notes"},
			wantRisks:  []permissions.RiskLevel{permissions.RiskMedium},
			wantTarget: notePath,
		},
		"empty_json": {
			argsJSON: "   ",
			wantErr:  "plan JSON is empty",
		},
		"invalid_json": {
			argsJSON: `{"goal": "Abed's movie",`,
			wantErr:  "parse plan JSON",
		},
		"no_steps": {
			argsJSON: `{"goal": "Britta's protest", "steps": []}`,
			wantErr:  "at least one step",
		},
		"missing_command": {
			argsJSON: `{"goal": "Annie's binder", "steps": [{"title": "Tab dividers"}]}`,
			wantErr:  "step 1 (step-1): command is required",
		},
		"whitespace_command": {
			argsJSON: `{"goal": "Changnesia cure", "steps": [{"id": "chang-1", "command": " \t\n "}]}`,
			wantErr:  "step 1 (chang-1): command is required",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			p, err := ParsePlan(tc.argsJSON, tc.workingDir)
			if tc.wantErr != "" {
				r.Error(err)
				r.Contains(err.Error(), tc.wantErr)
				r.Nil(p)
				return
			}

			r.NoError(err)
			r.NotNil(p)
			r.Equal(tc.wantGoal, p.Goal)
			r.Equal(0, p.CurrentIdx)
			r.Len(p.Steps, len(tc.wantIDs))

			for i, step := range p.Steps {
				r.Equal(tc.wantIDs[i], step.ID)
				r.Equal(StatusPending, step.Status)
				r.Equal(tc.wantRisks[i], step.Preflight.Level)
				r.Nil(step.ExitCode)
				r.Empty(step.Output)
			}
			if tc.wantTarget != "" {
				r.Contains(p.Steps[0].Preflight.ExpandedTargets, tc.wantTarget)
			}
		})
	}
}

func TestPlanMaxRisk(t *testing.T) {
	tests := map[string]struct {
		plan *Plan
		want permissions.RiskLevel
	}{
		"nil_plan": {
			plan: nil,
			want: permissions.RiskLow,
		},
		"all_low": {
			plan: &Plan{
				Steps: []Step{
					{Status: StatusPending, Preflight: permissions.PreflightReport{Level: permissions.RiskLow}},
					{Status: StatusDone, Preflight: permissions.PreflightReport{Level: permissions.RiskLow}},
				},
			},
			want: permissions.RiskLow,
		},
		"medium_over_low": {
			plan: &Plan{
				Steps: []Step{
					{Status: StatusPending, Preflight: permissions.PreflightReport{Level: permissions.RiskLow}},
					{Status: StatusRunning, Preflight: permissions.PreflightReport{Level: permissions.RiskMedium}},
				},
			},
			want: permissions.RiskMedium,
		},
		"high_over_medium_and_low": {
			plan: &Plan{
				Steps: []Step{
					{Status: StatusDone, Preflight: permissions.PreflightReport{Level: permissions.RiskLow}},
					{Status: StatusPending, Preflight: permissions.PreflightReport{Level: permissions.RiskMedium}},
					{Status: StatusFailed, Preflight: permissions.PreflightReport{Level: permissions.RiskHigh}},
				},
			},
			want: permissions.RiskHigh,
		},
		"skipped_high_step_ignored": {
			plan: &Plan{
				Steps: []Step{
					{Status: StatusPending, Preflight: permissions.PreflightReport{Level: permissions.RiskMedium}},
					{Status: StatusSkipped, Preflight: permissions.PreflightReport{Level: permissions.RiskHigh}},
				},
			},
			want: permissions.RiskMedium,
		},
		"all_skipped_returns_low": {
			plan: &Plan{
				Steps: []Step{
					{Status: StatusSkipped, Preflight: permissions.PreflightReport{Level: permissions.RiskHigh}},
					{Status: StatusSkipped, Preflight: permissions.PreflightReport{Level: permissions.RiskMedium}},
				},
			},
			want: permissions.RiskLow,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, tc.plan.MaxRisk())
		})
	}
}

func TestPlanToggleSkip(t *testing.T) {
	tests := map[string]struct {
		plan       *Plan
		idx        int
		wantOK     bool
		wantStatus StepStatus
	}{
		"pending_to_skipped": {
			plan:       &Plan{Steps: []Step{{Status: StatusPending}}},
			idx:        0,
			wantOK:     true,
			wantStatus: StatusSkipped,
		},
		"skipped_to_pending": {
			plan:       &Plan{Steps: []Step{{Status: StatusSkipped}}},
			idx:        0,
			wantOK:     true,
			wantStatus: StatusPending,
		},
		"done_is_noop": {
			plan:       &Plan{Steps: []Step{{Status: StatusDone}}},
			idx:        0,
			wantOK:     false,
			wantStatus: StatusDone,
		},
		"running_is_noop": {
			plan:       &Plan{Steps: []Step{{Status: StatusRunning}}},
			idx:        0,
			wantOK:     false,
			wantStatus: StatusRunning,
		},
		"failed_is_noop": {
			plan:       &Plan{Steps: []Step{{Status: StatusFailed}}},
			idx:        0,
			wantOK:     false,
			wantStatus: StatusFailed,
		},
		"negative_index": {
			plan:   &Plan{Steps: []Step{{Status: StatusPending}}},
			idx:    -1,
			wantOK: false,
		},
		"out_of_range_index": {
			plan:   &Plan{Steps: []Step{{Status: StatusPending}}},
			idx:    2,
			wantOK: false,
		},
		"nil_plan": {
			plan:   nil,
			idx:    0,
			wantOK: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got := tc.plan.ToggleSkip(tc.idx)
			r.Equal(tc.wantOK, got)
			if tc.plan != nil && tc.idx >= 0 && tc.idx < len(tc.plan.Steps) {
				r.Equal(tc.wantStatus, tc.plan.Steps[tc.idx].Status)
			}
		})
	}
}

func TestPlanEditCommand(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "inspector_spacetime.log")
	r.NoError(os.WriteFile(target, []byte("Constable Reggie"), 0o600))

	tests := map[string]struct {
		plan       *Plan
		idx        int
		cmd        string
		wantErr    string
		wantCmd    string
		wantLevel  permissions.RiskLevel
		wantTarget string
	}{
		"escalates_risk_and_expands_targets": {
			plan: &Plan{
				Steps: []Step{
					{
						ID:        "step-1",
						Command:   "echo 'Troy and Abed'",
						Status:    StatusPending,
						Preflight: permissions.AnalyzeCommand("echo 'Troy and Abed'", dir),
					},
				},
			},
			idx:        0,
			cmd:        "rm -rf inspector_spacetime.log",
			wantCmd:    "rm -rf inspector_spacetime.log",
			wantLevel:  permissions.RiskHigh,
			wantTarget: target,
		},
		"downgrades_risk_when_made_safe": {
			plan: &Plan{
				Steps: []Step{
					{
						ID:        "step-1",
						Command:   "sudo rm -rf ./build",
						Status:    StatusPending,
						Preflight: permissions.AnalyzeCommand("sudo rm -rf ./build", dir),
					},
				},
			},
			idx:       0,
			cmd:       "ls -la",
			wantCmd:   "ls -la",
			wantLevel: permissions.RiskLow,
		},
		"empty_command_rejected": {
			plan: &Plan{
				Steps: []Step{
					{
						ID:        "step-1",
						Command:   "git status",
						Status:    StatusPending,
						Preflight: permissions.AnalyzeCommand("git status", dir),
					},
				},
			},
			idx:       0,
			cmd:       "   ",
			wantErr:   "command is required",
			wantCmd:   "git status",
			wantLevel: permissions.RiskLow,
		},
		"out_of_range_index": {
			plan:    &Plan{Steps: []Step{{ID: "step-1", Command: "pwd"}}},
			idx:     1,
			cmd:     "ls",
			wantErr: "out of range",
		},
		"nil_plan": {
			plan:    nil,
			idx:     0,
			cmd:     "ls",
			wantErr: "plan is nil",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			err := tc.plan.EditCommand(tc.idx, tc.cmd, dir)
			if tc.wantErr != "" {
				r.Error(err)
				r.Contains(err.Error(), tc.wantErr)
				if tc.plan != nil && tc.idx >= 0 && tc.idx < len(tc.plan.Steps) {
					r.Equal(tc.wantCmd, tc.plan.Steps[tc.idx].Command)
					r.Equal(tc.wantLevel, tc.plan.Steps[tc.idx].Preflight.Level)
				}
				return
			}

			r.NoError(err)
			r.Equal(tc.wantCmd, tc.plan.Steps[tc.idx].Command)
			r.Equal(tc.wantLevel, tc.plan.Steps[tc.idx].Preflight.Level)
			if tc.wantTarget != "" {
				r.Contains(tc.plan.Steps[tc.idx].Preflight.ExpandedTargets, tc.wantTarget)
			}
		})
	}
}

func TestPlanNextPendingAndExecutionLifecycle(t *testing.T) {
	r := require.New(t)

	p, err := ParsePlan(`{
		"goal": "Run Greendale blanket fort build",
		"steps": [
			{"id": "pillows", "title": "Gather pillows", "command": "echo pillows"},
			{"id": "blankets", "title": "Drape blankets", "command": "echo blankets"},
			{"id": "sign", "title": "Post sign", "command": "echo 'Pillowtown'"}
		]
	}`, t.TempDir())
	r.NoError(err)

	r.False(p.AllResolved())
	r.Equal(0, p.NextPending())

	// Skip middle step, run first step, and complete it.
	r.True(p.ToggleSkip(1))
	p.MarkRunning(0)
	r.Equal(StatusRunning, p.Steps[0].Status)
	r.Equal(0, p.CurrentIdx)
	r.False(p.AllResolved())
	r.Equal(2, p.NextPending())

	p.MarkCompleted(0, 0, "pillows ready")
	r.Equal(StatusDone, p.Steps[0].Status)
	r.NotNil(p.Steps[0].ExitCode)
	r.Equal(0, *p.Steps[0].ExitCode)
	r.Equal("pillows ready", p.Steps[0].Output)
	r.Equal(2, p.NextPending())

	// Run final step and fail it.
	p.MarkRunning(2)
	r.Equal(2, p.CurrentIdx)
	r.Equal(-1, p.NextPending())
	p.MarkCompleted(2, 2, "tape failed")
	r.Equal(StatusFailed, p.Steps[2].Status)
	r.NotNil(p.Steps[2].ExitCode)
	r.Equal(2, *p.Steps[2].ExitCode)
	r.Equal("tape failed", p.Steps[2].Output)
	r.True(p.AllResolved())
	r.Equal(-1, p.NextPending())

	// Re-enabling a skipped earlier step makes it discoverable even when CurrentIdx is at the end.
	r.True(p.ToggleSkip(1))
	r.False(p.AllResolved())
	r.Equal(1, p.NextPending())

	// Re-running a step clears stale ExitCode/Output while running.
	p.MarkRunning(2)
	r.Nil(p.Steps[2].ExitCode)
	r.Empty(p.Steps[2].Output)

	// Out-of-bounds and nil calls do not panic.
	p.MarkRunning(-1)
	p.MarkRunning(99)
	p.MarkCompleted(-1, 1, "ignored")
	p.MarkCompleted(99, 1, "ignored")
	var nilPlan *Plan
	r.Equal(-1, nilPlan.NextPending())
	r.True(nilPlan.AllResolved())
	nilPlan.MarkRunning(0)
	nilPlan.MarkCompleted(0, 1, "ignored")
}

func TestPlanAllResolved(t *testing.T) {
	tests := map[string]struct {
		plan *Plan
		want bool
	}{
		"nil_plan": {
			plan: nil,
			want: true,
		},
		"empty_steps": {
			plan: &Plan{},
			want: true,
		},
		"has_pending": {
			plan: &Plan{Steps: []Step{{Status: StatusDone}, {Status: StatusPending}}},
			want: false,
		},
		"has_running": {
			plan: &Plan{Steps: []Step{{Status: StatusDone}, {Status: StatusRunning}}},
			want: false,
		},
		"has_unknown_status": {
			plan: &Plan{Steps: []Step{{Status: StepStatus("")}}},
			want: false,
		},
		"all_terminal": {
			plan: &Plan{
				Steps: []Step{
					{Status: StatusDone},
					{Status: StatusSkipped},
					{Status: StatusFailed},
				},
			},
			want: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, tc.plan.AllResolved())
		})
	}
}

func TestPlanFormatSummary(t *testing.T) {
	exitOne := 1
	tests := map[string]struct {
		plan         *Plan
		wantContains []string
		wantExact    string
	}{
		"nil_plan": {
			plan:      nil,
			wantExact: "",
		},
		"mixed_statuses_and_risk_badges": {
			plan: &Plan{
				Goal: "Deploy Greendale paintball scoreboard",
				Steps: []Step{
					{
						ID:        "step-1",
						Title:     "Build app",
						Command:   "go build ./...",
						Status:    StatusDone,
						Preflight: permissions.PreflightReport{Level: permissions.RiskLow},
					},
					{
						ID:        "step-2",
						Title:     "Restart proxy",
						Command:   "sudo systemctl reload caddy",
						Status:    StatusRunning,
						Preflight: permissions.PreflightReport{Level: permissions.RiskMedium},
					},
					{
						ID:        "step-3",
						Title:     "Purge cache",
						Command:   "rm -rf ./tmp-cache",
						Status:    StatusFailed,
						ExitCode:  &exitOne,
						Preflight: permissions.PreflightReport{Level: permissions.RiskHigh},
					},
					{
						ID:        "step-4",
						Title:     "Verify health",
						Command:   "curl -fsS http://localhost:8080/health",
						Status:    StatusPending,
						Preflight: permissions.PreflightReport{Level: permissions.RiskLow},
					},
					{
						ID:        "step-5",
						Command:   "rm -rf /tmp/paintball-old",
						Status:    StatusSkipped,
						Preflight: permissions.PreflightReport{Level: permissions.RiskHigh},
					},
				},
			},
			wantContains: []string{
				"Plan: Deploy Greendale paintball scoreboard [high]",
				"1. ✓ [low] Build app: go build ./...",
				"2. ▶ [medium] Restart proxy: sudo systemctl reload caddy",
				"3. ✗ [high] Purge cache: rm -rf ./tmp-cache (exit 1)",
				"4. ○ [low] Verify health: curl -fsS http://localhost:8080/health",
				"5. - [high] step-5: rm -rf /tmp/paintball-old (skipped)",
			},
		},
		"empty_goal_and_skipped_high_reflects_low_max_risk": {
			plan: &Plan{
				Steps: []Step{
					{
						ID:        "step-1",
						Title:     "List study room",
						Command:   "ls -la",
						Status:    StatusPending,
						Preflight: permissions.PreflightReport{Level: permissions.RiskLow},
					},
					{
						ID:        "step-2",
						Title:     "Drop table",
						Command:   "rm -rf ./old",
						Status:    StatusSkipped,
						Preflight: permissions.PreflightReport{Level: permissions.RiskHigh},
					},
				},
			},
			wantContains: []string{
				"Plan [low]",
				"1. ○ [low] List study room: ls -la",
				"2. - [high] Drop table: rm -rf ./old (skipped)",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got := tc.plan.FormatSummary()
			if tc.wantContains == nil {
				r.Equal(tc.wantExact, got)
				return
			}
			for _, substr := range tc.wantContains {
				r.Contains(got, substr)
			}
		})
	}
}
