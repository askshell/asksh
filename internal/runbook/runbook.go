// Package runbook discovers, saves, distills, parameterizes, and deterministically executes markdown runbooks.
package runbook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"unicode"

	"github.com/rselbach/asksh/internal/permissions"
	"gopkg.in/yaml.v3"
)

const (
	runbookFileName = "RUNBOOK.md"
	maxDistillTitle = 60
)

var paramTokenRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_-]+)\s*\}\}`)

// ParamDef describes a template parameter accepted by a runbook.
type ParamDef struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description,omitempty"`
	Default     string `yaml:"default,omitempty"`
	Required    bool   `yaml:"required,omitempty"`
}

// StepDef describes a single deterministic command step in a runbook.
type StepDef struct {
	Title    string `yaml:"title,omitempty"`
	Command  string `yaml:"command"`
	Verify   string `yaml:"verify,omitempty"`
	Rollback string `yaml:"rollback,omitempty"`
}

// Runbook represents a discovered or constructed markdown runbook with YAML frontmatter.
type Runbook struct {
	Name        string     `yaml:"name"`
	Description string     `yaml:"description,omitempty"`
	SourcePath  string     `yaml:"-"`
	Body        string     `yaml:"-"`
	Params      []ParamDef `yaml:"params,omitempty"`
	Steps       []StepDef  `yaml:"steps,omitempty"`
}

// StepResult captures the execution outcome of a single runbook step.
type StepResult struct {
	Index    int
	Title    string
	Command  string
	ExitCode int
	Stdout   string
	Stderr   string
	Skipped  bool
	Verified bool
	Error    string
}

// RunResult captures the overall execution outcome of a runbook.
type RunResult struct {
	RunbookName    string
	Success        bool
	Steps          []StepResult
	FallbackUsed   bool
	FallbackOutput string
}

// Registry holds discovered runbooks, with project runbooks overriding global ones on name collision.
type Registry struct {
	byName map[string]Runbook
	order  []string
}

type frontmatter struct {
	Name        string     `yaml:"name"`
	Description string     `yaml:"description,omitempty"`
	Params      []ParamDef `yaml:"params,omitempty"`
	Steps       []StepDef  `yaml:"steps,omitempty"`
}

// Discover walks globalDir and <projectRoot>/.asksh/runbooks for *.md and <name>/RUNBOOK.md files.
func Discover(projectRoot, globalDir string) *Registry {
	reg := &Registry{
		byName: make(map[string]Runbook),
	}

	if globalDir != "" {
		reg.walkDir(globalDir)
	}
	if projectRoot != "" {
		projectRunbooks := filepath.Join(projectRoot, ".asksh", "runbooks")
		if filepath.Clean(projectRunbooks) != filepath.Clean(globalDir) {
			reg.walkDir(projectRunbooks)
		}
	}

	reg.order = make([]string, 0, len(reg.byName))
	for name := range reg.byName {
		reg.order = append(reg.order, name)
	}
	sort.Strings(reg.order)
	return reg
}

func (r *Registry) walkDir(root string) {
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return
	}

	_ = filepath.WalkDir(cleanRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}

		parent := filepath.Dir(p)
		isTopMarkdown := parent == cleanRoot && strings.EqualFold(filepath.Ext(d.Name()), ".md")
		isSubdirRunbook := d.Name() == runbookFileName
		if !isTopMarkdown && !isSubdirRunbook {
			return nil
		}

		rb, err := parseRunbookFile(p, cleanRoot)
		if err != nil || rb.Name == "" {
			return nil
		}
		r.byName[rb.Name] = rb
		return nil
	})
}

func parseRunbookFile(path, rootDir string) (Runbook, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Runbook{}, err
	}

	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var fm frontmatter
	body := text

	if strings.HasPrefix(text, "---\n") {
		rest := text[4:]
		switch {
		case strings.Contains(rest, "\n---\n"):
			idx := strings.Index(rest, "\n---\n")
			yamlPart := rest[:idx]
			body = rest[idx+5:]
			if err := yaml.Unmarshal([]byte(yamlPart), &fm); err != nil {
				return Runbook{}, err
			}
		case strings.HasSuffix(rest, "\n---"):
			yamlPart := strings.TrimSuffix(rest, "\n---")
			body = ""
			if err := yaml.Unmarshal([]byte(yamlPart), &fm); err != nil {
				return Runbook{}, err
			}
		case strings.HasPrefix(rest, "---\n"):
			body = rest[4:]
		case rest == "---":
			body = ""
		}
	}

	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = inferRunbookName(path, rootDir)
	}

	desc := strings.TrimSpace(fm.Description)
	if desc == "" {
		desc = firstParagraph(body)
	}

	return Runbook{
		Name:        name,
		Description: desc,
		SourcePath:  path,
		Body:        strings.TrimSpace(body),
		Params:      fm.Params,
		Steps:       fm.Steps,
	}, nil
}

func inferRunbookName(path, rootDir string) string {
	base := filepath.Base(path)
	if base == runbookFileName {
		dir := filepath.Dir(path)
		if filepath.Clean(dir) != filepath.Clean(rootDir) {
			return filepath.Base(dir)
		}
	}
	ext := filepath.Ext(base)
	return strings.TrimSuffix(base, ext)
}

func firstParagraph(body string) string {
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if len(lines) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") && len(lines) == 0 {
			continue
		}
		lines = append(lines, trimmed)
	}
	return strings.Join(lines, " ")
}

// Get returns a discovered runbook by name.
func (r *Registry) Get(name string) (Runbook, bool) {
	if r == nil {
		return Runbook{}, false
	}
	rb, ok := r.byName[name]
	return rb, ok
}

// All returns all discovered runbooks sorted by name.
func (r *Registry) All() []Runbook {
	if r == nil {
		return nil
	}
	out := make([]Runbook, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.byName[name])
	}
	return out
}

// Save writes rb as YAML frontmatter + markdown into <dir>/<rb.Name>.md atomically and returns the written path.
func Save(dir string, rb Runbook) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("runbook directory is required")
	}

	name := strings.TrimSpace(rb.Name)
	if name == "" {
		return "", errors.New("runbook name is required")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid runbook name %q", name)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating runbooks dir: %w", err)
	}

	fm := frontmatter{
		Name:        name,
		Description: strings.TrimSpace(rb.Description),
		Params:      rb.Params,
		Steps:       rb.Steps,
	}

	yamlBytes, err := yaml.Marshal(fm)
	if err != nil {
		return "", fmt.Errorf("marshaling runbook frontmatter: %w", err)
	}

	var buf bytes.Buffer
	buf.WriteString("---\n")
	buf.Write(yamlBytes)
	if !bytes.HasSuffix(yamlBytes, []byte("\n")) {
		buf.WriteByte('\n')
	}
	buf.WriteString("---\n")
	if body := strings.TrimSpace(rb.Body); body != "" {
		buf.WriteByte('\n')
		buf.WriteString(body)
		buf.WriteByte('\n')
	}

	targetPath := filepath.Join(dir, name+".md")
	if err := writeFileAtomic(targetPath, buf.Bytes(), ".runbook-*.tmp"); err != nil {
		return "", fmt.Errorf("writing %s: %w", targetPath, err)
	}
	return targetPath, nil
}

func writeFileAtomic(targetPath string, data []byte, pattern string) error {
	tmp, err := os.CreateTemp(filepath.Dir(targetPath), pattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, targetPath)
}

// Distill turns a sequence of verified session commands into a structured Runbook.
func Distill(name, desc string, commands []string) Runbook {
	cleanName := strings.TrimSpace(name)
	cleanDesc := strings.TrimSpace(desc)

	var steps []StepDef
	var params []ParamDef
	seenParams := make(map[string]struct{})
	var prevCmd string

	for _, raw := range commands {
		cmd := strings.TrimSpace(raw)
		if cmd == "" || cmd == prevCmd {
			continue
		}
		prevCmd = cmd

		steps = append(steps, StepDef{
			Title:   distillStepTitle(cmd),
			Command: cmd,
		})

		for _, match := range paramTokenRe.FindAllStringSubmatch(cmd, -1) {
			if len(match) < 2 {
				continue
			}
			pName := match[1]
			if _, ok := seenParams[pName]; ok {
				continue
			}
			seenParams[pName] = struct{}{}
			params = append(params, ParamDef{
				Name:     pName,
				Required: true,
			})
		}
	}

	var body strings.Builder
	if cleanName != "" {
		fmt.Fprintf(&body, "# %s\n", cleanName)
	}
	if cleanDesc != "" {
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		body.WriteString(cleanDesc)
		body.WriteByte('\n')
	}
	if len(steps) > 0 {
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		body.WriteString("## Steps\n")
		for i, st := range steps {
			fmt.Fprintf(&body, "\n%d. %s\n\n```sh\n%s\n```\n", i+1, st.Title, st.Command)
		}
	}

	return Runbook{
		Name:        cleanName,
		Description: cleanDesc,
		Params:      params,
		Steps:       steps,
		Body:        strings.TrimSpace(body.String()),
	}
}

func distillStepTitle(cmd string) string {
	line := cmd
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "Run command"
	}
	summary := strings.Join(fields, " ")
	if len(summary) > maxDistillTitle {
		summary = strings.TrimSpace(summary[:maxDistillTitle-1]) + "…"
	}
	return summary
}

// SubstituteParams validates required params, fills defaults, and safely substitutes {{param}} placeholders.
func SubstituteParams(cmd string, defs []ParamDef, values map[string]string) (string, error) {
	resolved, defined, err := resolveParams(defs, values)
	if err != nil {
		return "", err
	}

	var out strings.Builder
	out.Grow(len(cmd))

	type quoteState int
	const (
		quoteNone quoteState = iota
		quoteSingle
		quoteDouble
	)

	state := quoteNone
	escaped := false

	for i := 0; i < len(cmd); {
		if state == quoteNone && !escaped && strings.HasPrefix(cmd[i:], "{{") {
			if end := strings.Index(cmd[i+2:], "}}"); end >= 0 {
				token := cmd[i : i+2+end+2]
				if sub := paramTokenRe.FindStringSubmatch(token); len(sub) == 2 {
					val, err := lookupParamValue(sub[1], resolved, defined, values)
					if err != nil {
						return "", err
					}
					out.WriteString(shellQuote(val))
					i += len(token)
					continue
				}
			}
		}

		if (state == quoteSingle || state == quoteDouble) && !(state == quoteDouble && escaped) && strings.HasPrefix(cmd[i:], "{{") {
			if end := strings.Index(cmd[i+2:], "}}"); end >= 0 {
				token := cmd[i : i+2+end+2]
				if sub := paramTokenRe.FindStringSubmatch(token); len(sub) == 2 {
					val, err := lookupParamValue(sub[1], resolved, defined, values)
					if err != nil {
						return "", err
					}
					if state == quoteSingle {
						out.WriteString(strings.ReplaceAll(val, "'", `'\''`))
					} else {
						out.WriteString(escapeDoubleQuoted(val))
					}
					i += len(token)
					continue
				}
			}
		}

		ch := cmd[i]
		out.WriteByte(ch)
		i++

		if escaped {
			escaped = false
			continue
		}

		switch state {
		case quoteNone:
			switch ch {
			case '\\':
				escaped = true
			case '\'':
				state = quoteSingle
			case '"':
				state = quoteDouble
			}
		case quoteSingle:
			if ch == '\'' {
				state = quoteNone
			}
		case quoteDouble:
			switch ch {
			case '\\':
				escaped = true
			case '"':
				state = quoteNone
			}
		}
	}

	return out.String(), nil
}

func resolveParams(defs []ParamDef, values map[string]string) (map[string]string, map[string]struct{}, error) {
	resolved := make(map[string]string, len(defs))
	defined := make(map[string]struct{}, len(defs))

	for _, d := range defs {
		defined[d.Name] = struct{}{}
		val, ok := values[d.Name]
		if !ok || val == "" {
			val = d.Default
		}
		if d.Required && val == "" {
			return nil, nil, fmt.Errorf("missing required parameter %q", d.Name)
		}
		resolved[d.Name] = val
	}
	return resolved, defined, nil
}

func lookupParamValue(name string, resolved map[string]string, defined map[string]struct{}, values map[string]string) (string, error) {
	if _, ok := defined[name]; ok {
		return resolved[name], nil
	}
	if val, ok := values[name]; ok {
		return val, nil
	}
	return "", fmt.Errorf("missing parameter %q", name)
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if isShellSafeBare(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isShellSafeBare(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && r <= unicode.MaxASCII {
			continue
		}
		if r >= '0' && r <= '9' {
			continue
		}
		switch r {
		case '_', '@', '%', '+', '=', ':', ',', '.', '/', '-':
			continue
		default:
			return false
		}
	}
	return true
}

func escapeDoubleQuoted(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '"', '$', '`':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Run executes rb deterministically step-by-step without LLM calls unless a step fails and onFailFallback is non-nil.
func Run(
	ctx context.Context,
	rb Runbook,
	values map[string]string,
	workDir string,
	perms *permissions.Resolver,
	approve func(StepDef, string, permissions.PreflightReport) bool,
	onFailFallback func(context.Context, Runbook, StepResult) (string, error),
) (RunResult, error) {
	res := RunResult{
		RunbookName: rb.Name,
		Success:     true,
		Steps:       make([]StepResult, 0, len(rb.Steps)),
	}

	if _, _, err := resolveParams(rb.Params, values); err != nil {
		res.Success = false
		return res, err
	}

	for i, step := range rb.Steps {
		if err := ctx.Err(); err != nil {
			res.Success = false
			return res, err
		}

		cmdStr, err := SubstituteParams(step.Command, rb.Params, values)
		if err != nil {
			res.Success = false
			res.Steps = append(res.Steps, StepResult{
				Index:   i,
				Title:   step.Title,
				Command: step.Command,
				Skipped: true,
				Error:   err.Error(),
			})
			return res, err
		}

		if strings.TrimSpace(cmdStr) == "" {
			res.Steps = append(res.Steps, StepResult{
				Index:   i,
				Title:   step.Title,
				Skipped: true,
			})
			continue
		}

		if blockReason := authorizeCommand(step, cmdStr, workDir, perms, approve); blockReason != "" {
			res.Success = false
			res.Steps = append(res.Steps, StepResult{
				Index:   i,
				Title:   step.Title,
				Command: cmdStr,
				Skipped: true,
				Error:   blockReason,
			})
			return res, nil
		}

		exitCode, stdout, stderr, runErr := runShellStep(ctx, cmdStr, workDir)
		sr := StepResult{
			Index:    i,
			Title:    step.Title,
			Command:  cmdStr,
			ExitCode: exitCode,
			Stdout:   stdout,
			Stderr:   stderr,
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			sr.Error = ctxErr.Error()
			res.Success = false
			res.Steps = append(res.Steps, sr)
			return res, ctxErr
		}

		if runErr != nil || exitCode != 0 {
			if runErr != nil {
				sr.Error = runErr.Error()
			} else {
				sr.Error = fmt.Sprintf("command exited with code %d", exitCode)
			}
			return failWithFallback(ctx, rb, res, sr, onFailFallback)
		}

		if strings.TrimSpace(step.Verify) != "" {
			verifyCmd, vSubErr := SubstituteParams(step.Verify, rb.Params, values)
			if vSubErr != nil {
				sr.Error = fmt.Sprintf("verify parameter error: %v", vSubErr)
				return failWithFallback(ctx, rb, res, sr, onFailFallback)
			}

			if verifyErr := checkVerifySafety(verifyCmd, workDir, perms); verifyErr != "" {
				sr.Error = verifyErr
				res.Success = false
				res.Steps = append(res.Steps, sr)
				return res, nil
			}

			vCode, _, vStderr, vRunErr := runShellStep(ctx, verifyCmd, workDir)
			if ctxErr := ctx.Err(); ctxErr != nil {
				sr.Error = ctxErr.Error()
				res.Success = false
				res.Steps = append(res.Steps, sr)
				return res, ctxErr
			}
			if vRunErr != nil || vCode != 0 {
				if msg := strings.TrimSpace(vStderr); msg != "" {
					sr.Error = fmt.Sprintf("verification failed (exit %d): %s", vCode, msg)
				} else if vRunErr != nil {
					sr.Error = fmt.Sprintf("verification failed: %v", vRunErr)
				} else {
					sr.Error = fmt.Sprintf("verification failed (exit %d)", vCode)
				}
				return failWithFallback(ctx, rb, res, sr, onFailFallback)
			}
			sr.Verified = true
		}

		res.Steps = append(res.Steps, sr)
	}

	return res, nil
}

func authorizeCommand(
	step StepDef,
	cmdStr string,
	workDir string,
	perms *permissions.Resolver,
	approve func(StepDef, string, permissions.PreflightReport) bool,
) string {
	report := permissions.AnalyzeCommand(cmdStr, workDir)
	decision := perms.Check(permissions.Request{
		Kind:      permissions.ToolShell,
		Command:   cmdStr,
		TargetDir: workDir,
	})

	switch decision {
	case permissions.Deny:
		return "command denied by permission rules"
	case permissions.Allow:
		if report.Level != permissions.RiskHigh {
			return ""
		}
	}

	if approve == nil {
		return "command requires approval"
	}
	if !approve(step, cmdStr, report) {
		return "command rejected by approver"
	}
	return ""
}

func checkVerifySafety(verifyCmd, workDir string, perms *permissions.Resolver) string {
	report := permissions.AnalyzeCommand(verifyCmd, workDir)
	decision := perms.Check(permissions.Request{
		Kind:      permissions.ToolShell,
		Command:   verifyCmd,
		TargetDir: workDir,
	})
	if decision == permissions.Deny {
		return "verify command denied by permission rules"
	}
	if report.Level == permissions.RiskHigh {
		return "verify command blocked due to high-risk preflight finding"
	}
	return ""
}

func failWithFallback(
	ctx context.Context,
	rb Runbook,
	res RunResult,
	sr StepResult,
	onFailFallback func(context.Context, Runbook, StepResult) (string, error),
) (RunResult, error) {
	res.Success = false
	res.Steps = append(res.Steps, sr)
	if onFailFallback == nil {
		return res, nil
	}

	fbOut, fbErr := onFailFallback(ctx, rb, sr)
	res.FallbackUsed = true
	res.FallbackOutput = fbOut
	if fbErr != nil {
		return res, fbErr
	}
	return res, nil
}

func runShellStep(ctx context.Context, command, workDir string) (int, string, string, error) {
	bin, args := shellArgs(command)
	cmd := exec.CommandContext(ctx, bin, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	outStr := strings.TrimRight(strings.ReplaceAll(stdout.String(), "\r\n", "\n"), "\n")
	errStr := strings.TrimRight(strings.ReplaceAll(stderr.String(), "\r\n", "\n"), "\n")

	if err == nil {
		return 0, outStr, errStr, nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), outStr, errStr, nil
	}
	return -1, outStr, errStr, err
}

func shellArgs(command string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/C", command}
	}
	return "sh", []string{"-c", command}
}
