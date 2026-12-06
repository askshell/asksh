// Package sandbox implements ephemeral dry-run command execution with OS-level
// write and network confinement when available and graceful tempdir fallback.
package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultTimeout      = 15 * time.Second
	defaultMaxCopyFiles = 500
	defaultMaxCopyBytes = int64(10 * 1024 * 1024)
	maxOutputBytes      = 512 * 1024
	commandWaitDelay    = 250 * time.Millisecond

	sandboxKindSeatbelt = "seatbelt"
	sandboxKindBwrap    = "bwrap"
	sandboxKindTempdir  = "tempdir"
)

// DryRunResult captures the outcome and filesystem mutations of a dry-run execution.
type DryRunResult struct {
	Command       string
	SandboxKind   string
	Degraded      bool
	Note          string
	ExitCode      int
	Stdout        string
	Stderr        string
	ModifiedFiles []string
	Duration      time.Duration
}

// Options configures an ephemeral dry-run execution.
type Options struct {
	WorkingDir   string
	UserShell    string
	Timeout      time.Duration
	DisableOSBox bool
	MaxCopyFiles int
	MaxCopyBytes int64
}

type runtimeEnv struct {
	goos     string
	lookPath func(string) (string, error)
	stat     func(string) (os.FileInfo, error)
	glob     func(string) ([]string, error)
	runCmd   func(ctx context.Context, dir, bin string, args []string) (cmdOutcome, error)
}

type cmdOutcome struct {
	exitCode int
	stdout   string
	stderr   string
	duration time.Duration
}

func defaultRuntimeEnv() runtimeEnv {
	return runtimeEnv{
		goos:     runtime.GOOS,
		lookPath: exec.LookPath,
		stat:     os.Stat,
		glob:     filepath.Glob,
		runCmd:   runProcess,
	}
}

// RunDryRun executes command inside an ephemeral dry-run sandbox copied from workingDir.
func RunDryRun(ctx context.Context, command, workingDir, userShell string) (DryRunResult, error) {
	return RunDryRunWithOptions(ctx, command, Options{
		WorkingDir: workingDir,
		UserShell:  userShell,
	})
}

// RunDryRunWithOptions executes command inside an ephemeral dry-run sandbox using opts.
func RunDryRunWithOptions(ctx context.Context, command string, opts Options) (DryRunResult, error) {
	return runDryRunWithEnv(ctx, command, opts, defaultRuntimeEnv())
}

func runDryRunWithEnv(ctx context.Context, command string, opts Options, env runtimeEnv) (DryRunResult, error) {
	if strings.TrimSpace(command) == "" {
		return DryRunResult{}, errors.New("dry-run command must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opts = opts.withDefaults()

	rawTmpDir, err := os.MkdirTemp("", "asksh-dryrun-*")
	if err != nil {
		return DryRunResult{}, fmt.Errorf("create dry-run temp dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(rawTmpDir)
	}()

	tmpDir, err := filepath.EvalSymlinks(rawTmpDir)
	if err != nil {
		tmpDir = rawTmpDir
	}

	preDigests, copyNote, err := copyProjectFiles(opts.WorkingDir, tmpDir, opts.MaxCopyFiles, opts.MaxCopyBytes)
	if err != nil {
		return DryRunResult{}, err
	}

	kind, binPath, note := selectBackend(env, opts.DisableOSBox)
	note = joinNotes(note, copyNote)
	degraded := kind == sandboxKindTempdir

	shellBin, shellArgs := shellCmdArgs(opts.UserShell, command)
	execBin, execArgs := buildCommandArgs(kind, binPath, tmpDir, shellBin, shellArgs, env)

	runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	outcome, runErr := env.runCmd(runCtx, tmpDir, execBin, execArgs)

	// Nested sandbox environments (for example sandbox_apply EPERM on macOS) prevent OS
	// confinement from starting; retry directly inside the isolated temp directory.
	if kind != sandboxKindTempdir && runCtx.Err() == nil && shouldFallbackToTempdir(kind, outcome, runErr) {
		fallbackNote := fmt.Sprintf("%s sandbox unavailable (%s); fell back to isolated temp directory", kind, fallbackReason(outcome, runErr))
		kind = sandboxKindTempdir
		degraded = true
		note = joinNotes(fallbackNote, copyNote)
		outcome, runErr = env.runCmd(runCtx, tmpDir, shellBin, shellArgs)
	}

	modified, diffErr := computeModifiedFiles(tmpDir, preDigests)

	res := DryRunResult{
		Command:       command,
		SandboxKind:   kind,
		Degraded:      degraded,
		Note:          note,
		ExitCode:      outcome.exitCode,
		Stdout:        outcome.stdout,
		Stderr:        outcome.stderr,
		ModifiedFiles: modified,
		Duration:      outcome.duration,
	}

	if runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.Note = joinNotes(res.Note, fmt.Sprintf("timed out after %s", opts.Timeout))
			return res, fmt.Errorf("dry-run timed out after %s: %w", opts.Timeout, runCtx.Err())
		}
		res.Note = joinNotes(res.Note, "interrupted")
		return res, fmt.Errorf("dry-run cancelled: %w", runCtx.Err())
	}
	if runErr != nil {
		return res, runErr
	}
	if diffErr != nil {
		return res, fmt.Errorf("compute modified files: %w", diffErr)
	}
	return res, nil
}

func (o Options) withDefaults() Options {
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	if o.MaxCopyFiles <= 0 {
		o.MaxCopyFiles = defaultMaxCopyFiles
	}
	if o.MaxCopyBytes <= 0 {
		o.MaxCopyBytes = defaultMaxCopyBytes
	}
	return o
}

func copyProjectFiles(workingDir, dstRoot string, maxFiles int, maxBytes int64) (map[string][32]byte, string, error) {
	preDigests := make(map[string][32]byte)
	if strings.TrimSpace(workingDir) == "" {
		return preDigests, "", nil
	}

	srcInfo, err := os.Stat(workingDir)
	if err != nil {
		return nil, "", fmt.Errorf("stat working dir %q: %w", workingDir, err)
	}
	if !srcInfo.IsDir() {
		return nil, "", fmt.Errorf("working dir %q is not a directory", workingDir)
	}

	var (
		copiedFiles int
		copiedBytes int64
		skippedCap  bool
	)

	err = filepath.WalkDir(workingDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(workingDir, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}

		// Skip symlinks and non-regular directories/entries up front.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		if d.IsDir() {
			switch d.Name() {
			case ".git", ".jj", "node_modules":
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dstRoot, rel), 0o755)
		}

		info, infoErr := d.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		if copiedFiles >= maxFiles {
			skippedCap = true
			return filepath.SkipAll
		}
		size := info.Size()
		if size > maxBytes || copiedBytes+size > maxBytes {
			skippedCap = true
			return nil
		}

		dstPath := filepath.Join(dstRoot, rel)
		digest, written, copyErr := copyRegularFile(path, dstPath, info.Mode().Perm())
		if copyErr != nil {
			return copyErr
		}
		preDigests[filepath.ToSlash(rel)] = digest
		copiedFiles++
		copiedBytes += written
		return nil
	})
	if err != nil {
		return nil, "", fmt.Errorf("copy project files: %w", err)
	}

	if skippedCap {
		return preDigests, fmt.Sprintf("project copy capped at %d files / %d bytes; some files were skipped", maxFiles, maxBytes), nil
	}
	return preDigests, "", nil
}

func copyRegularFile(srcPath, dstPath string, perm fs.FileMode) ([32]byte, int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return [32]byte{}, 0, err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return [32]byte{}, 0, err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return [32]byte{}, 0, err
	}

	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(dst, h), src)
	closeErr := dst.Close()
	if copyErr != nil {
		return [32]byte{}, 0, copyErr
	}
	if closeErr != nil {
		return [32]byte{}, 0, closeErr
	}

	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	return digest, n, nil
}

func computeModifiedFiles(root string, preDigests map[string][32]byte) ([]string, error) {
	seen := make(map[string]bool, len(preDigests))
	var modified []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." || d.IsDir() {
			return nil
		}

		slashRel := filepath.ToSlash(rel)
		seen[slashRel] = true

		preDigest, existed := preDigests[slashRel]
		if !existed {
			modified = append(modified, slashRel)
			return nil
		}

		info, infoErr := d.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			modified = append(modified, slashRel)
			return nil
		}

		curDigest, hashErr := hashFile(path)
		if hashErr != nil {
			return hashErr
		}
		if curDigest != preDigest {
			modified = append(modified, slashRel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	for rel := range preDigests {
		if !seen[rel] {
			modified = append(modified, rel)
		}
	}

	slices.Sort(modified)
	return modified, nil
}

func hashFile(path string) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, err
	}
	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	return digest, nil
}

func selectBackend(env runtimeEnv, disableOSBox bool) (string, string, string) {
	if disableOSBox {
		return sandboxKindTempdir, "", "OS sandbox disabled; running in isolated temp directory without OS write/network confinement"
	}

	switch env.goos {
	case "darwin":
		p, err := env.lookPath("sandbox-exec")
		if err != nil {
			return sandboxKindTempdir, "", "sandbox-exec not found on PATH; running in isolated temp directory without OS write/network confinement"
		}
		return sandboxKindSeatbelt, p, ""
	case "linux":
		p, err := env.lookPath("bwrap")
		if err != nil {
			return sandboxKindTempdir, "", "bwrap not found on PATH; running in isolated temp directory without OS write/network confinement"
		}
		return sandboxKindBwrap, p, ""
	default:
		return sandboxKindTempdir, "", fmt.Sprintf("no OS sandbox backend for %s; running in isolated temp directory without OS write/network confinement", env.goos)
	}
}

func buildCommandArgs(kind, binPath, tmpDir, shellBin string, shellArgs []string, env runtimeEnv) (string, []string) {
	switch kind {
	case sandboxKindSeatbelt:
		profile := buildSeatbeltProfile(tmpDir)
		args := make([]string, 0, 3+len(shellArgs))
		args = append(args, "-p", profile, shellBin)
		args = append(args, shellArgs...)
		return binPath, args
	case sandboxKindBwrap:
		return binPath, buildBwrapArgs(tmpDir, shellBin, shellArgs, env)
	default:
		return shellBin, shellArgs
	}
}

func buildSeatbeltProfile(resolvedTmpDir string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(resolvedTmpDir)
	return fmt.Sprintf(
		"(version 1)\n(allow default)\n(deny network*)\n(deny file-write*)\n(allow file-write* (subpath \"%s\"))\n(allow file-write* (literal \"/dev/null\"))\n",
		escaped,
	)
}

func buildBwrapArgs(resolvedTmpDir, shellBin string, shellArgs []string, env runtimeEnv) []string {
	args := []string{
		"--unshare-net",
		"--die-with-parent",
		"--dev", "/dev",
		"--proc", "/proc",
	}

	for _, roPath := range []string{"/usr", "/bin"} {
		if _, err := env.stat(roPath); err == nil {
			args = append(args, "--ro-bind", roPath, roPath)
		}
	}

	libs, _ := env.glob("/lib*")
	slices.Sort(libs)
	for _, lib := range libs {
		if _, err := env.stat(lib); err == nil {
			args = append(args, "--ro-bind", lib, lib)
		}
	}

	args = append(args, "--bind", resolvedTmpDir, resolvedTmpDir, "--chdir", resolvedTmpDir, "--", shellBin)
	args = append(args, shellArgs...)
	return args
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

func runProcess(ctx context.Context, dir, bin string, args []string) (cmdOutcome, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.WaitDelay = commandWaitDelay

	stdoutBuf := newCappedBuffer(maxOutputBytes)
	stderrBuf := newCappedBuffer(maxOutputBytes)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	duration := time.Since(start)

	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	outcome := cmdOutcome{
		exitCode: exitCode,
		stdout:   stdoutBuf.String(),
		stderr:   stderrBuf.String(),
		duration: duration,
	}

	// Non-zero exit codes from the command itself are surfaced via ExitCode rather than err,
	// unless the binary could not be executed or context terminated the run.
	var exitErr *exec.ExitError
	if err != nil && (!errors.As(err, &exitErr) || ctx.Err() != nil) {
		return outcome, fmt.Errorf("execute %q: %w", bin, err)
	}
	return outcome, nil
}

func shouldFallbackToTempdir(kind string, outcome cmdOutcome, runErr error) bool {
	if runErr != nil {
		return outcome.exitCode == -1 && !errors.Is(runErr, exec.ErrWaitDelay)
	}
	if outcome.exitCode == 0 {
		return false
	}
	switch kind {
	case sandboxKindSeatbelt:
		return strings.Contains(outcome.stderr, "sandbox_apply") &&
			(strings.Contains(outcome.stderr, "Operation not permitted") || strings.Contains(outcome.stderr, "EPERM"))
	case sandboxKindBwrap:
		return strings.Contains(outcome.stderr, "bwrap:") &&
			(strings.Contains(outcome.stderr, "Operation not permitted") || strings.Contains(outcome.stderr, "No permissions"))
	default:
		return false
	}
}

func fallbackReason(outcome cmdOutcome, runErr error) string {
	if runErr != nil {
		return runErr.Error()
	}
	msg := strings.TrimSpace(outcome.stderr)
	if msg == "" {
		return fmt.Sprintf("exit code %d", outcome.exitCode)
	}
	if line, _, found := strings.Cut(msg, "\n"); found {
		return line
	}
	return msg
}

func joinNotes(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return strings.Join(nonEmpty, "; ")
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.buf.Len() < c.limit {
		remaining := c.limit - c.buf.Len()
		if len(p) <= remaining {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:remaining])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := c.buf.String()
	if c.truncated {
		out += "\n... [output truncated]"
	}
	return out
}
