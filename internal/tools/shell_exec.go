package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	defaultShellTimeoutSecs = 30
	maxShellTimeoutSecs     = 600
	maxPreviewLines         = 10
	maxStructuredOutputSize = 2_000_000
)

var ansiEscRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// ShellCall specifies a command execution request.
type ShellCall struct {
	Command     string
	Dir         string
	Shell       string
	TimeoutSecs int
}

// ExecuteShellStreaming runs a shell command in its own process group, streaming preview lines at 50ms intervals.
func ExecuteShellStreaming(ctx context.Context, call ShellCall, onPreview func([]string)) Outcome {
	if err := ctx.Err(); err != nil {
		return Outcome{Content: err.Error(), IsError: true}
	}
	timeoutSecs := call.TimeoutSeconds()
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSecs)*time.Second)
	defer cancel()

	start := time.Now()
	bin, args := shellCmdArgs(call.Shell, call.Command)
	cmd := exec.Command(bin, args...)
	if call.Dir != "" {
		cmd.Dir = ResolveToolPath(call.Dir)
	}
	cmd.Stdin = nil
	setProcessGroup(cmd)

	// os/exec drains both writers before Wait returns. Only the live preview
	// is shared between the two streams.
	var stdout, stderr tailBuffer
	var preview lineScreen
	cmd.Stdout = io.MultiWriter(&stdout, &preview)
	cmd.Stderr = io.MultiWriter(&stderr, &preview)
	if err := cmd.Start(); err != nil {
		return Outcome{Content: fmt.Sprintf("Failed to spawn command: %v", err), IsError: true}
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var tick <-chan time.Time
	if onPreview != nil {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		tick = ticker.C
	}

	var waitErr error
	var interruptNote string
loop:
	for {
		select {
		case waitErr = <-done:
			break loop
		case <-runCtx.Done():
			interruptNote = "[Interrupted by user]"
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				interruptNote = fmt.Sprintf("[Timed out after %ds]", timeoutSecs)
			}
			killProcessGroup(cmd.Process)
			waitErr = <-done
			break loop
		case <-tick:
			onPreview(preview.Tail(maxPreviewLines))
		}
	}
	duration := time.Since(start)
	finalLines := preview.Tail(maxPreviewLines)
	if onPreview != nil {
		onPreview(finalLines)
	}

	var exitCode *int
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		exitCode = &code
	}

	if waitErr != nil && exitCode == nil && interruptNote == "" {
		return Outcome{Content: fmt.Sprintf("Failed to wait for command: %v", waitErr), IsError: true}
	}

	return ShellOutcome(string(stdout.buf), string(stderr.buf), exitCode, duration, interruptNote, finalLines)
}

// TimeoutSeconds applies the default and upper bound for all targets.
func (call ShellCall) TimeoutSeconds() int {
	if call.TimeoutSecs <= 0 {
		return defaultShellTimeoutSecs
	}
	return min(call.TimeoutSecs, maxShellTimeoutSecs)
}

// ShellOutcome keeps the two output streams separate from their display labels.
// Remote targets provide the finished streams instead of live preview lines.
func ShellOutcome(stdout, stderr string, exitCode *int, duration time.Duration, interrupted string, preview []string) Outcome {
	stdout, stderr = CleanOutput(stdout), CleanOutput(stderr)
	if preview == nil {
		var screen lineScreen
		for _, text := range []string{stdout, stderr} {
			if text != "" {
				_, _ = screen.Write([]byte(text + "\n"))
			}
		}
		preview = screen.Tail(maxPreviewLines)
	}
	var parts []string
	if exitCode != nil {
		parts = append(parts, fmt.Sprintf("Exit code: %d", *exitCode))
	}
	parts = append(parts, fmt.Sprintf("Duration: %dms", duration.Milliseconds()))
	section := func(name, text string) string {
		if text == "" {
			return name + ": (empty)"
		}
		return name + ":\n" + text
	}
	parts = append(parts, section("stdout", stdout), section("stderr", stderr))
	if interrupted != "" {
		parts = append(parts, interrupted)
	}
	return Outcome{
		Content:      strings.Join(parts, "\n\n"),
		Stdout:       stdout,
		Stderr:       stderr,
		ShellPreview: preview,
		ExitCode:     exitCode,
		Interrupted:  interrupted,
		IsError:      interrupted != "" || (exitCode != nil && *exitCode != 0),
	}
}

func shellCmdArgs(shell, command string) (string, []string) {
	shell = strings.TrimSpace(shell)
	if shell == "" {
		if runtime.GOOS == "windows" {
			return "cmd", []string{"/C", command}
		}
		return "sh", []string{"-c", command}
	}
	base := strings.ToLower(filepath.Base(shell))
	if base == "cmd" || base == "cmd.exe" {
		return shell, []string{"/C", command}
	}
	return shell, []string{"-c", command}
}

// tailBuffer keeps up to 2 * maxStructuredOutputSize bytes from the end.
type tailBuffer struct {
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	limit := 2 * maxStructuredOutputSize
	if len(t.buf) > 2*limit {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-limit:]...)
	}
	return len(p), nil
}

// CleanOutput normalizes terminal output and keeps only the bounded tail.
func CleanOutput(raw string) string {
	stripped := ansiEscRe.ReplaceAllString(raw, "")
	stripped = strings.ReplaceAll(stripped, "\r\n", "\n")
	if len(stripped) > maxStructuredOutputSize {
		stripped = stripped[len(stripped)-maxStructuredOutputSize:]
	}
	return strings.TrimRight(stripped, "\n")
}

// lineScreen maintains a \r-aware line buffer for live command output preview.
type lineScreen struct {
	mu      sync.Mutex
	lines   []string
	current bytes.Buffer
}

func (s *lineScreen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clean := ansiEscRe.ReplaceAll(p, nil)
	for _, b := range clean {
		switch b {
		case '\r':
			s.current.Reset()
		case '\n':
			s.lines = append(s.lines, strings.TrimRight(s.current.String(), " \t"))
			s.current.Reset()
			if len(s.lines) > 200 {
				s.lines = append([]string(nil), s.lines[len(s.lines)-100:]...)
			}
		default:
			s.current.WriteByte(b)
		}
	}
	return len(p), nil
}

func (s *lineScreen) Tail(n int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]string(nil), s.lines...)
	if s.current.Len() > 0 {
		out = append(out, strings.TrimRight(s.current.String(), " \t"))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}
