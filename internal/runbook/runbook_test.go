package runbook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rselbach/asksh/internal/permissions"
	"github.com/stretchr/testify/require"
)

func TestDiscoverAndOverride(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	globalDir := filepath.Join(tmp, "global-runbooks")
	projectRoot := filepath.Join(tmp, "project")

	r.NoError(os.MkdirAll(globalDir, 0o755))
	r.NoError(os.WriteFile(filepath.Join(globalDir, "deploy.md"), []byte(`---
name: deploy
description: Global Greendale deploy
steps:
  - title: Echo global
    command: echo global
---
Global notes.
`), 0o600))

	r.NoError(os.MkdirAll(filepath.Join(globalDir, "greendale-backup"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(globalDir, "greendale-backup", "RUNBOOK.md"), []byte(`---
steps:
  - title: Backup records
    command: echo backing up
---
# Greendale Backup

Backs up Study Group files.
`), 0o600))
	// Unrelated markdown inside a subdir should not be treated as a runbook.
	r.NoError(os.WriteFile(filepath.Join(globalDir, "greendale-backup", "notes.md"), []byte(`Just notes`), 0o600))

	projectDir := filepath.Join(projectRoot, ".asksh", "runbooks")
	r.NoError(os.MkdirAll(filepath.Join(projectDir, "study-group"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(projectDir, "deploy.md"), []byte(`---
name: deploy
description: Project Greendale deploy
steps:
  - title: Echo project
    command: echo project
---
Project notes.
`), 0o600))
	r.NoError(os.WriteFile(filepath.Join(projectDir, "study-group", "RUNBOOK.md"), []byte(`---
name: study-group
description: Prepare Table F
steps:
  - title: Setup
    command: echo troy and abed
---
`), 0o600))

	reg := Discover(projectRoot, globalDir)
	all := reg.All()
	r.Len(all, 3)
	r.Equal("deploy", all[0].Name)
	r.Equal("greendale-backup", all[1].Name)
	r.Equal("study-group", all[2].Name)

	deploy, ok := reg.Get("deploy")
	r.True(ok)
	r.Equal("Project Greendale deploy", deploy.Description)
	r.Equal("Project notes.", deploy.Body)
	r.Len(deploy.Steps, 1)
	r.Equal("echo project", deploy.Steps[0].Command)

	backup, ok := reg.Get("greendale-backup")
	r.True(ok)
	r.Equal("Backs up Study Group files.", backup.Description)

	_, ok = reg.Get("notes")
	r.False(ok)

	var nilReg *Registry
	r.Nil(nilReg.All())
	_, ok = nilReg.Get("deploy")
	r.False(ok)
}

func TestSaveAndRoundTrip(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	projectRoot := filepath.Join(tmp, "repo")
	runbooksDir := filepath.Join(projectRoot, ".asksh", "runbooks")

	want := Runbook{
		Name:        "paintball-reset",
		Description: "Reset Greendale campus after paintball",
		Params: []ParamDef{
			{Name: "team", Description: "Winning squad", Default: "Study Group", Required: true},
		},
		Steps: []StepDef{
			{
				Title:    "Announce winner",
				Command:  "echo {{team}}",
				Verify:   "test -n {{team}}",
				Rollback: "echo reset",
			},
		},
		Body: "# Paintball Reset\n\nClean up cafeteria.",
	}

	writtenPath, err := Save(runbooksDir, want)
	r.NoError(err)
	r.Equal(filepath.Join(runbooksDir, "paintball-reset.md"), writtenPath)

	reg := Discover(projectRoot, "")
	got, ok := reg.Get("paintball-reset")
	r.True(ok)
	r.Equal(want.Name, got.Name)
	r.Equal(want.Description, got.Description)
	r.Equal(want.Params, got.Params)
	r.Equal(want.Steps, got.Steps)
	r.Equal(want.Body, got.Body)
	r.Equal(writtenPath, got.SourcePath)

	badCases := map[string]struct {
		dir string
		rb  Runbook
	}{
		"empty_dir":      {dir: "", rb: Runbook{Name: "troy"}},
		"empty_name":     {dir: runbooksDir, rb: Runbook{Name: "   "}},
		"dot_dot":        {dir: runbooksDir, rb: Runbook{Name: ".."}},
		"slash_in_name":  {dir: runbooksDir, rb: Runbook{Name: "sub/evil"}},
		"bslash_in_name": {dir: runbooksDir, rb: Runbook{Name: `sub\evil`}},
	}
	for name, tc := range badCases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			_, err := Save(tc.dir, tc.rb)
			r.Error(err)
		})
	}
}

func TestDistill(t *testing.T) {
	r := require.New(t)
	cmds := []string{
		"   ",
		"echo Troy Barnes",
		"echo Troy Barnes",
		"git checkout {{branch}}",
		"go test ./internal/...",
		"git status --short {{branch}}",
	}

	rb := Distill("morning-check", "Troy and Abed in the Morning checks", cmds)
	r.Equal("morning-check", rb.Name)
	r.Equal("Troy and Abed in the Morning checks", rb.Description)
	r.Len(rb.Steps, 4)
	r.Equal("echo Troy Barnes", rb.Steps[0].Command)
	r.Equal("git checkout {{branch}}", rb.Steps[1].Command)
	r.Equal("go test ./internal/...", rb.Steps[2].Command)
	r.Equal("git status --short {{branch}}", rb.Steps[3].Command)
	r.Len(rb.Params, 1)
	r.Equal("branch", rb.Params[0].Name)
	r.True(rb.Params[0].Required)
	r.Contains(rb.Body, "## Steps")

	dir := t.TempDir()
	_, err := Save(dir, rb)
	r.NoError(err)
	reg := Discover("", dir)
	reloaded, ok := reg.Get("morning-check")
	r.True(ok)
	r.Equal(rb.Steps, reloaded.Steps)
	r.Equal(rb.Params, reloaded.Params)
}

func TestSubstituteParams(t *testing.T) {
	defs := []ParamDef{
		{Name: "student", Required: true},
		{Name: "college", Default: "Greendale", Required: false},
	}

	tests := map[string]struct {
		cmd     string
		defs    []ParamDef
		values  map[string]string
		want    string
		wantErr string
	}{
		"required_and_default": {
			cmd:    "echo {{student}} at {{college}}",
			defs:   defs,
			values: map[string]string{"student": "Troy"},
			want:   "echo Troy at Greendale",
		},
		"override_default_with_spaces": {
			cmd:    "echo {{student}} at {{college}}",
			defs:   defs,
			values: map[string]string{"student": "Abed Nadir", "college": "Greendale Community College"},
			want:   "echo 'Abed Nadir' at 'Greendale Community College'",
		},
		"whitespace_inside_braces": {
			cmd:    "echo {{ student }}",
			defs:   defs,
			values: map[string]string{"student": "Annie"},
			want:   "echo Annie",
		},
		"missing_required": {
			cmd:     "echo {{student}}",
			defs:    defs,
			values:  map[string]string{},
			wantErr: `missing required parameter "student"`,
		},
		"unknown_param": {
			cmd:     "echo {{student}} {{dean}}",
			defs:    defs,
			values:  map[string]string{"student": "Britta"},
			wantErr: `missing parameter "dean"`,
		},
		"shell_injection_unquoted": {
			cmd:    "echo {{student}}",
			defs:   defs,
			values: map[string]string{"student": "Jeff; rm -rf / && $(id)"},
			want:   "echo 'Jeff; rm -rf / && $(id)'",
		},
		"single_quote_in_value_unquoted": {
			cmd:    "echo {{student}}",
			defs:   defs,
			values: map[string]string{"student": "Chang's"},
			want:   `echo 'Chang'\''s'`,
		},
		"inside_double_quotes": {
			cmd:    `echo "Welcome {{student}} $(ok)"`,
			defs:   defs,
			values: map[string]string{"student": `Troy "$HOME" $(id)`},
			want:   `echo "Welcome Troy \"\$HOME\" \$(id) $(ok)"`,
		},
		"inside_single_quotes": {
			cmd:    `echo 'Hello {{student}}'`,
			defs:   defs,
			values: map[string]string{"student": "it's Shirley"},
			want:   `echo 'Hello it'\''s Shirley'`,
		},
		"empty_optional_param": {
			cmd:    "echo {{student}} {{note}}",
			defs:   []ParamDef{{Name: "student", Required: true}, {Name: "note"}},
			values: map[string]string{"student": "Pierce"},
			want:   "echo Pierce ''",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := SubstituteParams(tc.cmd, tc.defs, tc.values)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

func TestRunDeterministicAndVerify(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	permFile := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
	r.NoError(os.WriteFile(permFile, []byte(`
[permissions]
allow = ["Shell(printf *)", "Shell(touch *)"]
`), 0o600))
	perms, err := permissions.NewResolver(tmp, "")
	r.NoError(err)

	rb := Runbook{
		Name: "create-roster",
		Params: []ParamDef{
			{Name: "name", Required: true},
		},
		Steps: []StepDef{
			{
				Title:   "Create file",
				Command: "touch roster.txt",
				Verify:  "test -f roster.txt",
			},
			{
				Title:   "Print member",
				Command: "printf '%s\n' {{name}}",
			},
		},
	}

	fallbackCalled := false
	approveCalled := false
	res, err := Run(
		context.Background(),
		rb,
		map[string]string{"name": "Troy Barnes"},
		tmp,
		perms,
		func(StepDef, string, permissions.PreflightReport) bool {
			approveCalled = true
			return true
		},
		func(context.Context, Runbook, StepResult) (string, error) {
			fallbackCalled = true
			return "", nil
		},
	)
	r.NoError(err)
	r.True(res.Success)
	r.False(res.FallbackUsed)
	r.False(fallbackCalled)
	r.False(approveCalled)
	r.Len(res.Steps, 2)
	r.True(res.Steps[0].Verified)
	r.Equal(0, res.Steps[0].ExitCode)
	r.False(res.Steps[1].Verified)
	r.Equal("Troy Barnes", res.Steps[1].Stdout)
}

func TestRunFailureAndFallback(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	rb := Runbook{
		Name: "failing-book",
		Steps: []StepDef{
			{Title: "Step 1", Command: "echo first"},
			{Title: "Step 2", Command: "echo boom >&2; exit 7"},
			{Title: "Step 3", Command: "echo should-not-run"},
		},
	}

	var failedStep StepResult
	res, err := Run(
		context.Background(),
		rb,
		nil,
		tmp,
		nil,
		func(StepDef, string, permissions.PreflightReport) bool { return true },
		func(_ context.Context, gotRB Runbook, sr StepResult) (string, error) {
			r.Equal("failing-book", gotRB.Name)
			failedStep = sr
			return "recovered via diagnostic", nil
		},
	)
	r.NoError(err)
	r.False(res.Success)
	r.True(res.FallbackUsed)
	r.Equal("recovered via diagnostic", res.FallbackOutput)
	r.Len(res.Steps, 2)
	r.Equal(7, failedStep.ExitCode)
	r.Equal("boom", failedStep.Stderr)
	r.Contains(failedStep.Error, "7")

	// Verify failure triggers fallback too.
	verifyRB := Runbook{
		Name: "verify-fail",
		Steps: []StepDef{
			{Title: "Check missing", Command: "echo ok", Verify: "test -f does-not-exist"},
		},
	}
	res2, err := Run(
		context.Background(),
		verifyRB,
		nil,
		tmp,
		nil,
		func(StepDef, string, permissions.PreflightReport) bool { return true },
		func(context.Context, Runbook, StepResult) (string, error) {
			return "verify hint", nil
		},
	)
	r.NoError(err)
	r.False(res2.Success)
	r.True(res2.FallbackUsed)
	r.Equal("verify hint", res2.FallbackOutput)
	r.False(res2.Steps[0].Verified)
	r.Contains(res2.Steps[0].Error, "verification failed")

	// Fallback error propagates while keeping RunResult details.
	_, fbErr := Run(
		context.Background(),
		verifyRB,
		nil,
		tmp,
		nil,
		func(StepDef, string, permissions.PreflightReport) bool { return true },
		func(context.Context, Runbook, StepResult) (string, error) {
			return "", errors.New("llm unavailable")
		},
	)
	r.ErrorContains(fbErr, "llm unavailable")
}

func TestRunPermissionsAndPreflight(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	permFile := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
	r.NoError(os.WriteFile(permFile, []byte(`
[permissions]
allow = ["Shell(*)"]
deny = ["Shell(curl)"]
`), 0o600))
	perms, err := permissions.NewResolver(tmp, "")
	r.NoError(err)

	// Deny blocks without calling approve or fallback.
	approveCalls := 0
	fallbackCalls := 0
	denyRB := Runbook{
		Name: "deny-test",
		Steps: []StepDef{
			{Title: "Denied curl", Command: "curl https://greendale.edu"},
		},
	}
	res, err := Run(
		context.Background(),
		denyRB,
		nil,
		tmp,
		perms,
		func(StepDef, string, permissions.PreflightReport) bool {
			approveCalls++
			return true
		},
		func(context.Context, Runbook, StepResult) (string, error) {
			fallbackCalls++
			return "", nil
		},
	)
	r.NoError(err)
	r.False(res.Success)
	r.Zero(approveCalls)
	r.Zero(fallbackCalls)
	r.Len(res.Steps, 1)
	r.True(res.Steps[0].Skipped)
	r.Contains(res.Steps[0].Error, "denied")

	// High-risk command still requires approval even when Allow wildcard matches.
	var seenReport permissions.PreflightReport
	highRiskRB := Runbook{
		Name: "high-risk",
		Steps: []StepDef{
			{Title: "Dangerous delete", Command: "rm -rf target_dir"},
		},
	}
	res2, err := Run(
		context.Background(),
		highRiskRB,
		nil,
		tmp,
		perms,
		func(_ StepDef, _ string, report permissions.PreflightReport) bool {
			approveCalls++
			seenReport = report
			return false
		},
		nil,
	)
	r.NoError(err)
	r.False(res2.Success)
	r.Equal(1, approveCalls)
	r.Equal(permissions.RiskHigh, seenReport.Level)
	r.True(res2.Steps[0].Skipped)
	r.Contains(res2.Steps[0].Error, "rejected")

	// Missing required param fails upfront before running any step.
	_, paramErr := Run(
		context.Background(),
		Runbook{
			Name:   "missing-param",
			Params: []ParamDef{{Name: "room", Required: true}},
			Steps:  []StepDef{{Command: "echo {{room}}"}},
		},
		nil,
		tmp,
		perms,
		nil,
		nil,
	)
	r.ErrorContains(paramErr, "missing required parameter")
}
