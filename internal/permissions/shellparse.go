package permissions

import (
	"bytes"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Subcommand represents an individual command invocation and its redirections extracted from a shell AST.
type Subcommand struct {
	Words      []string
	Redirected []string
}

// ParsedCommand holds all subcommands extracted from a shell command string.
type ParsedCommand struct {
	Subcommands       []Subcommand
	Opaque            bool
	HasFileWriteRedir bool
}

// ParseShellCommand parses command using a Bash syntax parser and extracts every subcommand and redirection.
func ParseShellCommand(command string) ParsedCommand {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	prog, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		return ParsedCommand{Opaque: true}
	}

	var out ParsedCommand
	syntax.Walk(prog, func(node syntax.Node) bool {
		if node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			words := make([]string, 0, len(n.Args))
			for i, arg := range n.Args {
				s, dynamic := wordToText(arg)
				if i == 0 && dynamic {
					out.Opaque = true
				}
				if s != "" {
					words = append(words, s)
				}
			}
			if len(words) > 0 {
				if words[0] == "eval" || words[0] == "source" || words[0] == "." {
					for _, a := range n.Args[1:] {
						if _, dyn := wordToText(a); dyn {
							out.Opaque = true
						}
					}
				}
				sub := Subcommand{Words: words}
				out.Subcommands = append(out.Subcommands, sub)
			}
		case *syntax.Stmt:
			if len(n.Redirs) > 0 && len(out.Subcommands) > 0 {
				// Attach redirects to the command if CallExpr hasn't been visited yet,
				// or capture after walking Stmt. Handled below by checking Stmt directly.
			}
		}
		return true
	})

	// Attach statement-level redirections to the inner CallExpr subcommands.
	out.Subcommands = nil
	collectStmtCommands(prog, &out)
	if len(out.Subcommands) == 0 {
		out.Opaque = true
	}
	return out
}

func collectStmtCommands(root syntax.Node, out *ParsedCommand) {
	syntax.Walk(root, func(node syntax.Node) bool {
		stmt, ok := node.(*syntax.Stmt)
		if !ok {
			return true
		}
		var redirWords []string
		for _, r := range stmt.Redirs {
			op := r.Op.String()
			target, dyn := wordToText(r.Word)
			if dyn {
				out.Opaque = true
			}
			if isFileWriteRedir(r.Op, target) {
				out.HasFileWriteRedir = true
			}
			if op != "" {
				redirWords = append(redirWords, op)
			}
			if target != "" {
				redirWords = append(redirWords, target)
			}
		}

		if call, isCall := stmt.Cmd.(*syntax.CallExpr); isCall && len(call.Args) > 0 {
			words := make([]string, 0, len(call.Args))
			for i, arg := range call.Args {
				s, dynamic := wordToText(arg)
				if i == 0 && dynamic {
					out.Opaque = true
				}
				if s != "" {
					words = append(words, s)
				}
			}
			if len(words) > 0 {
				if words[0] == "eval" {
					out.Opaque = true
				}
				redirected := make([]string, 0, len(words)+len(redirWords))
				redirected = append(redirected, words...)
				redirected = append(redirected, redirWords...)
				out.Subcommands = append(out.Subcommands, Subcommand{
					Words:      words,
					Redirected: redirected,
				})
			}
			// Walk inside CallExpr args for nested $(...) or <(...) substitutions.
			for _, arg := range call.Args {
				collectStmtCommands(arg, out)
			}
			for _, r := range stmt.Redirs {
				collectStmtCommands(r.Word, out)
			}
			return false
		}
		return true
	})
}

func wordToText(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	var buf bytes.Buffer
	printer := syntax.NewPrinter()
	_ = printer.Print(&buf, w)

	dynamic := false
	for _, part := range w.Parts {
		switch part.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp:
			dynamic = true
		}
	}
	if len(w.Parts) == 1 {
		if lit, ok := w.Parts[0].(*syntax.Lit); ok {
			return lit.Value, false
		}
		if sq, ok := w.Parts[0].(*syntax.SglQuoted); ok {
			return sq.Value, false
		}
	}
	return buf.String(), dynamic
}

// MatchShellPattern matches command words against a Shell permission pattern.
// When prefixBare is true (deny/ask), a pattern without `*` matches as a word prefix.
// When prefixBare is false (allow), a pattern without `*` requires an exact word-list match.
func MatchShellPattern(words []string, pattern string, prefixBare bool) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || len(words) == 0 {
		return false
	}
	if pattern == "*" {
		return true
	}

	// Trailing " *" means word-boundary match: `git commit *` matches `git commit` and `git commit -m foo`,
	// whereas `ls *` matches `ls` and `ls -la` (not `lsof`).
	if strings.HasSuffix(pattern, " *") && !strings.Contains(strings.TrimSuffix(pattern, " *"), "*") {
		prefixWords := strings.Fields(strings.TrimSuffix(pattern, " *"))
		return hasWordPrefix(words, prefixWords)
	}

	patWords := strings.Fields(pattern)
	if !strings.Contains(pattern, "*") {
		if prefixBare {
			return hasWordPrefix(words, patWords)
		}
		if len(words) != len(patWords) {
			return false
		}
		for i := range words {
			if words[i] != patWords[i] {
				return false
			}
		}
		return true
	}

	// General wildcard pattern across words: match joined command string for prefix/glob patterns like `ls*`
	// or multi-word `*` like `git * --amend`.
	if len(patWords) == 1 && strings.HasSuffix(patWords[0], "*") && strings.Count(patWords[0], "*") == 1 {
		prefix := strings.TrimSuffix(patWords[0], "*")
		return strings.HasPrefix(words[0], prefix)
	}

	return matchWordsWithWildcard(words, patWords)
}

func hasWordPrefix(words, prefix []string) bool {
	if len(prefix) == 0 || len(words) < len(prefix) {
		return false
	}
	for i := range prefix {
		if words[i] != prefix[i] {
			return false
		}
	}
	return true
}

func matchWordsWithWildcard(words, pat []string) bool {
	// DP over word tokens where a pattern word "*" matches 0 or more command words,
	// or intra-word "*" matches glob characters within a single word.
	m, n := len(pat), len(words)
	dp := make([][]bool, m+1)
	for i := range dp {
		dp[i] = make([]bool, n+1)
	}
	dp[0][0] = true
	for i := 1; i <= m; i++ {
		if pat[i-1] == "*" {
			dp[i][0] = dp[i-1][0]
		}
	}

	for i := 1; i <= m; i++ {
		for j := 1; j <= n; j++ {
			if pat[i-1] == "*" {
				dp[i][j] = dp[i-1][j] || dp[i][j-1]
				continue
			}
			if dp[i-1][j-1] && globSimple(pat[i-1], words[j-1]) {
				dp[i][j] = true
			}
		}
	}
	return dp[m][n]
}

func globSimple(pattern, s string) bool {
	// Simple '*' wildcard matching within a single token.
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	rest := s[len(parts[0]):]
	for i := 1; i < len(parts)-1; i++ {
		idx := strings.Index(rest, parts[i])
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(parts[i]):]
	}
	return strings.HasSuffix(rest, parts[len(parts)-1])
}

func isFileWriteRedir(op syntax.RedirOperator, target string) bool {
	switch op {
	case syntax.RdrOut,
		syntax.AppOut,
		syntax.RdrInOut,
		syntax.RdrClob,
		syntax.AppClob,
		syntax.RdrAll,
		syntax.RdrAllClob,
		syntax.AppAll,
		syntax.AppAllClob:
		return !isBenignDevice(target)
	case syntax.DplOut:
		if target == "" || target == "-" || isAllASCIIDigits(target) {
			return false
		}
		return !isBenignDevice(target)
	default:
		return false
	}
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
