package permissions

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/rselbach/asksh/internal/paths"
)

var sensitiveSegments = map[string]bool{
	".docker":          true,
	".git-credentials": true,
	".pgpass":          true,
	".my.cnf":          true,
	".pypirc":          true,
	".terraformrc":     true,
	"id_rsa":           true,
	"id_ed25519":       true,
	"id_ecdsa":         true,
	"id_dsa":           true,
	"kubeconfig":       true,
}

var sensitiveExtensions = map[string]bool{
	".pem":  true,
	".key":  true,
	".p12":  true,
	".pfx":  true,
	".jks":  true,
	".kdbx": true,
}

var safeReadOnlyCommands = map[string]bool{
	"ls": true, "ll": true, "la": true, "tree": true, "pwd": true, "cd": true,
	"echo": true, "printf": true, "true": true, "false": true, "[": true, "test": true,
	"cat": true, "head": true, "tail": true, "nl": true, "tac": true, "rev": true,
	"wc": true, "cut": true, "tr": true, "paste": true, "comm": true, "diff": true,
	"cmp": true, "col": true, "expand": true, "unexpand": true, "fold": true, "fmt": true,
	"column": true, "strings": true, "hexdump": true, "xxd": true, "od": true,
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "ag": true, "ack": true,
	"du": true, "df": true, "stat": true, "file": true, "readlink": true, "realpath": true,
	"basename": true, "dirname": true, "md5": true, "md5sum": true, "sha1sum": true,
	"sha256sum": true, "shasum": true, "cksum": true,
	"which": true, "whereis": true, "type": true, "whence": true,
	"uname": true, "whoami": true, "id": true, "hostname": true, "date": true,
	"uptime": true, "arch": true, "nproc": true, "sw_vers": true, "lsb_release": true,
	"ps": true, "pgrep": true, "lsof": true, "jobs": true, "jq": true,
}

func workspaceRootFor(workingDir string) string {
	if strings.TrimSpace(workingDir) == "" {
		return ""
	}
	abs := absClean(workingDir)
	home, _ := os.UserHomeDir()
	if vcsRoot := paths.VCSRoot(abs); vcsRoot != "" && (home == "" || !samePath(vcsRoot, home)) {
		return absClean(vcsRoot)
	}
	if home != "" && samePath(abs, home) {
		return ""
	}
	return abs
}

func isWithinDir(candidate, root string) bool {
	if candidate == "" || root == "" {
		return false
	}
	resolvedRoot := resolvePathWithSymlinks(absClean(root))
	resolvedCand := resolvePathWithSymlinks(absClean(candidate))
	rel, err := filepath.Rel(resolvedRoot, resolvedCand)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isSensitiveReadPath(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	expanded := paths.ExpandPath(trimmed)
	if isBenignDevice(expanded) {
		return false
	}
	if isSystemPath(expanded) {
		return true
	}
	if _, critical := dotfileRisk(expanded); critical {
		return true
	}

	slash := filepath.ToSlash(filepath.Clean(expanded))
	for _, seg := range strings.Split(slash, "/") {
		if sensitiveSegments[seg] {
			return true
		}
	}

	lower := strings.ToLower(filepath.Base(slash))
	if lower == ".env" || strings.HasPrefix(lower, ".env.") {
		return true
	}
	if sensitiveExtensions[filepath.Ext(lower)] {
		return true
	}
	return strings.Contains(lower, "credentials") || strings.Contains(lower, "secret")
}

func isSafeDefaultRead(filePath, workspaceRoot string) bool {
	if strings.TrimSpace(filePath) == "" || workspaceRoot == "" {
		return false
	}
	abs := absClean(filePath)
	resolved := resolvePathWithSymlinks(abs)
	if !isWithinDir(abs, workspaceRoot) || !isWithinDir(resolved, workspaceRoot) {
		return false
	}
	return !isSensitiveReadPath(abs) && !isSensitiveReadPath(resolved)
}

func defaultDecision(req Request, workingDir, workspaceRoot string) Decision {
	switch req.Kind {
	case ToolLoadSkill:
		if !req.HasDynamic {
			return Allow
		}
		return Ask
	case ToolCommandHelp, ToolShellHistory:
		return Allow
	case ToolRead:
		if !req.IsRemote && isSafeDefaultRead(req.FilePath, workspaceRoot) {
			return Allow
		}
		return Ask
	case ToolShell:
		if req.IsRemote {
			return Ask
		}
		if isDefaultSafeShellCommand(req.Command, workingDir) {
			if !isHighLLMDanger(req.LLMDanger) {
				return Allow
			}
			return Ask
		}
		if isAutoApprovedByLLMRisk(req, workingDir) {
			return Allow
		}
		return Ask
	default:
		return Ask
	}
}

func isAutoApprovedByLLMRisk(req Request, workingDir string) bool {
	if !strings.EqualFold(strings.TrimSpace(req.AutoApproveRisk), "low") {
		return false
	}
	llmLevel, ok := parseLLMDanger(req.LLMDanger)
	if !ok || llmLevel != RiskLow {
		return false
	}
	if strings.TrimSpace(req.Command) == "" {
		return false
	}
	parsed := ParseShellCommand(req.Command)
	if parsed.Opaque || len(parsed.Subcommands) == 0 || parsed.HasFileWriteRedir {
		return false
	}
	if AnalyzeCommand(req.Command, workingDir).Level != RiskLow {
		return false
	}
	for _, sub := range parsed.Subcommands {
		if len(sub.Redirected) > 1 && hasSensitivePathArg(sub.Redirected[1:], workingDir) {
			return false
		}
	}
	return true
}

func isDefaultSafeShellCommand(command, workingDir string) bool {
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
		if !isSafeReadOnlySubcommand(sub, workingDir) {
			return false
		}
	}
	return true
}

func isSafeReadOnlySubcommand(sub Subcommand, workingDir string) bool {
	if len(sub.Words) == 0 {
		return false
	}
	if hasSensitivePathArg(sub.Redirected[1:], workingDir) {
		return false
	}

	base := filepath.Base(sub.Words[0])
	args := sub.Words[1:]
	if safeReadOnlyCommands[base] {
		return true
	}

	switch base {
	case "sort":
		return isSafeSort(args)
	case "uniq":
		return isSafeUniq(args)
	case "command":
		return isSafeCommandBuiltin(args)
	case "sysctl":
		return isSafeSysctl(args)
	case "find":
		return isSafeFind(args)
	case "fd":
		return isSafeFd(args)
	case "git":
		return isSafeReadOnlyGit(args)
	case "jj":
		return isSafeReadOnlyJJ(args)
	case "docker":
		return isSafeReadOnlyDocker(args)
	case "kubectl":
		return isSafeReadOnlyKubectl(args)
	case "go":
		return isSafeReadOnlyGo(args)
	case "cargo":
		return isSafeReadOnlyCargo(args)
	default:
		return false
	}
}

func hasSensitivePathArg(tokens []string, workingDir string) bool {
	for _, tok := range tokens {
		if isRedirOpToken(tok) {
			continue
		}
		cand := stripEnclosingQuotes(tok)
		if cand == "" {
			continue
		}
		if strings.HasPrefix(cand, "-") {
			if _, val, ok := strings.Cut(cand, "="); ok && val != "" {
				if isSensitiveArgValue(val, workingDir) {
					return true
				}
			}
			continue
		}
		if isSensitiveArgValue(cand, workingDir) {
			return true
		}
	}
	return false
}

func isSensitiveArgValue(val, workingDir string) bool {
	val = stripEnclosingQuotes(val)
	if val == "" || isBenignDevice(val) {
		return false
	}
	if isSensitiveReadPath(val) {
		return true
	}
	return isSensitiveReadPath(resolveTargetPath(val, workingDir))
}

func stripEnclosingQuotes(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func isRedirOpToken(tok string) bool {
	rest := strings.TrimLeft(tok, "0123456789")
	switch rest {
	case ">", ">>", "<", "<>", "<&", ">&", ">|", ">>|", "<<", "<<-", "<<<", "&>", "&>|", "&>>", "&>>|":
		return true
	default:
		return false
	}
}

func isSafeSort(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return true
		}
		if arg == "-o" || arg == "--output" || strings.HasPrefix(arg, "--output=") {
			return false
		}
		if strings.HasPrefix(arg, "-o") && len(arg) > 2 {
			return false
		}
	}
	return true
}

func isSafeUniq(args []string) bool {
	positionals := 0
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !afterDoubleDash && arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(arg, "-") && arg != "-" {
			if arg == "-f" || arg == "-s" || arg == "-w" || arg == "--skip-fields" || arg == "--skip-chars" || arg == "--check-chars" {
				i++
			}
			continue
		}
		positionals++
		if positionals > 1 {
			return false
		}
	}
	return true
}

func isSafeCommandBuiltin(args []string) bool {
	hasQueryFlag := false
	hasTarget := false
	afterDoubleDash := false
	for _, arg := range args {
		if !afterDoubleDash && arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(arg, "-") && len(arg) > 1 {
			for _, f := range arg[1:] {
				switch f {
				case 'v', 'V':
					hasQueryFlag = true
				case 'p':
					// -p uses default PATH and can still combine with -v/-V.
				default:
					return false
				}
			}
			continue
		}
		hasTarget = true
	}
	return hasQueryFlag && hasTarget
}

func isSafeSysctl(args []string) bool {
	for _, arg := range args {
		if arg == "-w" || arg == "--write" || strings.Contains(arg, "=") {
			return false
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.ContainsRune(arg[1:], 'w') {
			return false
		}
	}
	return true
}

func isSafeFind(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
			return false
		}
	}
	return true
}

func isSafeFd(args []string) bool {
	for _, arg := range args {
		if arg == "-x" || arg == "--exec" || arg == "-X" || arg == "--exec-batch" ||
			strings.HasPrefix(arg, "--exec=") || strings.HasPrefix(arg, "--exec-batch=") {
			return false
		}
	}
	return true
}

func isSafeReadOnlyGit(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "-c" || arg == "--config-env" || strings.HasPrefix(arg, "--config-env=") {
			return false
		}
		if gitValueFlags[arg] {
			i++
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			break
		}
	}

	sub, rest := extractSubcommand(args, gitValueFlags)
	for _, arg := range rest {
		if arg == "--output" || strings.HasPrefix(arg, "--output=") {
			return false
		}
	}

	switch sub {
	case "status", "diff", "log", "show", "rev-parse", "rev-list", "merge-base",
		"describe", "shortlog", "blame", "annotate", "ls-files", "ls-tree",
		"ls-remote", "cat-file", "check-ignore", "grep":
		return true
	case "branch":
		return isSafeGitBranch(rest)
	case "tag":
		return isSafeGitTag(rest)
	case "remote":
		return len(rest) == 0 || allVerboseFlags(rest) || rest[0] == "show" || rest[0] == "get-url"
	case "reflog":
		return len(rest) == 0 || rest[0] == "show" || strings.HasPrefix(rest[0], "-")
	case "stash":
		return len(rest) > 0 && (rest[0] == "list" || rest[0] == "show")
	default:
		return false
	}
}

func isSafeGitBranch(rest []string) bool {
	for _, arg := range rest {
		if arg == "--" {
			return false
		}
		switch arg {
		case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose",
			"--show-current", "--list", "-l", "--merged", "--no-merged",
			"--contains", "--no-contains", "--no-color", "--points-at", "--no-column":
			continue
		}
		if strings.HasPrefix(arg, "--sort=") ||
			strings.HasPrefix(arg, "--format=") ||
			strings.HasPrefix(arg, "--color") ||
			strings.HasPrefix(arg, "--column") {
			continue
		}
		return false
	}
	return true
}

func isSafeGitTag(rest []string) bool {
	if len(rest) == 0 {
		return true
	}
	hasList := false
	for _, arg := range rest {
		switch arg {
		case "-d", "--delete", "-f", "--force", "-a", "--annotate", "-s", "--sign", "-u", "-m":
			return false
		case "-l", "--list":
			hasList = true
		}
		if strings.HasPrefix(arg, "-m") || strings.HasPrefix(arg, "-u") || strings.HasPrefix(arg, "--message=") {
			return false
		}
	}
	return hasList
}

func allVerboseFlags(args []string) bool {
	for _, arg := range args {
		if arg != "-v" && arg != "--verbose" {
			return false
		}
	}
	return len(args) > 0
}

var jjValueFlags = map[string]bool{
	"-R": true, "--repository": true, "--at-op": true, "--color": true,
}

func isSafeReadOnlyJJ(args []string) bool {
	for _, arg := range args {
		if arg == "--config" || strings.HasPrefix(arg, "--config=") ||
			arg == "--config-toml" || strings.HasPrefix(arg, "--config-toml=") {
			return false
		}
	}
	sub, rest := extractSubcommand(args, jjValueFlags)
	switch sub {
	case "status", "st", "log", "diff", "show", "evolog":
		return true
	case "file":
		next, _ := extractSubcommand(rest, jjValueFlags)
		return next == "list" || next == "show"
	case "bookmark":
		next, _ := extractSubcommand(rest, jjValueFlags)
		return next == "list"
	case "op":
		next, _ := extractSubcommand(rest, jjValueFlags)
		return next == "log" || next == "show"
	default:
		return false
	}
}

func isSafeReadOnlyDocker(args []string) bool {
	var pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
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
		return false
	}
	switch pos[0] {
	case "ps", "images", "logs", "inspect", "version", "info":
		return true
	case "network", "volume":
		return len(pos) >= 2 && pos[1] == "ls"
	case "compose":
		return len(pos) >= 2 && (pos[1] == "ps" || pos[1] == "logs")
	default:
		return false
	}
}

func isSafeReadOnlyKubectl(args []string) bool {
	sub, rest := extractSubcommand(args, kubectlValueFlags)
	switch sub {
	case "get", "describe", "logs", "explain", "api-resources", "version", "cluster-info":
		return true
	case "config":
		next, _ := extractSubcommand(rest, kubectlValueFlags)
		return next == "current-context" || next == "get-contexts"
	default:
		return false
	}
}

func isSafeReadOnlyGo(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "version", "env", "list", "doc", "vet":
		return true
	default:
		return false
	}
}

func isSafeReadOnlyCargo(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "metadata", "tree", "version":
		return true
	default:
		return false
	}
}
