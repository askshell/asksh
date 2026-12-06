package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
)

const (
	commandHelpTimeout   = 5 * time.Second
	maxCommandHelpBytes  = 16 * 1024
	maxCommandRawBytes   = 64 * 1024
	maxCommandHelpTokens = 8
)

const commandHelpTruncNotice = "\n… [output truncated at 16KB]"

// ToolCommandHelp is the permission ToolKind for command_help invocations.
const ToolCommandHelp = permissions.ToolKind("CommandHelp")

type commandHelpTool struct{}

func (t commandHelpTool) Name() string { return "command_help" }
func (t commandHelpTool) ReadOnly() bool {
	return true
}
func (t commandHelpTool) Enabled(_ config.Capabilities, _, _ bool) bool {
	return true
}

func (t commandHelpTool) Schema() llm.ToolDefinition {
	return llm.ToolDefinition{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "command_help",
			Description: "Inspect local documentation for a command or subcommand via --help or man without invoking a shell.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "Command and optional subcommand tokens (e.g. 'git commit', 'ls', 'go test'). No flags or shell metacharacters.",
					},
					"mode": map[string]any{
						"type":        "string",
						"enum":        []string{"auto", "help", "man"},
						"description": "Documentation source: 'auto' (try --help then man), 'help' (--help only), or 'man' (man page only).",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

func (t commandHelpTool) Permission(argsJSON, _ string) (permissions.Request, permissions.Rule, string) {
	var args struct {
		Command string `json:"command"`
	}
	_ = decodeArgs(argsJSON, &args)
	cmd := strings.Join(strings.Fields(args.Command), " ")
	return permissions.Request{
			Kind:            ToolCommandHelp,
			CommandHelpName: cmd,
			Command:         cmd,
		},
		permissions.Rule{
			Tool:     string(ToolCommandHelp),
			Scope:    cmd,
			HasScope: cmd != "",
		},
		fmt.Sprintf("read help for `%s`", cmd)
}

func (t commandHelpTool) Execute(ctx context.Context, argsJSON string, env ExecEnv) Outcome {
	var args struct {
		Command string `json:"command"`
		Mode    string `json:"mode"`
	}
	if err := decodeArgs(argsJSON, &args); err != nil {
		return Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
	}
	return CommandHelp(ctx, args.Command, args.Mode, env.WorkDir)
}

// CommandHelp retrieves --help or man documentation for command without invoking a shell.
func CommandHelp(ctx context.Context, command, mode, workDir string) Outcome {
	tokens, err := parseCommandHelpTokens(command)
	if err != nil {
		return Outcome{Content: err.Error(), IsError: true}
	}

	resolvedMode := strings.ToLower(strings.TrimSpace(mode))
	if resolvedMode == "" {
		resolvedMode = "auto"
	}
	switch resolvedMode {
	case "auto", "help", "man":
	default:
		return Outcome{
			Content: fmt.Sprintf("Invalid mode %q: must be auto, help, or man.", mode),
			IsError: true,
		}
	}

	switch resolvedMode {
	case "help":
		out, runErr := runHelpFlag(ctx, tokens, workDir)
		if runErr != nil {
			return formatCommandHelpError(strings.Join(tokens, " "), out, runErr)
		}
		return Outcome{Content: boundCommandHelpOutput(out)}

	case "man":
		out, runErr := runManPage(ctx, tokens, workDir)
		if runErr != nil {
			return formatCommandHelpError(strings.Join(tokens, " "), out, runErr)
		}
		return Outcome{Content: boundCommandHelpOutput(out)}

	default: // "auto"
		helpOut, helpErr := runHelpFlag(ctx, tokens, workDir)
		if helpErr == nil && strings.TrimSpace(helpOut) != "" {
			return Outcome{Content: boundCommandHelpOutput(helpOut)}
		}

		manOut, manErr := runManPage(ctx, tokens, workDir)
		if manErr == nil && strings.TrimSpace(manOut) != "" {
			return Outcome{Content: boundCommandHelpOutput(manOut)}
		}

		// Some tools (e.g., `go --help`) exit non-zero while printing full help text.
		if strings.TrimSpace(helpOut) != "" && !looksLikeUnknownOption(helpOut) {
			return Outcome{Content: boundCommandHelpOutput(helpOut)}
		}
		if helpErr != nil {
			return formatCommandHelpError(strings.Join(tokens, " "), helpOut, helpErr)
		}
		return formatCommandHelpError(strings.Join(tokens, " "), manOut, manErr)
	}
}

func parseCommandHelpTokens(raw string) ([]string, error) {
	if strings.ContainsAny(raw, "\n\r\x00;&|$`(){}<>*?[]!~#'\"\\") {
		return nil, errors.New("command contains disallowed shell metacharacters or control characters")
	}

	tokens := strings.Fields(raw)
	if len(tokens) == 0 {
		return nil, errors.New("command must not be empty")
	}
	if len(tokens) > maxCommandHelpTokens {
		return nil, fmt.Errorf("command has too many tokens (max %d)", maxCommandHelpTokens)
	}

	for i, tok := range tokens {
		if strings.HasPrefix(tok, "-") {
			return nil, fmt.Errorf("command token %q must not start with '-'", tok)
		}
		for _, r := range tok {
			if !isValidCommandTokenRune(r, i == 0) {
				return nil, fmt.Errorf("command token %q contains disallowed character %q", tok, r)
			}
		}
	}
	return tokens, nil
}

func isValidCommandTokenRune(r rune, allowSlash bool) bool {
	switch {
	case r >= 'a' && r <= 'z':
		return true
	case r >= 'A' && r <= 'Z':
		return true
	case r >= '0' && r <= '9':
		return true
	case r == '.' || r == '_' || r == '-' || r == '+':
		return true
	case allowSlash && r == '/':
		return true
	default:
		return false
	}
}

func runHelpFlag(ctx context.Context, tokens []string, workDir string) (string, error) {
	args := make([]string, 0, len(tokens))
	args = append(args, tokens[1:]...)
	args = append(args, "--help")
	return execBoundedCommand(ctx, tokens[0], args, workDir, nil)
}

func runManPage(ctx context.Context, tokens []string, workDir string) (string, error) {
	page := strings.Join(tokens, "-")
	extraEnv := []string{
		"MANWIDTH=80",
		"COLUMNS=80",
		"MANPAGER=cat",
		"PAGER=cat",
	}
	out, err := execBoundedCommand(ctx, "man", []string{page}, workDir, extraEnv)
	cleaned := stripOverstrikes(out)
	if err == nil && strings.Contains(strings.ToLower(cleaned), "no manual entry") {
		return cleaned, errors.New("no manual entry")
	}
	return cleaned, err
}

func execBoundedCommand(ctx context.Context, bin string, args []string, workDir string, extraEnv []string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, commandHelpTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, args...)
	if strings.TrimSpace(workDir) != "" {
		cmd.Dir = ResolveToolPath(workDir)
	}
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	cmd.WaitDelay = 500 * time.Millisecond

	var buf cappedBuffer
	buf.limit = maxCommandRawBytes
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	err := cmd.Run()
	raw := buf.String()
	cleaned := ansiEscRe.ReplaceAllString(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	cleaned = strings.TrimRight(cleaned, "\n")

	if runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return cleaned, fmt.Errorf("timed out after %s", commandHelpTimeout)
		}
		return cleaned, runCtx.Err()
	}
	return cleaned, err
}

type cappedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		chunk := p
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		b.buf.Write(chunk)
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// stripOverstrikes removes nroff/man backspace overstrike sequences (e.g. "N\bN", "_\bw", "c\b_").
func stripOverstrikes(s string) string {
	out := make([]rune, 0, len(s))
	var popped rune
	backspaced := false

	for _, r := range s {
		if r == '\b' {
			if len(out) > 0 {
				popped = out[len(out)-1]
				out = out[:len(out)-1]
				backspaced = true
			} else {
				popped = 0
				backspaced = false
			}
			continue
		}
		if backspaced && r == '_' && popped != 0 && popped != '_' {
			out = append(out, popped)
			backspaced = false
			popped = 0
			continue
		}
		backspaced = false
		popped = 0
		out = append(out, r)
	}
	return string(out)
}

func looksLikeUnknownOption(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "unrecognized option") ||
		strings.Contains(lower, "illegal option") ||
		strings.Contains(lower, "unknown option") ||
		strings.Contains(lower, "invalid option")
}

func boundCommandHelpOutput(out string) string {
	if len(out) <= maxCommandHelpBytes {
		return out
	}
	maxBody := maxCommandHelpBytes - len(commandHelpTruncNotice)
	if maxBody < 0 {
		maxBody = 0
	}
	cut := maxBody
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut] + commandHelpTruncNotice
}

func formatCommandHelpError(cmd, out string, err error) Outcome {
	if strings.TrimSpace(out) != "" {
		msg := boundCommandHelpOutput(out)
		if err != nil {
			return Outcome{Content: fmt.Sprintf("Failed to get help for %q (%v):\n%s", cmd, err, msg), IsError: true}
		}
		return Outcome{Content: msg, IsError: true}
	}
	if err != nil {
		return Outcome{Content: fmt.Sprintf("Failed to get help for %q: %v", cmd, err), IsError: true}
	}
	return Outcome{Content: fmt.Sprintf("No help output available for %q.", cmd), IsError: true}
}
