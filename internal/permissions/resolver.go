package permissions

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/rselbach/asksh/internal/paths"
)

// Decision represents the outcome of evaluating a tool permission request.
type Decision int

const (
	Ask Decision = iota
	Allow
	Deny
)

// ProjectScope describes where project-level "Always allow" rules should be saved.
type ProjectScope int

const (
	ScopeWorkspace ProjectScope = iota
	ScopeDirectory
	ScopeHome
)

// ToolKind identifies the permission category for a client tool call.
type ToolKind string

const (
	ToolRead         ToolKind = "Read"
	ToolWrite        ToolKind = "Write"
	ToolShell        ToolKind = "Shell"
	ToolShellHistory ToolKind = "ShellHistory"
	ToolLoadSkill    ToolKind = "LoadSkill"
	ToolCommandHelp  ToolKind = "CommandHelp"
	ToolMCP          ToolKind = "MCP"
)

// Request describes a client tool invocation to check against permission rules.
type Request struct {
	Kind            ToolKind
	FilePath        string // for Read / Write
	Command         string // for Shell
	CommandHelpName string // for CommandHelp
	MCPServer       string // for MCP
	MCPTool         string // for MCP
	TargetDir       string // directory whose permission hierarchy applies
	TargetEnv       string // target environment name (e.g. "prod", "staging")
	WorkingDir      string // working directory for default workspace & preflight checks
	HasDynamic      bool   // for LoadSkill: true if skill embeds shell commands
	IsRemote        bool   // true when targeting a remote SSH/container target
	LLMDanger       string // LLM-reported risk ("low", "medium", "high"); empty fails closed for auto-approve
	AutoApproveRisk string // configured LLM risk auto-approve threshold ("none" or "low")
}

type ruleSection struct {
	Allow []string `toml:"allow"`
	Deny  []string `toml:"deny"`
	Ask   []string `toml:"ask"`
}

type tomlDoc struct {
	Permissions ruleSection            `toml:"permissions"`
	Targets     map[string]ruleSection `toml:"targets,omitempty"`
}

type parsedRules struct {
	allow []Rule
	deny  []Rule
	ask   []Rule
}

type loadedFile struct {
	path    string
	base    parsedRules
	targets map[string]parsedRules
}

// Resolver evaluates tool permission requests against layered .asksh/permissions.toml files.
type Resolver struct {
	workingDir    string
	workspaceRoot string
	files         []loadedFile
}

// NewResolver walks upward from workingDir checking .asksh/permissions.toml and appends globalFile.
func NewResolver(workingDir, globalFile string) (*Resolver, error) {
	if workingDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			workingDir = cwd
		}
	}

	var candidatePaths []string
	if workingDir != "" {
		cur, err := filepath.Abs(workingDir)
		if err != nil {
			cur = workingDir
		}
		for {
			candidatePaths = append(candidatePaths, filepath.Join(cur, ".asksh", "permissions.toml"))
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if globalFile != "" {
		candidatePaths = append(candidatePaths, globalFile)
	}

	var files []loadedFile
	seen := make(map[string]struct{}, len(candidatePaths))
	for _, p := range candidatePaths {
		clean := filepath.Clean(p)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}

		lf, ok, err := loadRuleFile(clean)
		if err != nil {
			return nil, err
		}
		if ok {
			files = append(files, lf)
		}
	}

	return &Resolver{
		workingDir:    workingDir,
		workspaceRoot: workspaceRootFor(workingDir),
		files:         files,
	}, nil
}

func loadRuleFile(path string) (loadedFile, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return loadedFile{}, false, nil
		}
		return loadedFile{}, false, fmt.Errorf("reading %s: %w", path, err)
	}

	var doc tomlDoc
	if err := toml.Unmarshal(data, &doc); err != nil {
		return loadedFile{}, false, fmt.Errorf("parsing %s: %w", path, err)
	}

	parseSlice := func(raw []string) ([]Rule, error) {
		out := make([]Rule, 0, len(raw))
		for _, s := range raw {
			r, err := ParseRule(s)
			if err != nil {
				return nil, fmt.Errorf("in %s: %w", path, err)
			}
			out = append(out, r)
		}
		return out, nil
	}

	parseSection := func(sec ruleSection) (parsedRules, error) {
		allow, err := parseSlice(sec.Allow)
		if err != nil {
			return parsedRules{}, err
		}
		deny, err := parseSlice(sec.Deny)
		if err != nil {
			return parsedRules{}, err
		}
		ask, err := parseSlice(sec.Ask)
		if err != nil {
			return parsedRules{}, err
		}
		return parsedRules{allow: allow, deny: deny, ask: ask}, nil
	}

	base, err := parseSection(doc.Permissions)
	if err != nil {
		return loadedFile{}, false, err
	}

	var targets map[string]parsedRules
	if len(doc.Targets) > 0 {
		targets = make(map[string]parsedRules, len(doc.Targets))
		for envName, sec := range doc.Targets {
			parsed, err := parseSection(sec)
			if err != nil {
				return loadedFile{}, false, err
			}
			targets[envName] = parsed
		}
	}

	return loadedFile{
		path:    path,
		base:    base,
		targets: targets,
	}, true, nil
}

// Check evaluates req using deepest-file-first, ask > deny > allow precedence,
// cross-file allow composition, AST preflight guardrails on broad shell rules,
// and built-in safe defaults.
func (r *Resolver) Check(req Request) Decision {
	workDir := strings.TrimSpace(req.WorkingDir)
	if workDir == "" && r != nil {
		workDir = r.workingDir
	}
	var wsRoot string
	if r != nil && strings.TrimSpace(req.WorkingDir) == "" {
		wsRoot = r.workspaceRoot
	} else {
		wsRoot = workspaceRootFor(workDir)
	}

	if r == nil {
		return defaultDecision(req, workDir, wsRoot)
	}

	env := strings.TrimSpace(req.TargetEnv)
	var accumAllow []Rule
	for _, f := range r.files {
		if env != "" {
			if tr, ok := f.targets[env]; ok {
				if dec, decided := evalSection(req, tr, &accumAllow, workDir); decided {
					return dec
				}
			}
		}
		if dec, decided := evalSection(req, f.base, &accumAllow, workDir); decided {
			return dec
		}
	}

	if req.Kind == ToolShell && !req.IsRemote && len(accumAllow) > 0 && !isHighLLMDanger(req.LLMDanger) {
		if hybridShellAllowed(req.Command, accumAllow, workDir) {
			return Allow
		}
	}

	return defaultDecision(req, workDir, wsRoot)
}

func evalSection(req Request, sec parsedRules, accumAllow *[]Rule, workingDir string) (Decision, bool) {
	for _, rule := range sec.ask {
		if matchesRule(req, rule, true) {
			return Ask, true
		}
	}
	for _, rule := range sec.deny {
		if matchesRule(req, rule, true) {
			return Deny, true
		}
	}
	*accumAllow = append(*accumAllow, sec.allow...)
	if allowCovered(req, *accumAllow, workingDir) {
		return Allow, true
	}
	return Ask, false
}

func matchesRule(req Request, rule Rule, prefixBare bool) bool {
	switch req.Kind {
	case ToolRead:
		// Write implies Read.
		if rule.Tool != string(ToolRead) && rule.Tool != string(ToolWrite) {
			return false
		}
		if !rule.HasScope || rule.Scope == "*" {
			return true
		}
		return fileMatchesScope(req.FilePath, rule.Scope)

	case ToolWrite:
		if rule.Tool != string(ToolWrite) {
			return false
		}
		if !rule.HasScope || rule.Scope == "*" {
			return true
		}
		return fileMatchesScope(req.FilePath, rule.Scope)

	case ToolShell:
		if rule.Tool != string(ToolShell) {
			return false
		}
		if !rule.HasScope || rule.Scope == "*" {
			return true
		}
		parsed := ParseShellCommand(req.Command)
		for _, sub := range parsed.Subcommands {
			if MatchShellPattern(sub.Words, rule.Scope, prefixBare) ||
				MatchShellPattern(sub.Redirected, rule.Scope, prefixBare) {
				return true
			}
		}
		return false

	case ToolShellHistory:
		return rule.Tool == string(ToolShellHistory)

	case ToolLoadSkill:
		return rule.Tool == string(ToolLoadSkill)

	case ToolCommandHelp:
		if rule.Tool != string(ToolCommandHelp) {
			return false
		}
		if !rule.HasScope || strings.TrimSpace(rule.Scope) == "*" {
			return true
		}
		return matchScopePattern(rule.Scope, req.CommandHelpName)

	case ToolMCP:
		if rule.Tool != string(ToolMCP) {
			return false
		}
		if !rule.HasScope || strings.TrimSpace(rule.Scope) == "*" {
			return true
		}
		return mcpMatchesScope(req.MCPServer, req.MCPTool, rule.Scope)

	default:
		return false
	}
}

func matchScopePattern(pattern, value string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	if value == "" {
		return false
	}
	if globSimple(pattern, value) {
		return true
	}
	ok, err := doublestar.Match(pattern, value)
	return err == nil && ok
}

func mcpMatchesScope(server, tool, scope string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" || server == "" {
		return false
	}
	srvPat, toolPat, hasSlash := strings.Cut(scope, "/")
	if !hasSlash {
		return matchScopePattern(scope, server)
	}
	return matchScopePattern(srvPat, server) && matchScopePattern(toolPat, tool)
}

func allowCovered(req Request, allowRules []Rule, workingDir string) bool {
	if req.Kind != ToolShell {
		for _, rule := range allowRules {
			if matchesRule(req, rule, false) {
				return true
			}
		}
		return false
	}

	parsed := ParseShellCommand(req.Command)
	if !parsed.Opaque && len(parsed.Subcommands) > 0 && allSubcommandsMatchedBySpecific(parsed.Subcommands, allowRules) {
		return true
	}

	if hasBroadShellRule(allowRules) {
		if isHighLLMDanger(req.LLMDanger) {
			return false
		}
		return AnalyzeCommand(req.Command, workingDir).Level == RiskLow
	}
	return false
}

func parseLLMDanger(raw string) (RiskLevel, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "low":
		return RiskLow, true
	case "medium", "med":
		return RiskMedium, true
	case "high":
		return RiskHigh, true
	default:
		return "", false
	}
}

func isHighLLMDanger(raw string) bool {
	lvl, ok := parseLLMDanger(raw)
	return ok && lvl == RiskHigh
}

func hasBroadShellRule(rules []Rule) bool {
	for _, rule := range rules {
		if rule.Tool == string(ToolShell) && (!rule.HasScope || rule.Scope == "*") {
			return true
		}
	}
	return false
}

func allSubcommandsMatchedBySpecific(subcommands []Subcommand, allowRules []Rule) bool {
	for _, sub := range subcommands {
		if !subcommandMatchedBySpecific(sub, allowRules) {
			return false
		}
	}
	return true
}

func subcommandMatchedBySpecific(sub Subcommand, allowRules []Rule) bool {
	for _, rule := range allowRules {
		if rule.Tool != string(ToolShell) || !rule.HasScope || rule.Scope == "*" {
			continue
		}
		if MatchShellPattern(sub.Redirected, rule.Scope, false) {
			return true
		}
	}
	return false
}

func hybridShellAllowed(command string, allowRules []Rule, workingDir string) bool {
	if strings.TrimSpace(command) == "" {
		return false
	}
	parsed := ParseShellCommand(command)
	if parsed.Opaque || len(parsed.Subcommands) == 0 || parsed.HasFileWriteRedir {
		return false
	}
	if AnalyzeCommand(command, workingDir).Level != RiskLow {
		return false
	}
	for _, sub := range parsed.Subcommands {
		if subcommandMatchedBySpecific(sub, allowRules) {
			continue
		}
		if isSafeReadOnlySubcommand(sub, workingDir) {
			continue
		}
		return false
	}
	return true
}

func fileMatchesScope(filePath, scope string) bool {
	scope = filepath.ToSlash(paths.ExpandPath(scope))
	if scope == "" {
		return false
	}

	abs := absClean(filePath)
	resolved := resolvePathWithSymlinks(abs)

	spellings := []string{abs}
	if resolved != abs {
		spellings = append(spellings, resolved)
	}

	cwd, err := os.Getwd()
	var resolvedCwd string
	if err == nil {
		if rc, err2 := filepath.EvalSymlinks(cwd); err2 == nil {
			resolvedCwd = rc
		}
	}

	scopes := []string{scope}
	if strings.HasPrefix(scope, "/") && !strings.ContainsAny(scope, "*?[") {
		if resolvedScope := resolvePathWithSymlinks(filepath.Clean(scope)); filepath.ToSlash(resolvedScope) != scope {
			scopes = append(scopes, filepath.ToSlash(resolvedScope))
		}
	}

	for _, sp := range spellings {
		slash := filepath.ToSlash(sp)
		for _, sc := range scopes {
			if !strings.HasPrefix(sc, "/") {
				if ok, _ := doublestar.Match(sc, filepath.Base(sp)); ok {
					return true
				}
				if ok, _ := doublestar.Match(sc, slash); ok {
					return true
				}
				for _, c := range []string{cwd, resolvedCwd} {
					if c == "" {
						continue
					}
					if rel, err := filepath.Rel(c, sp); err == nil && !strings.HasPrefix(rel, "..") {
						if ok, _ := doublestar.Match(sc, filepath.ToSlash(rel)); ok {
							return true
						}
					}
				}
				continue
			}
			if ok, _ := doublestar.Match(sc, slash); ok {
				return true
			}
		}
	}
	return false
}

func absClean(p string) string {
	expanded := paths.ExpandPath(p)
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return filepath.Clean(expanded)
	}
	return abs
}

func resolvePathWithSymlinks(abs string) string {
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return realPath
	}
	// Resolve existing prefix when file does not yet exist.
	dir := filepath.Dir(abs)
	base := filepath.Base(abs)
	if dir == abs {
		return abs
	}
	return filepath.Join(resolvePathWithSymlinks(dir), base)
}

// DetectProjectScope determines whether project-level rules belong to workspace, directory, or are disallowed ($HOME).
func DetectProjectScope(vcsRoot, workingDir string) ProjectScope {
	home, _ := os.UserHomeDir()
	root := vcsRoot
	if root == "" {
		root = workingDir
	}
	if root != "" && home != "" && samePath(root, home) {
		return ScopeHome
	}
	if vcsRoot != "" {
		return ScopeWorkspace
	}
	return ScopeDirectory
}

func samePath(a, b string) bool {
	ca := resolvePathWithSymlinks(absClean(a))
	cb := resolvePathWithSymlinks(absClean(b))
	return ca == cb
}

// ProjectPermissionsFile returns <root>/.asksh/permissions.toml.
func ProjectPermissionsFile(root string) string {
	return filepath.Join(root, ".asksh", "permissions.toml")
}

// WriteRule appends rule to the allow or deny list in filePath, creating it if needed without duplicates.
func WriteRule(filePath string, rule Rule, disposition string) error {
	if disposition != "allow" && disposition != "deny" {
		return fmt.Errorf("invalid disposition %q", disposition)
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return fmt.Errorf("creating permissions dir: %w", err)
	}

	var doc tomlDoc
	data, err := os.ReadFile(filePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("reading %s: %w", filePath, err)
		}
	} else if len(data) > 0 {
		if err := toml.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("parsing %s: %w", filePath, err)
		}
	}

	ruleStr := rule.String()
	switch disposition {
	case "allow":
		if !slices.Contains(doc.Permissions.Allow, ruleStr) {
			doc.Permissions.Allow = append(doc.Permissions.Allow, ruleStr)
		}
	case "deny":
		if !slices.Contains(doc.Permissions.Deny, ruleStr) {
			doc.Permissions.Deny = append(doc.Permissions.Deny, ruleStr)
		}
	}

	var buf strings.Builder
	enc := toml.NewEncoder(&buf)
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("encoding %s: %w", filePath, err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(filePath), ".perm-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.WriteString(buf.String()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filePath)
}
