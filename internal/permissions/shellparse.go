package permissions

import (
	"bytes"
	"slices"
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
	_, parsed := parseShell(command)
	return parsed
}

func parseShell(command string) (*syntax.File, ParsedCommand) {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	prog, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, ParsedCommand{Opaque: true}
	}
	var out ParsedCommand
	syntax.Walk(prog, func(node syntax.Node) bool {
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
				if dynamic && (i == 0 || len(words) > 0 && (words[0] == "source" || words[0] == ".")) {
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
		}
		return true
	})
	if len(out.Subcommands) == 0 {
		out.Opaque = true
	}
	return prog, out
}

func wordToText(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	if len(w.Parts) == 1 {
		if lit, ok := w.Parts[0].(*syntax.Lit); ok {
			return lit.Value, false
		}
		if sq, ok := w.Parts[0].(*syntax.SglQuoted); ok {
			return sq.Value, false
		}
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
		return slices.Equal(words, patWords)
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
	return len(prefix) > 0 && len(words) >= len(prefix) && slices.Equal(words[:len(prefix)], prefix)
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
