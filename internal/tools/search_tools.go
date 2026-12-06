package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
)

const (
	defaultGrepResults = 50
	maxSearchResults   = 200
	binaryCheckBytes   = 8192
	maxGrepLineRunes   = 400
)

var alwaysSkipDirs = map[string]bool{
	".git":         true,
	".jj":          true,
	"node_modules": true,
}

type grepFilesTool struct{}

func (t grepFilesTool) Name() string { return "grep_files" }
func (t grepFilesTool) ReadOnly() bool {
	return true
}
func (t grepFilesTool) Enabled(caps config.Capabilities, _, _ bool) bool {
	return caps.FileTools()
}

func (t grepFilesTool) Schema() llm.ToolDefinition {
	return llm.ToolDefinition{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "grep_files",
			Description: "Search file contents with a regular expression or literal pattern, skipping VCS, node_modules, hidden build dirs, and binary files.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Regular expression (or literal string when literal=true) to search for.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "File or directory to search (defaults to working directory).",
					},
					"glob": map[string]any{
						"type":        "string",
						"description": "Optional doublestar glob filter for matching file paths (e.g. '*.go', 'internal/**/*.go').",
					},
					"case_insensitive": map[string]any{
						"type":        "boolean",
						"description": "Perform case-insensitive matching (default false).",
					},
					"literal": map[string]any{
						"type":        "boolean",
						"description": "Treat pattern as a literal string rather than a regular expression (default false).",
					},
					"max_results": map[string]any{
						"type":        "integer",
						"description": "Maximum number of matching lines to return (default 50, max 200).",
					},
				},
				"required": []string{"pattern"},
			},
		},
	}
}

func (t grepFilesTool) Permission(argsJSON, workDir string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	_ = decodeArgs(argsJSON, &args)
	display := strings.TrimSpace(args.Path)
	if display == "" {
		display = "."
	}
	return searchPermission(args.Path, workDir, fmt.Sprintf("search %s for %q", display, args.Pattern))
}

func (t grepFilesTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		Pattern         string `json:"pattern"`
		Path            string `json:"path"`
		Glob            string `json:"glob"`
		CaseInsensitive bool   `json:"case_insensitive"`
		Literal         bool   `json:"literal"`
		MaxResults      int    `json:"max_results"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	return GrepFiles(ctx, GrepOptions{
		Pattern:         args.Pattern,
		Path:            args.Path,
		WorkDir:         env.WorkDir,
		Glob:            args.Glob,
		CaseInsensitive: args.CaseInsensitive,
		Literal:         args.Literal,
		MaxResults:      args.MaxResults,
	})
}

// GrepOptions configures pure-Go content search across files.
type GrepOptions struct {
	Pattern         string
	Path            string
	WorkDir         string
	Glob            string
	CaseInsensitive bool
	Literal         bool
	MaxResults      int
}

// GrepFiles searches text files under opts.Path (defaulting to opts.WorkDir or ".") for opts.Pattern.
func GrepFiles(ctx context.Context, opts GrepOptions) Outcome {
	if opts.Pattern == "" {
		return Outcome{Content: "pattern must not be empty.", IsError: true}
	}
	re, err := compileSearchPattern(opts.Pattern, opts.Literal, opts.CaseInsensitive)
	if err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid pattern %q: %v", opts.Pattern, err), IsError: true}
	}

	globPattern := normalizeGlobPattern(opts.Glob)
	if globPattern != "" && !doublestar.ValidatePattern(globPattern) {
		return Outcome{Content: fmt.Sprintf("Invalid glob %q.", opts.Glob), IsError: true}
	}

	limit := opts.MaxResults
	if limit <= 0 {
		limit = defaultGrepResults
	}
	if limit > maxSearchResults {
		limit = maxSearchResults
	}

	root := ResolveToolPath(resolveSearchTarget(opts.Path, opts.WorkDir))
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Outcome{Content: fmt.Sprintf("Error: path does not exist: %s", root), IsError: true}
		}
		return Outcome{Content: fmt.Sprintf("Error stating path: %v", err), IsError: true}
	}

	if !info.IsDir() {
		if globPattern != "" && !matchGrepGlob(globPattern, filepath.Base(root)) {
			return Outcome{Content: "No matches found."}
		}
		matches, _, scanErr := grepSingleFile(ctx, root, filepath.Base(root), re, limit)
		if scanErr != nil {
			return Outcome{Content: fmt.Sprintf("Search failed: %v", scanErr), IsError: true}
		}
		return formatGrepMatches(matches, false, limit)
	}

	allowHidden := globTargetsHidden(globPattern)
	var matches []string
	truncated := false
	errStop := errors.New("limit reached")

	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != root && shouldSkipGrepDir(d.Name(), allowHidden) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if globPattern != "" && !matchGrepGlob(globPattern, relSlash) {
			return nil
		}

		remaining := limit - len(matches)
		fileMatches, more, err := grepSingleFile(ctx, p, relSlash, re, remaining)
		if err != nil {
			return nil
		}
		matches = append(matches, fileMatches...)
		if more {
			truncated = true
			return errStop
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return Outcome{Content: fmt.Sprintf("Search interrupted: %v", walkErr), IsError: true}
	}

	return formatGrepMatches(matches, truncated, limit)
}

func compileSearchPattern(pattern string, literal, caseInsensitive bool) (*regexp.Regexp, error) {
	expr := pattern
	if literal {
		expr = regexp.QuoteMeta(pattern)
	}
	if caseInsensitive {
		expr = "(?i)" + expr
	}
	return regexp.Compile(expr)
}

func normalizeGlobPattern(glob string) string {
	g := strings.TrimSpace(filepath.ToSlash(glob))
	return strings.TrimPrefix(g, "./")
}

func globTargetsHidden(glob string) bool {
	return strings.HasPrefix(glob, ".") || strings.Contains(glob, "/.")
}

func shouldSkipGrepDir(name string, allowHidden bool) bool {
	if alwaysSkipDirs[name] {
		return true
	}
	if !allowHidden && strings.HasPrefix(name, ".") && name != "." {
		return true
	}
	return false
}

func matchGrepGlob(pattern, relSlash string) bool {
	if !strings.Contains(pattern, "/") {
		if ok, _ := doublestar.Match(pattern, filepath.Base(relSlash)); ok {
			return true
		}
	}
	ok, _ := doublestar.Match(pattern, relSlash)
	return ok
}

func grepSingleFile(ctx context.Context, fullPath, displayPath string, re *regexp.Regexp, remaining int) ([]string, bool, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		_ = f.Close()
	}()

	var head [binaryCheckBytes]byte
	n, readErr := io.ReadFull(f, head[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, false, readErr
	}
	if n == 0 || bytes.IndexByte(head[:n], 0) >= 0 {
		return nil, false, nil
	}

	reader := bufio.NewReader(io.MultiReader(bytes.NewReader(head[:n]), f))
	var matches []string
	lineNum := 1
	for {
		if ctx.Err() != nil {
			return matches, false, ctx.Err()
		}
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			cleanLine := strings.TrimRight(line, "\r\n")
			if re.MatchString(cleanLine) {
				if len(matches) >= remaining {
					return matches, true, nil
				}
				matches = append(matches, fmt.Sprintf("%s:%d: %s", displayPath, lineNum, clipRunes(cleanLine, maxGrepLineRunes)))
			}
			lineNum++
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return matches, false, err
		}
	}
	return matches, false, nil
}

func clipRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

func formatGrepMatches(matches []string, truncated bool, limit int) Outcome {
	if len(matches) == 0 {
		return Outcome{Content: "No matches found."}
	}
	var b strings.Builder
	b.WriteString(strings.Join(matches, "\n"))
	if truncated {
		fmt.Fprintf(&b, "\n… (results truncated at %d matches)", limit)
	}
	return Outcome{Content: b.String()}
}

type globFilesTool struct{}

func (t globFilesTool) Name() string { return "glob_files" }
func (t globFilesTool) ReadOnly() bool {
	return true
}
func (t globFilesTool) Enabled(caps config.Capabilities, _, _ bool) bool {
	return caps.FileTools()
}

func (t globFilesTool) Schema() llm.ToolDefinition {
	return llm.ToolDefinition{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "glob_files",
			Description: "Discover files matching a doublestar glob pattern, skipping .git, .jj, and node_modules.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Doublestar glob pattern (e.g. '**/*.go', 'internal/**/*.go', '*.md').",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Root directory to search (defaults to working directory).",
					},
					"max_results": map[string]any{
						"type":        "integer",
						"description": "Maximum number of file paths to return (default 200, max 200).",
					},
				},
				"required": []string{"pattern"},
			},
		},
	}
}

func (t globFilesTool) Permission(argsJSON, workDir string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	_ = decodeArgs(argsJSON, &args)
	display := strings.TrimSpace(args.Path)
	if display == "" {
		display = "."
	}
	return searchPermission(args.Path, workDir, fmt.Sprintf("find files matching %q in %s", args.Pattern, display))
}

func (t globFilesTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		MaxResults int    `json:"max_results"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	return GlobFiles(ctx, GlobOptions{
		Pattern:    args.Pattern,
		Path:       args.Path,
		WorkDir:    env.WorkDir,
		MaxResults: args.MaxResults,
	})
}

// GlobOptions configures doublestar file discovery.
type GlobOptions struct {
	Pattern    string
	Path       string
	WorkDir    string
	MaxResults int
}

// GlobFiles returns sorted file paths matching opts.Pattern under opts.Path, capped at 200 results.
func GlobFiles(ctx context.Context, opts GlobOptions) Outcome {
	pattern := normalizeGlobPattern(opts.Pattern)
	if pattern == "" {
		return Outcome{Content: "pattern must not be empty.", IsError: true}
	}
	if !doublestar.ValidatePattern(pattern) {
		return Outcome{Content: fmt.Sprintf("Invalid glob pattern %q.", opts.Pattern), IsError: true}
	}

	limit := opts.MaxResults
	if limit <= 0 || limit > maxSearchResults {
		limit = maxSearchResults
	}

	root := ResolveToolPath(resolveSearchTarget(opts.Path, opts.WorkDir))
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Outcome{Content: fmt.Sprintf("Error: directory does not exist: %s", root), IsError: true}
		}
		return Outcome{Content: fmt.Sprintf("Error stating directory: %v", err), IsError: true}
	}
	if !info.IsDir() {
		return Outcome{Content: fmt.Sprintf("Error: path is not a directory: %s", root), IsError: true}
	}

	var matches []string
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != root && alwaysSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if ok, _ := doublestar.Match(pattern, relSlash); ok {
			matches = append(matches, relSlash)
		}
		return nil
	})
	if walkErr != nil {
		return Outcome{Content: fmt.Sprintf("Glob interrupted: %v", walkErr), IsError: true}
	}

	if len(matches) == 0 {
		return Outcome{Content: "No matching files found."}
	}

	sort.Strings(matches)
	truncated := len(matches) > limit
	if truncated {
		matches = matches[:limit]
	}

	var b strings.Builder
	b.WriteString(strings.Join(matches, "\n"))
	if truncated {
		fmt.Fprintf(&b, "\n… (results truncated at %d files)", limit)
	}
	return Outcome{Content: b.String()}
}

func resolveSearchTarget(rawPath, workDir string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." {
		if strings.TrimSpace(workDir) != "" {
			return workDir
		}
		return "."
	}
	return resolvePathInDir(trimmed, workDir)
}

func searchPermission(rawPath, workDir, summary string) (permissions.Request, permissions.Rule, string) {
	target := resolveSearchTarget(rawPath, workDir)
	resolved := ResolveToolPath(target)
	targetDir := resolved
	if info, err := os.Stat(resolved); err == nil && !info.IsDir() {
		targetDir = filepath.Dir(resolved)
	}
	return permissions.Request{
			Kind:      permissions.ToolRead,
			FilePath:  target,
			TargetDir: targetDir,
		},
		permissions.Rule{
			Tool:     string(permissions.ToolRead),
			Scope:    resolved,
			HasScope: resolved != "",
		},
		summary
}
