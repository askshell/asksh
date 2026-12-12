// Package target abstracts command and file execution across local, SSH, Docker, and Kubernetes targets.
package target

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/rselbach/asksh/internal/tools"
)

const (
	defaultFileReadLines = 100
	maxFileReadLines     = 1000
	maxFileReadBytes     = 100_000
	maxWritePreviewLines = 12

	markerMissing    = "__ASKSH_MISSING__"
	markerUnreadable = "__ASKSH_UNREADABLE__"
	markerDir        = "__ASKSH_DIR__\n"
	markerFile       = "__ASKSH_FILE__\n"
	markerIsDir      = "__ASKSH_IS_DIR__"
	markerExists     = "__ASKSH_EXISTS__"
	markerCreated    = "__ASKSH_CREATED__"
	markerOverwrote  = "__ASKSH_OVERWROTE__"
)

// Kind identifies the transport backend for a Target.
type Kind string

const (
	// KindLocal executes tools directly on the local host.
	KindLocal Kind = "local"
	// KindSSH executes tools on a remote host over SSH.
	KindSSH Kind = "ssh"
	// KindDocker executes tools inside a Docker container.
	KindDocker Kind = "docker"
	// KindK8s executes tools inside a Kubernetes pod container.
	KindK8s Kind = "k8s"
)

// Target defines a uniform execution surface for shell commands and file operations.
type Target interface {
	URI() string
	Kind() Kind
	Env() string
	IsLocal() bool
	Exec(ctx context.Context, call tools.ShellCall, onPreview func([]string)) tools.Outcome
	ReadFile(ctx context.Context, path string, offset, limit int) tools.Outcome
	WriteFile(ctx context.Context, path, content string, overwrite bool) tools.Outcome
}

// CmdRunner executes a local CLI command (such as ssh, docker, or kubectl) with optional stdin.
type CmdRunner func(ctx context.Context, bin string, args []string, stdin string) (stdout, stderr string, exitCode int, err error)

func defaultCmdRunner(ctx context.Context, bin string, args []string, stdin string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	if err == nil {
		return stdoutBuf.String(), stderrBuf.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdoutBuf.String(), stderrBuf.String(), exitErr.ExitCode(), nil
	}
	return stdoutBuf.String(), stderrBuf.String(), 0, err
}

func resolveRunner(runner CmdRunner) CmdRunner {
	if runner != nil {
		return runner
	}
	return defaultCmdRunner
}

// ParseTarget parses a target URI into a concrete Target implementation.
//
// Supported forms:
//   - "" or "local" or "local?env=<env>"
//   - "ssh://[user@]host[:port][?env=<env>]"
//   - "docker://<container>[?env=<env>]"
//   - "k8s://<namespace>/<pod>[/<container>][?env=<env>]"
func ParseTarget(uri string) (Target, error) {
	trimmed := strings.TrimSpace(uri)
	if trimmed == "" || trimmed == string(KindLocal) {
		return NewLocalTarget(""), nil
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid target URI %q: %w", uri, err)
	}

	env, err := parseTargetEnv(u)
	if err != nil {
		return nil, fmt.Errorf("invalid target URI %q: %w", uri, err)
	}

	if u.Scheme == "" && u.Host == "" && u.Path == string(KindLocal) {
		return NewLocalTarget(env), nil
	}

	switch Kind(u.Scheme) {
	case KindSSH:
		return parseSSHTarget(u, env)
	case KindDocker:
		return parseDockerTarget(u, env)
	case KindK8s:
		return parseK8sTarget(u, env)
	default:
		return nil, fmt.Errorf("unsupported target URI %q", uri)
	}
}

func parseTargetEnv(u *url.URL) (string, error) {
	if u.RawQuery == "" {
		return "", nil
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", fmt.Errorf("malformed query: %w", err)
	}
	for key, vals := range q {
		if key != "env" {
			return "", fmt.Errorf("unsupported query parameter %q", key)
		}
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			return "", errors.New("env query parameter must be non-empty")
		}
	}
	return strings.TrimSpace(q.Get("env")), nil
}

func appendEnvQuery(base, env string) string {
	if env == "" {
		return base
	}
	return base + "?env=" + url.QueryEscape(env)
}

// LocalTarget executes commands and file operations directly on the local host.
type LocalTarget struct {
	EnvName   string
	Tracker   *tools.FileReadTracker
	Snapshots *tools.SnapshotStore
}

// NewLocalTarget constructs a LocalTarget with an initialized file read tracker.
func NewLocalTarget(env string) *LocalTarget {
	return &LocalTarget{
		EnvName: env,
		Tracker: tools.NewFileReadTracker(),
	}
}

// URI returns the canonical target URI.
func (t *LocalTarget) URI() string {
	return appendEnvQuery(string(KindLocal), t.Env())
}

// Kind returns KindLocal.
func (t *LocalTarget) Kind() Kind {
	return KindLocal
}

// Env returns the environment tag associated with the target.
func (t *LocalTarget) Env() string {
	if t == nil {
		return ""
	}
	return t.EnvName
}

// IsLocal reports that LocalTarget executes on the local host.
func (t *LocalTarget) IsLocal() bool {
	return true
}

// Exec runs call locally via tools.ExecuteShellStreaming.
func (t *LocalTarget) Exec(ctx context.Context, call tools.ShellCall, onPreview func([]string)) tools.Outcome {
	return tools.ExecuteShellStreaming(ctx, call, onPreview)
}

// ReadFile reads a local file or directory listing via tools.ReadFile.
func (t *LocalTarget) ReadFile(_ context.Context, path string, offset, limit int) tools.Outcome {
	var tracker *tools.FileReadTracker
	if t != nil {
		tracker = t.Tracker
	}
	return tools.ReadFile(path, offset, limit, tracker)
}

// WriteFile writes a local file via tools.WriteFile.
func (t *LocalTarget) WriteFile(_ context.Context, path, content string, overwrite bool) tools.Outcome {
	var tracker *tools.FileReadTracker
	var snapshots *tools.SnapshotStore
	if t != nil {
		tracker = t.Tracker
		snapshots = t.Snapshots
	}
	return tools.WriteFile(path, content, overwrite, tracker, snapshots)
}

type remoteArgsFn func(script string, needsStdin bool) (bin string, args []string)

func remoteExec(
	ctx context.Context,
	runner CmdRunner,
	buildArgs remoteArgsFn,
	call tools.ShellCall,
	onPreview func([]string),
) tools.Outcome {
	timeoutSecs := call.TimeoutSeconds()
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSecs)*time.Second)
	defer cancel()

	script := buildRemoteExecScript(call)
	bin, args := buildArgs(script, false)

	start := time.Now()
	stdout, stderr, exitCode, err := resolveRunner(runner)(runCtx, bin, args, "")
	duration := time.Since(start)

	interruptNote := ""
	if runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			interruptNote = fmt.Sprintf("[Timed out after %ds]", timeoutSecs)
		} else {
			interruptNote = "[Interrupted by user]"
		}
	}

	code := &exitCode
	if interruptNote != "" && exitCode == 0 {
		code = nil
	}
	out := tools.ShellOutcome(stdout, stderr, code, duration, interruptNote, nil)
	if onPreview != nil {
		onPreview(out.ShellPreview)
	}
	if err != nil && interruptNote == "" {
		msg := fmt.Sprintf("Failed to execute remote command: %v", err)
		if out.Stderr != "" {
			msg += "\n\nstderr:\n" + out.Stderr
		}
		return tools.Outcome{Content: msg, IsError: true}
	}

	return out
}

func buildRemoteExecScript(call tools.ShellCall) string {
	cmd := call.Command
	if shell := strings.TrimSpace(call.Shell); shell != "" {
		cmd = shellQuote(shell) + " -c " + shellQuote(call.Command)
	}
	if dir := strings.TrimSpace(call.Dir); dir != "" {
		return "cd " + shellQuote(dir) + " || exit $?\n" + cmd
	}
	return cmd
}

func remoteReadFile(
	ctx context.Context,
	runner CmdRunner,
	buildArgs remoteArgsFn,
	path string,
	offset, limit int,
) tools.Outcome {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" || strings.ContainsRune(cleanPath, '\x00') {
		return tools.Outcome{Content: "Error: invalid file path", IsError: true}
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = defaultFileReadLines
	}
	if limit > maxFileReadLines {
		limit = maxFileReadLines
	}

	startLine := offset + 1
	script := fmt.Sprintf(
		"p=%s\nif [ ! -e \"$p\" ]; then\n  printf '%s'\n  exit 0\nfi\nif [ -d \"$p\" ]; then\n  printf '%s\\n'\n  ls -1Ap -- \"$p\" 2>/dev/null || ls -1p -- \"$p\"\n  exit $?\nfi\nif [ ! -r \"$p\" ]; then\n  printf '%s'\n  exit 0\nfi\nprintf '%s\\n'\ntail -n +%d < \"$p\" | head -n %d",
		shellQuote(cleanPath),
		markerMissing,
		strings.TrimSuffix(markerDir, "\n"),
		markerUnreadable,
		strings.TrimSuffix(markerFile, "\n"),
		startLine,
		limit,
	)

	bin, args := buildArgs(script, false)
	stdout, stderr, exitCode, err := resolveRunner(runner)(ctx, bin, args, "")
	if err != nil {
		return tools.Outcome{Content: fmt.Sprintf("Error reading remote file %s: %v", cleanPath, err), IsError: true}
	}
	if exitCode != 0 {
		errText := strings.TrimSpace(tools.CleanOutput(stderr))
		if errText == "" {
			errText = fmt.Sprintf("exit code %d", exitCode)
		}
		return tools.Outcome{Content: fmt.Sprintf("Error reading remote file %s: %s", cleanPath, errText), IsError: true}
	}

	switch {
	case stdout == markerMissing:
		return tools.Outcome{Content: fmt.Sprintf("Error: file does not exist: %s", cleanPath), IsError: true}
	case stdout == markerUnreadable:
		return tools.Outcome{Content: fmt.Sprintf("Error reading file %s: permission denied", cleanPath), IsError: true}
	case strings.HasPrefix(stdout, markerDir):
		listing := strings.TrimSuffix(strings.TrimPrefix(stdout, markerDir), "\n")
		if listing == "" {
			return tools.Outcome{Content: "Directory contents:\n"}
		}
		return tools.Outcome{Content: "Directory contents:\n" + listing}
	}

	body := strings.TrimPrefix(stdout, markerFile)
	if len(body) == 0 {
		return tools.Outcome{Content: ""}
	}

	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(lines) > limit {
		lines = lines[:limit]
	}
	lastLineNo := offset + len(lines)
	width := len(strconv.Itoa(max(lastLineNo, 1)))

	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%*d\t%s", width, offset+i+1, line)
	}
	out := b.String()
	if len(out) > maxFileReadBytes {
		return tools.Outcome{
			Content: fmt.Sprintf(
				"Error: file is too large to read (%d bytes in %d lines); use read_file with offset and a smaller limit",
				len(out),
				len(lines),
			),
			IsError: true,
		}
	}
	return tools.Outcome{Content: out}
}

func remoteWriteFile(
	ctx context.Context,
	runner CmdRunner,
	buildArgs remoteArgsFn,
	path, content string,
	overwrite bool,
) tools.Outcome {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" || strings.ContainsRune(cleanPath, '\x00') {
		return tools.Outcome{Content: "Error: invalid file path", IsError: true}
	}

	overwriteFlag := "0"
	if overwrite {
		overwriteFlag = "1"
	}
	script := fmt.Sprintf(
		"p=%s\nif [ -d \"$p\" ]; then\n  printf '%s'\n  exit 0\nfi\nif [ -e \"$p\" ]; then\n  existed=1\n  if [ %q != \"1\" ]; then\n    printf '%s'\n    exit 0\n  fi\nelse\n  existed=0\nfi\ndir=$(dirname -- \"$p\")\nmkdir -p -- \"$dir\" || exit 1\ntmp=\"${dir}/.asksh-write-$$.tmp\"\nif cat > \"$tmp\" && mv -f -- \"$tmp\" \"$p\"; then\n  if [ \"$existed\" = \"1\" ]; then\n    printf '%s'\n  else\n    printf '%s'\n  fi\nelse\n  rm -f -- \"$tmp\"\n  exit 1\nfi",
		shellQuote(cleanPath),
		markerIsDir,
		overwriteFlag,
		markerExists,
		markerOverwrote,
		markerCreated,
	)

	bin, args := buildArgs(script, true)
	stdout, stderr, exitCode, err := resolveRunner(runner)(ctx, bin, args, content)
	if err != nil {
		return tools.Outcome{Content: fmt.Sprintf("Error writing remote file %s: %v", cleanPath, err), IsError: true}
	}
	if exitCode != 0 {
		errText := strings.TrimSpace(tools.CleanOutput(stderr))
		if errText == "" {
			errText = fmt.Sprintf("exit code %d", exitCode)
		}
		return tools.Outcome{Content: fmt.Sprintf("Error writing remote file %s: %s", cleanPath, errText), IsError: true}
	}

	switch stdout {
	case markerIsDir:
		return tools.Outcome{Content: fmt.Sprintf("Error: path is a directory, not a file: %s", cleanPath), IsError: true}
	case markerExists:
		return tools.Outcome{
			Content: fmt.Sprintf("File already exists: %s. Set overwrite to true to replace it, or use edit_file.", cleanPath),
			IsError: true,
		}
	}

	verb := "Created"
	if stdout == markerOverwrote {
		verb = "Overwrote"
	}
	lines := splitLinesForPreview(content)
	totalLines := len(lines)
	previewLines := lines
	if len(previewLines) > maxWritePreviewLines {
		previewLines = previewLines[:maxWritePreviewLines]
	}
	return tools.Outcome{
		Content: fmt.Sprintf("%s %s (%d lines).", verb, cleanPath, totalLines),
		WritePreview: &tools.WritePreview{
			Lines:      previewLines,
			TotalLines: totalLines,
		},
	}
}

func splitLinesForPreview(content string) []string {
	if content == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(content, "\n")
	return strings.Split(trimmed, "\n")
}
