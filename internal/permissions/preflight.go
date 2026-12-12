package permissions

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/rselbach/asksh/internal/paths"
	"mvdan.cc/sh/v3/syntax"
)

const (
	maxExpandedTargets  = 50
	maxNestedScriptEval = 4
)

// RiskLevel classifies the preflight safety severity of a shell command.
type RiskLevel string

const (
	// RiskLow indicates no high-risk or medium-risk AST patterns were detected.
	RiskLow RiskLevel = "low"
	// RiskMedium indicates a command that elevates privileges, uses dynamic syntax, or performs moderately risky mutations.
	RiskMedium RiskLevel = "medium"
	// RiskHigh indicates a destructive, irreversible, or remote-execution command pattern.
	RiskHigh RiskLevel = "high"
)

// RiskFinding describes a single AST-verified safety rule hit.
type RiskFinding struct {
	Rule   string    `json:"rule"`
	Reason string    `json:"reason"`
	Level  RiskLevel `json:"level"`
}

// PreflightReport summarizes AST-verified risks and expanded file targets for a shell command.
type PreflightReport struct {
	Level            RiskLevel     `json:"level"`
	Findings         []RiskFinding `json:"findings,omitempty"`
	ExpandedTargets  []string      `json:"expanded_targets,omitempty"`
	TruncatedTargets bool          `json:"truncated_targets,omitempty"`
}

// AnalyzeCommand parses command with a Bash syntax AST and reports destructive patterns and expanded file targets.
func AnalyzeCommand(command, workingDir string) PreflightReport {
	_, report := analyzeCommand(command, workingDir)
	return report
}

func analyzeCommand(command, workingDir string) (ParsedCommand, PreflightReport) {
	report := PreflightReport{Level: RiskLow}
	if strings.TrimSpace(command) == "" {
		return ParsedCommand{Opaque: true}, report
	}

	if workingDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			workingDir = cwd
		}
	}

	c := &preflightCollector{
		workingDir:  workingDir,
		findingSeen: make(map[string]struct{}),
		targetSeen:  make(map[string]struct{}),
	}

	prog, parsed := parseShell(command)
	if prog != nil {
		c.walkNode(prog, 0)
	}

	if parsed.Opaque && !c.hasEval {
		c.addFinding("opaque_command", "Command contains dynamic or unparseable shell syntax", RiskMedium)
	}

	report.Findings = c.findings
	for _, f := range c.findings {
		if riskRank(f.Level) > riskRank(report.Level) {
			report.Level = f.Level
		}
	}

	if len(c.targets) > 0 {
		slices.Sort(c.targets)
		if len(c.targets) > maxExpandedTargets {
			c.targets = c.targets[:maxExpandedTargets]
			report.TruncatedTargets = true
		}
		report.ExpandedTargets = c.targets
	}

	return parsed, report
}

// MergeDanger returns the strictly higher danger level between llmDanger and report.Level,
// along with deduplicated AST finding reasons.
func MergeDanger(llmDanger string, report PreflightReport) (string, string) {
	llmLevel := normalizeDanger(llmDanger)
	reportLevel := report.Level
	if reportLevel == "" {
		reportLevel = RiskLow
	}

	mergedLevel := llmLevel
	if riskRank(reportLevel) > riskRank(mergedLevel) {
		mergedLevel = reportLevel
	}

	if len(report.Findings) == 0 {
		return string(mergedLevel), ""
	}

	seen := make(map[string]struct{}, len(report.Findings))
	reasons := make([]string, 0, len(report.Findings))
	for _, f := range report.Findings {
		reason := strings.TrimSpace(f.Reason)
		if reason == "" {
			continue
		}
		if _, dup := seen[reason]; dup {
			continue
		}
		seen[reason] = struct{}{}
		reasons = append(reasons, reason)
	}
	return string(mergedLevel), strings.Join(reasons, "; ")
}

type preflightCollector struct {
	workingDir  string
	findings    []RiskFinding
	findingSeen map[string]struct{}
	targets     []string
	targetSeen  map[string]struct{}
	hasEval     bool
}

func (c *preflightCollector) addFinding(rule, reason string, level RiskLevel) {
	key := rule + "\x00" + reason
	if _, dup := c.findingSeen[key]; dup {
		return
	}
	c.findingSeen[key] = struct{}{}
	c.findings = append(c.findings, RiskFinding{
		Rule:   rule,
		Reason: reason,
		Level:  level,
	})
}

func (c *preflightCollector) analyzeScript(script string, depth int) {
	if depth >= maxNestedScriptEval || strings.TrimSpace(script) == "" {
		return
	}
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	prog, err := parser.Parse(strings.NewReader(script), "")
	if err != nil {
		c.addFinding("opaque_command", "Command contains dynamic or unparseable shell syntax", RiskMedium)
		return
	}
	c.walkNode(prog, depth)
}

func (c *preflightCollector) walkNode(node syntax.Node, depth int) {
	if node == nil {
		return
	}

	syntax.Walk(node, func(n syntax.Node) bool {
		if n == nil {
			return false
		}
		switch v := n.(type) {
		case *syntax.BinaryCmd:
			if v.Op == syntax.Pipe || v.Op == syntax.PipeAll {
				stages := flattenPipeline(v)
				c.checkPipeline(stages, depth)
				for _, st := range stages {
					c.walkStmt(st, depth)
				}
				return false
			}
		case *syntax.Stmt:
			c.walkStmt(v, depth)
			return false
		}
		return true
	})
}

func (c *preflightCollector) walkStmt(stmt *syntax.Stmt, depth int) {
	if stmt == nil {
		return
	}
	c.checkRedirs(stmt.Redirs)
	for _, r := range stmt.Redirs {
		if r.Word != nil {
			c.walkNode(r.Word, depth)
		}
	}

	if stmt.Cmd == nil {
		return
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		words, cmdDyn, anyDyn := extractCallWords(cmd)
		if cmdDyn {
			c.addFinding("opaque_command", "Command invokes a dynamically constructed executable", RiskMedium)
		}
		if len(words) > 0 {
			c.analyzeWords(words, anyDyn, depth)
		}
		for _, arg := range cmd.Args {
			c.walkWordSubstitutions(arg, depth)
		}
	case *syntax.BinaryCmd:
		if cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll {
			stages := flattenPipeline(cmd)
			c.checkPipeline(stages, depth)
			for _, st := range stages {
				c.walkStmt(st, depth)
			}
			return
		}
		c.walkNode(cmd.X, depth)
		c.walkNode(cmd.Y, depth)
	default:
		c.walkNode(cmd, depth)
	}
}

func (c *preflightCollector) walkWordSubstitutions(w *syntax.Word, depth int) {
	if w == nil {
		return
	}
	syntax.Walk(w, func(n syntax.Node) bool {
		switch s := n.(type) {
		case *syntax.CmdSubst:
			for _, st := range s.Stmts {
				c.walkStmt(st, depth)
			}
			return false
		case *syntax.ProcSubst:
			for _, st := range s.Stmts {
				c.walkStmt(st, depth)
			}
			return false
		}
		return true
	})
}

func flattenPipeline(b *syntax.BinaryCmd) []*syntax.Stmt {
	var stages []*syntax.Stmt
	var appendStmt func(st *syntax.Stmt)
	appendStmt = func(st *syntax.Stmt) {
		if st == nil {
			return
		}
		if inner, ok := st.Cmd.(*syntax.BinaryCmd); ok && (inner.Op == syntax.Pipe || inner.Op == syntax.PipeAll) && len(st.Redirs) == 0 {
			appendStmt(inner.X)
			appendStmt(inner.Y)
			return
		}
		stages = append(stages, st)
	}
	appendStmt(b.X)
	appendStmt(b.Y)
	return stages
}

func (c *preflightCollector) checkPipeline(stages []*syntax.Stmt, _ int) {
	if len(stages) < 2 {
		return
	}
	hasDownloader := false
	for i, st := range stages {
		words := stmtCallWords(st)
		if len(words) == 0 {
			continue
		}
		unwrapped := unwrapCommandWords(words)
		if len(unwrapped) == 0 {
			continue
		}
		base := filepath.Base(unwrapped[0])
		if i < len(stages)-1 && isDownloader(base) {
			hasDownloader = true
		}
		if i > 0 && isShellInterpreter(base) {
			if hasDownloader {
				c.addFinding("pipe_to_shell", "Pipes remote download directly into a shell interpreter ("+base+")", RiskHigh)
				return
			}
			c.addFinding("pipe_to_shell", "Pipes command output directly into a shell interpreter ("+base+")", RiskMedium)
			return
		}
	}
}

func (c *preflightCollector) checkRedirs(redirs []*syntax.Redirect) {
	for _, r := range redirs {
		if !isOverwriteRedir(r.Op) || r.Word == nil {
			continue
		}
		target, dyn := wordValue(r.Word)
		if dyn {
			c.addFinding("opaque_command", "Redirection target is dynamically evaluated", RiskMedium)
		}
		if target == "" || isBenignDevice(target) {
			continue
		}
		if isSystemPath(target) {
			c.addFinding("redirect_overwrite_system", "Overwrite redirection targets system path ("+target+")", RiskHigh)
			continue
		}
		if isDotfile, critical := dotfileRisk(target); isDotfile {
			level := RiskMedium
			if critical {
				level = RiskHigh
			}
			c.addFinding("redirect_overwrite_dotfile", "Overwrite redirection targets dotfile ("+target+")", level)
		}
	}
}

func (c *preflightCollector) analyzeWords(words []string, _ bool, depth int) {
	if len(words) == 0 {
		return
	}
	base := filepath.Base(words[0])

	switch base {
	case "sudo":
		c.addFinding("sudo", "Executes command with elevated privileges (sudo)", RiskMedium)
		if rest := stripSudoArgs(words[1:]); len(rest) > 0 {
			c.analyzeWords(rest, false, depth)
		}
		return
	case "env", "command", "nohup", "nice", "time":
		if rest := stripWrapperArgs(base, words[1:]); len(rest) > 0 {
			c.analyzeWords(rest, false, depth)
		}
		return
	case "xargs":
		if rest := stripXargsArgs(words[1:]); len(rest) > 0 {
			c.analyzeWords(rest, false, depth)
		}
		return
	case "eval":
		c.hasEval = true
		c.addFinding("eval", "Executes dynamically evaluated shell code (eval)", RiskHigh)
		return
	case "rm":
		c.analyzeRm(words[1:])
		return
	case "mv":
		c.addTargets(extractMvTargets(words[1:]))
		return
	case "dd":
		c.analyzeDd(words[1:])
		return
	case "chmod":
		c.analyzeChmod(words[1:])
		return
	case "chown":
		c.addTargets(extractChownTargets(words[1:]))
		return
	case "git":
		c.analyzeGit(words[1:])
		return
	case "kubectl":
		c.analyzeKubectl(words[1:])
		return
	case "docker":
		c.analyzeDocker(words[1:])
		return
	case "curl", "wget", "xh", "http", "https":
		c.analyzeNetworkClient(base, words[1:])
		return
	case "python", "python3", "ruby", "perl", "node", "bun", "deno", "php":
		c.analyzeInterpreter(base, words[1:])
		return
	}

	if strings.HasPrefix(base, "python3.") {
		c.analyzeInterpreter(base, words[1:])
		return
	}

	if base == "mkfs" || strings.HasPrefix(base, "mkfs.") {
		c.addFinding("mkfs", "Filesystem creation/format command ("+base+")", RiskHigh)
		return
	}

	if isShellInterpreter(base) {
		c.analyzeShellInvocation(base, words[1:], depth)
	}
}

func (c *preflightCollector) analyzeShellInvocation(shell string, args []string, depth int) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-c" || arg == "-lc" || arg == "-ec" || arg == "-ic" || arg == "-lic" {
			if i+1 < len(args) {
				c.analyzeScript(args[i+1], depth+1)
			}
			return
		}
		if strings.HasPrefix(arg, "<(") && strings.HasSuffix(arg, ")") {
			inner := strings.TrimSuffix(strings.TrimPrefix(arg, "<("), ")")
			if containsDownloader(inner) {
				c.addFinding("pipe_to_shell", "Executes remote download via process substitution in "+shell, RiskHigh)
			}
		}
	}
}

func (c *preflightCollector) analyzeRm(args []string) {
	var recursive, force, afterDoubleDash bool
	var targets []string

	for _, arg := range args {
		if afterDoubleDash {
			targets = append(targets, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if strings.HasPrefix(arg, "--") {
			switch arg {
			case "--recursive":
				recursive = true
			case "--force":
				force = true
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			for _, flag := range arg[1:] {
				switch flag {
				case 'r', 'R':
					recursive = true
				case 'f':
					force = true
				}
			}
			continue
		}
		targets = append(targets, arg)
	}

	c.addTargets(targets)

	switch {
	case recursive && force:
		c.addFinding("rm_recursive_force", "Recursive forced file deletion (rm -rf)", RiskHigh)
	case recursive:
		c.addFinding("rm_recursive", "Recursive directory deletion (rm -r)", RiskHigh)
	case force:
		hasCritical := false
		hasNonTrivial := false
		for _, t := range targets {
			if isCriticalPath(t) {
				hasCritical = true
				break
			}
			if !isTrivialRmForceTarget(t) {
				hasNonTrivial = true
			}
		}
		if hasCritical {
			c.addFinding("rm_force_critical", "Forced deletion targeting critical or wildcard path (rm -f)", RiskHigh)
		} else if hasNonTrivial {
			c.addFinding("rm_force", "Forced file deletion on non-trivial path (rm -f)", RiskMedium)
		}
	default:
		for _, t := range targets {
			if isCriticalPath(t) {
				c.addFinding("rm_critical", "File deletion targeting critical or system path (rm)", RiskHigh)
				break
			}
		}
	}
}

func (c *preflightCollector) analyzeDd(args []string) {
	hasOutput := false
	for _, arg := range args {
		if !strings.HasPrefix(arg, "of=") {
			continue
		}
		out := strings.TrimPrefix(arg, "of=")
		if isBenignDevice(out) {
			return
		}
		if strings.HasPrefix(out, "/dev/") {
			c.addFinding("dd_device_write", "Raw device write with dd ("+arg+")", RiskHigh)
			return
		}
		hasOutput = true
	}
	if hasOutput {
		c.addFinding("dd_write", "Block-level copy/overwrite with dd", RiskMedium)
	}
}

func (c *preflightCollector) analyzeChmod(args []string) {
	var recursive, hasRef, afterDoubleDash bool
	var positionals []string

	for _, arg := range args {
		if afterDoubleDash {
			positionals = append(positionals, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if strings.HasPrefix(arg, "--") {
			if arg == "--recursive" {
				recursive = true
			} else if strings.HasPrefix(arg, "--reference=") {
				hasRef = true
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			if strings.ContainsRune(arg[1:], 'R') {
				recursive = true
			}
			continue
		}
		positionals = append(positionals, arg)
	}

	var mode string
	var targets []string
	if hasRef {
		targets = positionals
	} else if len(positionals) > 0 {
		mode = positionals[0]
		targets = positionals[1:]
	}

	c.addTargets(targets)

	is777 := mode == "777" || mode == "0777"
	switch {
	case recursive && is777:
		c.addFinding("chmod_recursive_777", "Recursive world-writable permissions (chmod -R 777)", RiskHigh)
	case is777:
		level := RiskMedium
		for _, t := range targets {
			if isCriticalPath(t) {
				level = RiskHigh
				break
			}
		}
		c.addFinding("chmod_777", "World-writable permissions (chmod 777)", level)
	case recursive:
		for _, t := range targets {
			if isCriticalPath(t) {
				c.addFinding("chmod_recursive_critical", "Recursive permission change on critical path (chmod -R)", RiskHigh)
				break
			}
		}
	}
}

func (c *preflightCollector) analyzeGit(args []string) {
	sub, rest := extractSubcommand(args, gitValueFlags)
	switch sub {
	case "reset":
		if slices.Contains(rest, "--hard") {
			c.addFinding("git_reset_hard", "Discards uncommitted changes with git reset --hard", RiskHigh)
		}
	case "clean":
		force, dirOrIgnored, dryRun := false, false, false
		for _, arg := range rest {
			if arg == "--" {
				break
			}
			if arg == "--dry-run" {
				dryRun = true
				continue
			}
			if arg == "--force" {
				force = true
				continue
			}
			if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
				for _, f := range arg[1:] {
					switch f {
					case 'n':
						dryRun = true
					case 'f':
						force = true
					case 'd', 'x', 'X':
						dirOrIgnored = true
					}
				}
			}
		}
		if !dryRun && force && dirOrIgnored {
			c.addFinding("git_clean_force", "Permanently deletes untracked files with git clean", RiskHigh)
		} else if !dryRun && force {
			c.addFinding("git_clean_force", "Deletes untracked files with git clean -f", RiskMedium)
		}
	case "push":
		afterDoubleDash := false
		for _, arg := range rest {
			if arg == "--" {
				afterDoubleDash = true
				continue
			}
			if !afterDoubleDash {
				if arg == "-f" || arg == "--force" {
					c.addFinding("git_push_force", "Force push overwrites remote branch history", RiskHigh)
					return
				}
				if strings.HasPrefix(arg, "--force-with-lease") {
					c.addFinding("git_push_force_lease", "Force push with lease overwrites remote branch history", RiskMedium)
					continue
				}
				if strings.HasPrefix(arg, "-") {
					continue
				}
			}
			if strings.HasPrefix(arg, "+") || strings.Contains(arg, ":+") {
				c.addFinding("git_push_force", "Force push refspec (+ref) overwrites remote branch history", RiskHigh)
				return
			}
		}
	}
}

func (c *preflightCollector) analyzeKubectl(args []string) {
	sub, rest := extractSubcommand(args, kubectlValueFlags)
	if sub != "delete" {
		return
	}
	for _, arg := range rest {
		if arg == "--dry-run" || strings.HasPrefix(arg, "--dry-run=") && !strings.HasSuffix(arg, "=none") {
			return
		}
	}
	c.addFinding("kubectl_delete", "Deletes Kubernetes resources with kubectl delete", RiskHigh)
}

func (c *preflightCollector) analyzeDocker(args []string) {
	var pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-H" || arg == "--host" || arg == "--context" || arg == "-c" || arg == "--config" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		pos = append(pos, arg)
	}
	if len(pos) == 0 {
		return
	}

	if len(pos) >= 2 && pos[0] == "system" && pos[1] == "prune" {
		c.addFinding("docker_system_prune", "Removes unused Docker data with docker system prune", RiskHigh)
		return
	}

	isRM := pos[0] == "rm" || (len(pos) >= 2 && pos[0] == "container" && pos[1] == "rm")
	if !isRM {
		return
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--force" {
			c.addFinding("docker_rm_force", "Force-removes Docker containers with docker rm -f", RiskHigh)
			return
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.ContainsRune(arg[1:], 'f') {
			c.addFinding("docker_rm_force", "Force-removes Docker containers with docker rm -f", RiskHigh)
			return
		}
	}
}

func (c *preflightCollector) analyzeNetworkClient(base string, args []string) {
	switch base {
	case "curl":
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				return
			}
			if isCurlDataFlag(arg) {
				c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
				return
			}
			if arg == "-X" || arg == "--request" {
				if i+1 < len(args) {
					if !isReadOnlyHTTPMethod(args[i+1]) {
						c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
						return
					}
					i++
				}
				continue
			}
			if strings.HasPrefix(arg, "--request=") {
				if !isReadOnlyHTTPMethod(strings.TrimPrefix(arg, "--request=")) {
					c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
					return
				}
				continue
			}
			if strings.HasPrefix(arg, "-X") && len(arg) > 2 && !isReadOnlyHTTPMethod(arg[2:]) {
				c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
				return
			}
		}
	case "wget":
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				return
			}
			switch arg {
			case "--post-data", "--post-file", "--body-data", "--body-file":
				c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
				return
			case "--method":
				if i+1 < len(args) {
					if !isReadOnlyHTTPMethod(args[i+1]) {
						c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
						return
					}
					i++
				}
				continue
			}
			if strings.HasPrefix(arg, "--post-data=") ||
				strings.HasPrefix(arg, "--post-file=") ||
				strings.HasPrefix(arg, "--body-data=") ||
				strings.HasPrefix(arg, "--body-file=") {
				c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
				return
			}
			if strings.HasPrefix(arg, "--method=") && !isReadOnlyHTTPMethod(strings.TrimPrefix(arg, "--method=")) {
				c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
				return
			}
		}
	case "xh", "http", "https":
		for _, arg := range args {
			if arg == "--" {
				return
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			switch strings.ToUpper(arg) {
			case "POST", "PUT", "DELETE", "PATCH":
				c.addFinding("network_write", "Sends data or mutating HTTP request ("+base+")", RiskMedium)
			}
			return
		}
	}
}

func isCurlDataFlag(arg string) bool {
	switch arg {
	case "-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--data-ascii",
		"--json", "-F", "--form", "--form-string", "-T", "--upload-file":
		return true
	}
	for _, prefix := range []string{
		"--data=", "--data-raw=", "--data-binary=", "--data-urlencode=", "--data-ascii=",
		"--json=", "--form=", "--form-string=", "--upload-file=",
	} {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	if strings.HasPrefix(arg, "--") || len(arg) <= 2 {
		return false
	}
	return strings.HasPrefix(arg, "-d") || strings.HasPrefix(arg, "-F") || strings.HasPrefix(arg, "-T")
}

func isReadOnlyHTTPMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "GET", "HEAD", "OPTIONS":
		return true
	default:
		return false
	}
}

func (c *preflightCollector) analyzeInterpreter(base string, args []string) {
	isInline := false
	switch {
	case base == "python" || base == "python3" || strings.HasPrefix(base, "python3."):
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "-c" || (strings.HasPrefix(arg, "-c") && !strings.HasPrefix(arg, "--")) {
				isInline = true
				break
			}
		}
	case base == "node" || base == "bun":
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "-e" || arg == "-p" || arg == "--eval" || arg == "--print" ||
				strings.HasPrefix(arg, "--eval=") || strings.HasPrefix(arg, "--print=") ||
				((strings.HasPrefix(arg, "-e") || strings.HasPrefix(arg, "-p")) && !strings.HasPrefix(arg, "--")) {
				isInline = true
				break
			}
		}
	case base == "deno":
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			isInline = arg == "eval"
			break
		}
	case base == "ruby" || base == "perl":
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "-e" || arg == "-E" ||
				((strings.HasPrefix(arg, "-e") || strings.HasPrefix(arg, "-E")) && !strings.HasPrefix(arg, "--")) {
				isInline = true
				break
			}
		}
	case base == "php":
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "-r" || (strings.HasPrefix(arg, "-r") && !strings.HasPrefix(arg, "--")) {
				isInline = true
				break
			}
		}
	}
	if isInline {
		c.addFinding("inline_interpreter", "Executes inline code via "+base, RiskMedium)
	}
}

func (c *preflightCollector) addTargets(rawTargets []string) {
	for _, raw := range rawTargets {
		if raw == "" {
			continue
		}
		resolved := resolveTargetPath(raw, c.workingDir)
		if resolved == "" {
			continue
		}

		if hasGlobMeta(resolved) {
			matches, err := doublestar.FilepathGlob(resolved)
			if err != nil {
				continue
			}
			for _, m := range matches {
				c.recordTarget(filepath.Clean(m))
			}
			continue
		}

		if _, err := os.Lstat(resolved); err == nil {
			c.recordTarget(filepath.Clean(resolved))
		}
	}
}

func (c *preflightCollector) recordTarget(p string) {
	if _, dup := c.targetSeen[p]; dup {
		return
	}
	c.targetSeen[p] = struct{}{}
	c.targets = append(c.targets, p)
}

func resolveTargetPath(raw, workingDir string) string {
	if strings.HasPrefix(raw, "~") {
		expanded := paths.ExpandPath(raw)
		if filepath.IsAbs(expanded) {
			return filepath.Clean(expanded)
		}
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	if workingDir == "" {
		return filepath.Clean(raw)
	}
	return filepath.Clean(filepath.Join(workingDir, raw))
}

func hasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

func extractCallWords(call *syntax.CallExpr) (words []string, cmdDynamic bool, anyDynamic bool) {
	words = make([]string, 0, len(call.Args))
	for i, arg := range call.Args {
		s, dyn := wordValue(arg)
		if dyn {
			anyDynamic = true
			if i == 0 {
				cmdDynamic = true
			}
		}
		if s != "" {
			words = append(words, s)
		}
	}
	return words, cmdDynamic, anyDynamic
}

func stmtCallWords(st *syntax.Stmt) []string {
	if st == nil {
		return nil
	}
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return nil
	}
	words, _, _ := extractCallWords(call)
	return words
}

func wordValue(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	var buf bytes.Buffer
	printWordUnquoted(&buf, w.Parts)
	return buf.String(), partsHaveDynamic(w.Parts)
}

func printWordUnquoted(buf *bytes.Buffer, parts []syntax.WordPart) {
	printer := syntax.NewPrinter()
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			buf.WriteString(p.Value)
		case *syntax.SglQuoted:
			buf.WriteString(p.Value)
		case *syntax.DblQuoted:
			printWordUnquoted(buf, p.Parts)
		default:
			_ = printer.Print(buf, part)
		}
	}
}

func partsHaveDynamic(parts []syntax.WordPart) bool {
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp:
			return true
		case *syntax.DblQuoted:
			if partsHaveDynamic(p.Parts) {
				return true
			}
		}
	}
	return false
}

func extractMvTargets(args []string) []string {
	var targets []string
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if afterDoubleDash {
			targets = append(targets, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if arg == "-t" && i+1 < len(args) {
			targets = append(targets, args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(arg, "--target-directory=") {
			targets = append(targets, strings.TrimPrefix(arg, "--target-directory="))
			continue
		}
		if (arg == "-S" || arg == "--suffix") && i+1 < len(args) {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		targets = append(targets, arg)
	}
	return targets
}

func extractChownTargets(args []string) []string {
	var positionals []string
	hasRef, afterDoubleDash := false, false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if afterDoubleDash {
			positionals = append(positionals, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if strings.HasPrefix(arg, "--reference=") {
			hasRef = true
			continue
		}
		if arg == "--from" && i+1 < len(args) {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		positionals = append(positionals, arg)
	}
	if hasRef {
		return positionals
	}
	if len(positionals) <= 1 {
		return nil
	}
	return positionals[1:]
}

var gitValueFlags = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true,
}

var kubectlValueFlags = map[string]bool{
	"-n": true, "--namespace": true, "--context": true, "--kubeconfig": true, "-o": true, "--output": true,
}

func extractSubcommand(args []string, valueFlags map[string]bool) (string, []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return args[i+1], args[i+2:]
			}
			return "", nil
		}
		if valueFlags[arg] {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return arg, args[i+1:]
	}
	return "", nil
}

func unwrapCommandWords(words []string) []string {
	cur := words
	for len(cur) > 0 {
		base := filepath.Base(cur[0])
		switch base {
		case "sudo":
			cur = stripSudoArgs(cur[1:])
		case "env", "command", "nohup", "nice", "time":
			cur = stripWrapperArgs(base, cur[1:])
		default:
			return cur
		}
	}
	return cur
}

func stripSudoArgs(args []string) []string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return args[i+1:]
		}
		switch arg {
		case "-u", "-g", "-C", "-D", "-h", "-p", "-r", "-t", "-T", "-U", "--user", "--group", "--host", "--prompt":
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return args[i:]
	}
	return nil
}

func stripWrapperArgs(wrapper string, args []string) []string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return args[i+1:]
		}
		if wrapper == "env" {
			if arg == "-u" || arg == "-C" || arg == "-S" || arg == "--unset" || arg == "--chdir" {
				i++
				continue
			}
			if strings.Contains(arg, "=") && !strings.HasPrefix(arg, "-") {
				continue
			}
		}
		if wrapper == "nice" && arg == "-n" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return args[i:]
	}
	return nil
}

func stripXargsArgs(args []string) []string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return args[i+1:]
		}
		switch arg {
		case "-I", "-L", "-n", "-P", "-s", "-d", "-E", "-J":
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return args[i:]
	}
	return nil
}

func isDownloader(base string) bool {
	switch base {
	case "curl", "wget", "fetch", "xh", "http", "https":
		return true
	default:
		return false
	}
}

func containsDownloader(script string) bool {
	parsed := ParseShellCommand(script)
	for _, sub := range parsed.Subcommands {
		if len(sub.Words) > 0 && isDownloader(filepath.Base(sub.Words[0])) {
			return true
		}
	}
	return false
}

func isShellInterpreter(base string) bool {
	switch base {
	case "sh", "bash", "zsh", "dash", "ash", "ksh", "fish", "csh", "tcsh":
		return true
	default:
		return false
	}
}

func isOverwriteRedir(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.RdrClob, syntax.RdrAll, syntax.RdrAllClob:
		return true
	default:
		return false
	}
}

func isBenignDevice(target string) bool {
	clean := filepath.Clean(target)
	switch clean {
	case "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/zero", "/dev/tty":
		return true
	default:
		return strings.HasPrefix(clean, "/dev/fd/")
	}
}

var systemPathPrefixes = []string{
	"/etc",
	"/usr",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/boot",
	"/sys",
	"/proc",
	"/dev",
	"/System",
	"/Applications",
	"/private/etc",
	"/var/log",
	"/var/db",
	"/var/run",
	"/var/lib",
	"/var/spool",
	"/var/root",
	"/var/empty",
	"/private/var/log",
	"/private/var/db",
}

func isSystemPath(raw string) bool {
	if isBenignDevice(raw) {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(raw))
	if clean == "/" {
		return true
	}
	for _, prefix := range systemPathPrefixes {
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return true
		}
	}
	return false
}

var criticalDotfiles = map[string]bool{
	".bashrc":       true,
	".zshrc":        true,
	".bash_profile": true,
	".zprofile":     true,
	".zshenv":       true,
	".profile":      true,
	".bash_login":   true,
	".kshrc":        true,
	".cshrc":        true,
	".tcshrc":       true,
	".env":          true,
	".netrc":        true,
	".npmrc":        true,
	".gitconfig":    true,
	".ssh":          true,
	".gnupg":        true,
	".aws":          true,
	".kube":         true,
	".asksh":        true,
}

func dotfileRisk(raw string) (isDotfile bool, critical bool) {
	rel := strings.TrimPrefix(raw, "~/")
	if rel == raw {
		rel = strings.TrimPrefix(raw, "$HOME/")
	}
	if rel == raw {
		rel = strings.TrimPrefix(raw, "${HOME}/")
	}
	if rel == "~" || rel == "$HOME" || rel == "${HOME}" {
		return true, true
	}

	slash := filepath.ToSlash(filepath.Clean(rel))
	if slash == "." || slash == ".." || slash == "/" {
		return false, false
	}

	segments := strings.Split(slash, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		if strings.HasPrefix(seg, ".") {
			isDotfile = true
			if criticalDotfiles[seg] || strings.HasPrefix(seg, ".env.") {
				critical = true
			}
		}
	}
	return isDotfile, critical
}

func isCriticalPath(raw string) bool {
	clean := filepath.ToSlash(filepath.Clean(raw))
	switch clean {
	case "/", "/*", "~", "~/", "$HOME", "${HOME}", "*", ".", "..":
		return true
	}
	if strings.HasPrefix(clean, "~/*") || strings.HasPrefix(clean, "$HOME/*") || strings.HasPrefix(clean, "${HOME}/*") {
		return true
	}
	if isSystemPath(raw) {
		return true
	}
	_, critDot := dotfileRisk(raw)
	return critDot
}

func isTrivialRmForceTarget(raw string) bool {
	if hasGlobMeta(raw) {
		return false
	}
	if isBenignDevice(raw) {
		return true
	}
	clean := filepath.ToSlash(filepath.Clean(raw))
	return strings.HasPrefix(clean, "/tmp/") || strings.HasPrefix(clean, "/var/tmp/")
}

func riskRank(level RiskLevel) int {
	switch level {
	case RiskHigh:
		return 2
	case RiskMedium:
		return 1
	default:
		return 0
	}
}

func normalizeDanger(raw string) RiskLevel {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "high":
		return RiskHigh
	case "medium", "med":
		return RiskMedium
	default:
		return RiskLow
	}
}
