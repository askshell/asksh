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
	timeoutSecs := call.TimeoutSecs
	if timeoutSecs <= 0 {
		timeoutSecs = defaultShellTimeoutSecs
	}
	if timeoutSecs > maxShellTimeoutSecs {
		timeoutSecs = maxShellTimeoutSecs
	}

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

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Outcome{Content: fmt.Sprintf("Failed to pipe stdout: %v", err), IsError: true}
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return Outcome{Content: fmt.Sprintf("Failed to pipe stderr: %v", err), IsError: true}
	}

	if err := cmd.Start(); err != nil {
		return Outcome{Content: fmt.Sprintf("Failed to spawn command: %v", err), IsError: true}
	}

	var (
		previewMu sync.Mutex
		preview   = &lineScreen{}
		stdoutBuf tailBuffer
		stderrBuf tailBuffer
		wg        sync.WaitGroup
	)

	readStream := func(r io.Reader, tb *tailBuffer) {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, readErr := r.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				tb.Write(chunk)
				previewMu.Lock()
				preview.Write(chunk)
				previewMu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}

	wg.Add(2)
	go readStream(stdoutPipe, &stdoutBuf)
	go readStream(stderrPipe, &stderrBuf)

	doneCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
	}()

	var (
		interrupted   bool
		interruptNote string
	)
	watchDone := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		select {
		case <-runCtx.Done():
			interrupted = true
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				interruptNote = fmt.Sprintf("[Timed out after %ds]", timeoutSecs)
			} else {
				interruptNote = "[Interrupted by user]"
			}
			killProcessGroup(cmd.Process)
		case <-watchDone:
		}
	}()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

loop:
	for {
		select {
		case <-doneCh:
			break loop
		case <-ticker.C:
			if onPreview != nil {
				previewMu.Lock()
				lines := preview.Tail(maxPreviewLines)
				previewMu.Unlock()
				onPreview(lines)
			}
		}
	}

	waitErr := cmd.Wait()
	close(watchDone)
	<-watchExited
	duration := time.Since(start)

	previewMu.Lock()
	finalLines := preview.Tail(maxPreviewLines)
	previewMu.Unlock()
	if onPreview != nil {
		onPreview(finalLines)
	}

	var exitCode *int
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		exitCode = &code
	}

	stdoutText := cleanOutput(stdoutBuf.Bytes())
	stderrText := cleanOutput(stderrBuf.Bytes())

	if waitErr != nil && exitCode == nil && !interrupted {
		return Outcome{Content: fmt.Sprintf("Failed to wait for command: %v", waitErr), IsError: true}
	}

	var parts []string
	if exitCode != nil {
		parts = append(parts, fmt.Sprintf("Exit code: %d", *exitCode))
	}
	parts = append(parts, fmt.Sprintf("Duration: %dms", duration.Milliseconds()))
	if stdoutText == "" {
		parts = append(parts, "stdout: (empty)")
	} else {
		parts = append(parts, "stdout:\n"+stdoutText)
	}
	if stderrText == "" {
		parts = append(parts, "stderr: (empty)")
	} else {
		parts = append(parts, "stderr:\n"+stderrText)
	}
	if interrupted && interruptNote != "" {
		parts = append(parts, interruptNote)
	}

	isErr := interrupted || (exitCode != nil && *exitCode != 0)
	return Outcome{
		Content:      strings.Join(parts, "\n\n"),
		IsError:      isErr,
		ShellPreview: finalLines,
		ExitCode:     exitCode,
		Interrupted:  interruptNote,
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
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	limit := 2 * maxStructuredOutputSize
	if len(t.buf) > 2*limit {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-limit:]...)
	}
}

func (t *tailBuffer) Bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.buf...)
}

func cleanOutput(raw []byte) string {
	stripped := ansiEscRe.ReplaceAllString(string(raw), "")
	stripped = strings.ReplaceAll(stripped, "\r\n", "\n")
	if len(stripped) > maxStructuredOutputSize {
		stripped = stripped[len(stripped)-maxStructuredOutputSize:]
	}
	return strings.TrimRight(stripped, "\n")
}

// lineScreen maintains a \r-aware line buffer for live command output preview.
type lineScreen struct {
	lines   []string
	current bytes.Buffer
}

func (s *lineScreen) Write(p []byte) {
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
}

func (s *lineScreen) Tail(n int) []string {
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
