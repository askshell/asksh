package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/skills"
)

// Target abstracts local and remote command/file execution without introducing a package cycle.
type Target interface {
	URI() string
	Env() string
	IsLocal() bool
	Exec(ctx context.Context, call ShellCall, onPreview func([]string)) Outcome
	ReadFile(ctx context.Context, path string, offset, limit int) Outcome
	WriteFile(ctx context.Context, path, content string, overwrite bool) Outcome
}

// ExecEnv provides runtime dependencies for executing registered tools.
type ExecEnv struct {
	WorkDir   string
	UserShell string
	Target    Target
	Tracker   *FileReadTracker
	Snapshots *SnapshotStore
	History   *history.Store
	Skills    *skills.Registry
	OnPreview func([]string)
}

// Tool defines a pluggable client-side tool handled by Registry.
type Tool interface {
	Name() string
	Schema() llm.ToolDefinition
	ReadOnly() bool
	Enabled(caps config.Capabilities, hasHistory, hasSkills bool) bool
	Permission(argsJSON, workDir string) (permissions.Request, permissions.Rule, string)
	Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome
}

// Registry stores registered tools in stable registration order with thread-safe lookup and dispatch.
type Registry struct {
	mu     sync.RWMutex
	byName map[string]Tool
	order  []string
}

// NewRegistry returns an empty tool Registry.
func NewRegistry() *Registry {
	return &Registry{
		byName: make(map[string]Tool),
	}
}

// NewDefaultRegistry returns a Registry populated with all built-in client tools.
func NewDefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register(readFileTool{})
	r.Register(editFileTool{})
	r.Register(writeFileTool{})
	r.Register(shellHistoryTool{})
	r.Register(executeShellTool{})
	r.Register(loadSkillTool{})
	r.Register(grepFilesTool{})
	r.Register(globFilesTool{})
	r.Register(commandHelpTool{})
	return r
}

// Register adds or replaces t in the registry while preserving stable ordering.
func (r *Registry) Register(t Tool) {
	if r == nil || t == nil || t.Name() == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byName == nil {
		r.byName = make(map[string]Tool)
	}
	name := t.Name()
	if _, exists := r.byName[name]; !exists {
		r.order = append(r.order, name)
	}
	r.byName[name] = t
}

// Unregister removes the named tool from the registry.
func (r *Registry) Unregister(name string) {
	if r == nil || name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byName[name]; !exists {
		return
	}
	delete(r.byName, name)
	r.order = slices.DeleteFunc(r.order, func(item string) bool {
		return item == name
	})
}

// Get returns the registered tool for name, if present.
func (r *Registry) Get(name string) (Tool, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.byName[name]
	return t, ok
}

// Definitions returns suggest_command and propose_plan followed by enabled registered tool schemas in stable order.
func (r *Registry) Definitions(caps config.Capabilities, hasHistory, hasSkills bool) []llm.ToolDefinition {
	defs := llm.ResponseTools()
	if r == nil {
		return defs
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, name := range r.order {
		if name == "suggest_command" || name == "propose_plan" {
			continue
		}
		t := r.byName[name]
		if t.Enabled(caps, hasHistory, hasSkills) {
			defs = append(defs, t.Schema())
		}
	}
	return defs
}

// PermissionFor resolves the permission request, rule, and display summary for name.
func (r *Registry) PermissionFor(name, argsJSON, workDir string) (permissions.Request, permissions.Rule, string, bool) {
	t, ok := r.Get(name)
	if !ok {
		return permissions.Request{}, permissions.Rule{}, "", false
	}
	req, rule, summary := t.Permission(argsJSON, workDir)
	return req, rule, summary, true
}

// IsReadOnly reports whether the named registered tool is read-only.
func (r *Registry) IsReadOnly(name string) bool {
	t, ok := r.Get(name)
	if !ok {
		return false
	}
	return t.ReadOnly()
}

// Execute invokes the named registered tool, returning an error Outcome if unknown.
func (r *Registry) Execute(ctx context.Context, name, argsJSON string, env ExecEnv) Outcome {
	t, ok := r.Get(name)
	if !ok {
		return Outcome{Content: fmt.Sprintf("Unknown tool: %s", name), IsError: true}
	}
	return t.Execute(ctx, argsJSON, env)
}

func decodeArgs(argsJSON string, dst any) error {
	trimmed := strings.TrimSpace(argsJSON)
	if trimmed == "" {
		return nil
	}
	return json.Unmarshal([]byte(trimmed), dst)
}

func resolvePathInDir(p, workDir string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || workDir == "" || filepath.IsAbs(trimmed) ||
		trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, "$") {
		return p
	}
	return filepath.Join(workDir, trimmed)
}

type readFileTool struct{}

func (t readFileTool) Name() string { return "read_file" }
func (t readFileTool) Schema() llm.ToolDefinition {
	return llm.NewTool(t.Name(), "Read a file slice (with line numbers) or list a directory.", map[string]any{
		"file_path": map[string]any{"type": "string", "description": "Path to file or directory."},
		"offset":    map[string]any{"type": "integer", "description": "0-based line offset (default 0)."},
		"limit":     map[string]any{"type": "integer", "description": "Max lines to read (default 100, max 1000)."},
	}, "file_path")
}
func (t readFileTool) ReadOnly() bool { return true }
func (t readFileTool) Enabled(caps config.Capabilities, _, _ bool) bool {
	return caps.FileTools()
}

func (t readFileTool) Permission(argsJSON, workDir string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		FilePath string `json:"file_path"`
	}
	_ = decodeArgs(argsJSON, &args)
	return filePermission(permissions.ToolRead, resolvePathInDir(args.FilePath, workDir), "read "+args.FilePath)
}

func (t readFileTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		FilePath string `json:"file_path"`
		Offset   int    `json:"offset"`
		Limit    int    `json:"limit"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	if args.Limit == 0 {
		args.Limit = defaultFileReadLines
	}
	if env.Target != nil && !env.Target.IsLocal() {
		return env.Target.ReadFile(ctx, strings.TrimSpace(args.FilePath), args.Offset, args.Limit)
	}
	return ReadFile(resolvePathInDir(args.FilePath, env.WorkDir), args.Offset, args.Limit, env.Tracker)
}

type editFileTool struct{}

func (t editFileTool) Name() string { return "edit_file" }
func (t editFileTool) Schema() llm.ToolDefinition {
	return llm.NewTool(t.Name(), "Replace exact text in an existing file that has already been read.", map[string]any{
		"file_path":   map[string]any{"type": "string", "description": "Path to file to edit."},
		"old_string":  map[string]any{"type": "string", "description": "Exact existing text to replace."},
		"new_string":  map[string]any{"type": "string", "description": "Replacement text."},
		"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences (default false)."},
	}, "file_path", "old_string", "new_string")
}
func (t editFileTool) ReadOnly() bool { return false }
func (t editFileTool) Enabled(caps config.Capabilities, _, _ bool) bool {
	return caps.FileTools()
}

func (t editFileTool) Permission(argsJSON, workDir string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		FilePath string `json:"file_path"`
	}
	_ = decodeArgs(argsJSON, &args)
	return filePermission(permissions.ToolWrite, resolvePathInDir(args.FilePath, workDir), "edit "+args.FilePath)
}

func (t editFileTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		FilePath   string `json:"file_path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	if env.Target != nil && !env.Target.IsLocal() {
		return editFileOnTarget(ctx, env.Target, strings.TrimSpace(args.FilePath), args.OldString, args.NewString, args.ReplaceAll)
	}
	return EditFile(
		resolvePathInDir(args.FilePath, env.WorkDir),
		args.OldString,
		args.NewString,
		args.ReplaceAll,
		env.Tracker,
		env.Snapshots,
	)
}

type writeFileTool struct{}

func (t writeFileTool) Name() string { return "write_file" }
func (t writeFileTool) Schema() llm.ToolDefinition {
	return llm.NewTool(t.Name(), "Create a new file or overwrite an existing file (requires overwrite=true and prior read).", map[string]any{
		"file_path": map[string]any{"type": "string", "description": "Path to file to write."},
		"content":   map[string]any{"type": "string", "description": "Full file content."},
		"overwrite": map[string]any{"type": "boolean", "description": "Allow overwriting an existing file."},
	}, "file_path", "content")
}
func (t writeFileTool) ReadOnly() bool { return false }
func (t writeFileTool) Enabled(caps config.Capabilities, _, _ bool) bool {
	return caps.FileTools()
}

func (t writeFileTool) Permission(argsJSON, workDir string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		FilePath string `json:"file_path"`
	}
	_ = decodeArgs(argsJSON, &args)
	return filePermission(permissions.ToolWrite, resolvePathInDir(args.FilePath, workDir), "write to "+args.FilePath)
}

func (t writeFileTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		FilePath  string `json:"file_path"`
		Content   string `json:"content"`
		Overwrite bool   `json:"overwrite"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	if env.Target != nil && !env.Target.IsLocal() {
		return env.Target.WriteFile(ctx, strings.TrimSpace(args.FilePath), args.Content, args.Overwrite)
	}
	return WriteFile(
		resolvePathInDir(args.FilePath, env.WorkDir),
		args.Content,
		args.Overwrite,
		env.Tracker,
		env.Snapshots,
	)
}

func editFileOnTarget(ctx context.Context, tgt Target, filePath, oldString, newString string, replaceAll bool) Outcome {
	if filePath == "" {
		return Outcome{Content: "Error: invalid file path", IsError: true}
	}
	if oldString == "" {
		return Outcome{
			Content: "old_string must not be empty. To create a new file, use write_file instead.",
			IsError: true,
		}
	}

	const maxPages = 20
	var lines []string
	for page := range maxPages {
		offset := page * maxFileReadLines
		out := tgt.ReadFile(ctx, filePath, offset, maxFileReadLines)
		if out.IsError {
			return out
		}
		if strings.HasPrefix(out.Content, "Directory contents:\n") {
			return Outcome{Content: fmt.Sprintf("Error: path is a directory, not a file: %s", filePath), IsError: true}
		}
		if out.Content == "" {
			break
		}
		chunkLines := strings.Split(out.Content, "\n")
		for _, line := range chunkLines {
			if idx := strings.IndexByte(line, '\t'); idx > 0 && isLineNumPrefix(line[:idx]) {
				lines = append(lines, line[idx+1:])
			} else {
				lines = append(lines, line)
			}
		}
		if len(chunkLines) < maxFileReadLines {
			break
		}
	}

	content := ""
	if len(lines) > 0 {
		content = strings.Join(lines, "\n") + "\n"
	}

	count := strings.Count(content, oldString)
	if count == 0 {
		return Outcome{
			Content: fmt.Sprintf("old_string not found in %s. Make sure it matches exactly, including whitespace.", filePath),
			IsError: true,
		}
	}
	if count > 1 && !replaceAll {
		return Outcome{
			Content: fmt.Sprintf(
				"Found %d matches of old_string in %s, but replace_all is false. Provide more context or set replace_all to true.",
				count,
				filePath,
			),
			IsError: true,
		}
	}

	var updated string
	if replaceAll {
		updated = strings.ReplaceAll(content, oldString, newString)
	} else {
		updated = strings.Replace(content, oldString, newString, 1)
	}

	writeOut := tgt.WriteFile(ctx, filePath, updated, true)
	if writeOut.IsError {
		return writeOut
	}

	preview := buildEditPreview(content, updated)
	noun := "occurrences"
	if count == 1 {
		noun = "occurrence"
	}
	return Outcome{
		Content:     fmt.Sprintf("Edited %s: replaced %d %s of old_string with new_string.", filePath, count, noun),
		EditPreview: preview,
	}
}

func isLineNumPrefix(s string) bool {
	trimmed := strings.TrimLeft(s, " ")
	if trimmed == "" {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return false
		}
	}
	return true
}

func filePermission(kind permissions.ToolKind, target, summary string) (permissions.Request, permissions.Rule, string) {
	var resolved string
	if strings.TrimSpace(target) != "" {
		resolved = ResolveToolPath(target)
	}
	return permissions.Request{Kind: kind, FilePath: target},
		permissions.Rule{Tool: string(kind), Scope: resolved, HasScope: resolved != ""}, summary
}

type shellHistoryTool struct{}

func (t shellHistoryTool) Name() string { return "shell_history" }
func (t shellHistoryTool) Schema() llm.ToolDefinition {
	return llm.NewTool(t.Name(), "Search the user's native shell command history (newest first, smart-case substring then fuzzy).", map[string]any{
		"query": map[string]any{
			"type":        "string",
			"description": "Search terms (space-separated). Empty string returns most recent commands.",
		},
		"limit": map[string]any{
			"type":        "integer",
			"description": "Maximum number of results to return (1-50, default 10).",
		},
	}, "query")
}
func (t shellHistoryTool) ReadOnly() bool { return true }
func (t shellHistoryTool) Enabled(caps config.Capabilities, hasHistory, _ bool) bool {
	return hasHistory && caps.HistorySearch()
}

func (t shellHistoryTool) Permission(argsJSON, _ string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		Query string `json:"query"`
	}
	_ = decodeArgs(argsJSON, &args)
	return permissions.Request{Kind: permissions.ToolShellHistory},
		permissions.Rule{Tool: string(permissions.ToolShellHistory)},
		fmt.Sprintf("search your shell history for %q", args.Query)
}

func (t shellHistoryTool) Execute(_ context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	if args.Limit == 0 {
		args.Limit = defaultHistoryLimit
	}
	return SearchHistory(args.Query, args.Limit, env.History)
}

type executeShellTool struct{}

func (t executeShellTool) Name() string { return "execute_shell_command" }
func (t executeShellTool) Schema() llm.ToolDefinition {
	return llm.NewTool(t.Name(), "Execute a shell command on the active target and capture stdout, stderr, and exit code.", map[string]any{
		"command":     map[string]any{"type": "string", "description": "Shell command to execute."},
		"dir":         map[string]any{"type": "string", "description": "Optional working directory."},
		"shell":       map[string]any{"type": "string", "description": "Shell executable (default sh/user shell)."},
		"timeout":     map[string]any{"type": "integer", "description": "Timeout in seconds (1-600, default 30)."},
		"description": map[string]any{"type": "string", "description": "Short explanation of why the command is run."},
		"danger": map[string]any{
			"type":        "string",
			"enum":        []string{"low", "medium", "high"},
			"description": "Risk level of running the command.",
		},
		"danger_notes": map[string]any{
			"type":        "string",
			"description": "Brief explanation of risks when danger is medium or high.",
		},
	}, "command", "danger")
}
func (t executeShellTool) ReadOnly() bool { return false }
func (t executeShellTool) Enabled(caps config.Capabilities, _, _ bool) bool {
	return caps.CommandExecution()
}

func (t executeShellTool) Permission(argsJSON, _ string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		Command     string `json:"command"`
		Danger      string `json:"danger"`
		DangerNotes string `json:"danger_notes"`
	}
	_ = decodeArgs(argsJSON, &args)
	return permissions.Request{
			Kind:        permissions.ToolShell,
			Command:     args.Command,
			LLMDanger:   strings.ToLower(strings.TrimSpace(args.Danger)),
			DangerNotes: strings.TrimSpace(args.DangerNotes),
		},
		permissions.Rule{
			Tool:     string(permissions.ToolShell),
			Scope:    args.Command,
			HasScope: args.Command != "",
		},
		fmt.Sprintf("run `%s`", args.Command)
}

func (t executeShellTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		Command string `json:"command"`
		Dir     string `json:"dir"`
		Shell   string `json:"shell"`
		Timeout int    `json:"timeout"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	dir := env.WorkDir
	if strings.TrimSpace(args.Dir) != "" {
		dir = resolvePathInDir(args.Dir, env.WorkDir)
	}
	sh := env.UserShell
	if strings.TrimSpace(args.Shell) != "" {
		sh = args.Shell
	}
	if args.Timeout == 0 {
		args.Timeout = defaultShellTimeoutSecs
	}
	if env.Target != nil && !env.Target.IsLocal() {
		return env.Target.Exec(ctx, ShellCall{
			Command:     args.Command,
			Dir:         strings.TrimSpace(args.Dir),
			Shell:       strings.TrimSpace(args.Shell),
			TimeoutSecs: args.Timeout,
		}, env.OnPreview)
	}
	return ExecuteShellStreaming(ctx, ShellCall{
		Command:     args.Command,
		Dir:         dir,
		Shell:       sh,
		TimeoutSecs: args.Timeout,
	}, env.OnPreview)
}

type loadSkillTool struct{}

func (t loadSkillTool) Name() string { return "load_skill" }
func (t loadSkillTool) Schema() llm.ToolDefinition {
	return llm.NewTool(t.Name(), "Load the full instructions of an available skill by name.", map[string]any{
		"name": map[string]any{"type": "string", "description": "Exact name of the skill to load."},
	}, "name")
}
func (t loadSkillTool) ReadOnly() bool { return true }
func (t loadSkillTool) Enabled(_ config.Capabilities, _, hasSkills bool) bool {
	return hasSkills
}

func (t loadSkillTool) Permission(argsJSON, _ string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		Name string `json:"name"`
	}
	_ = decodeArgs(argsJSON, &args)
	return permissions.Request{Kind: permissions.ToolLoadSkill},
		permissions.Rule{Tool: string(permissions.ToolLoadSkill)},
		fmt.Sprintf("load skill %s", args.Name)
}

func (t loadSkillTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		Name string `json:"name"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	return LoadSkill(ctx, args.Name, env.Skills, env.WorkDir)
}
