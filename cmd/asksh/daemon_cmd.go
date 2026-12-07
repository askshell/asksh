package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/copilotauth"
	"github.com/rselbach/asksh/internal/daemon"
	"github.com/rselbach/asksh/internal/headless"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/memory"
	"github.com/rselbach/asksh/internal/paths"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/sandbox"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/target"
	"github.com/rselbach/asksh/internal/telemetry"
	"github.com/rselbach/asksh/internal/tools"
)

func runDryRun(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("dry-run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		dir     string
		jsonOut bool
	)
	fs.StringVar(&dir, "dir", "", "")
	fs.BoolVar(&jsonOut, "json", false, "")

	if err := fs.Parse(args); err != nil {
		return errors.New("usage: asksh dry-run [--dir path] [--json] <command...>")
	}
	command := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if command == "" {
		return errors.New("usage: asksh dry-run [--dir path] [--json] <command...>")
	}
	if strings.TrimSpace(dir) == "" {
		dir, _ = os.Getwd()
	}

	res, err := sandbox.RunDryRun(context.Background(), command, dir, detectShell())
	if err != nil {
		return err
	}

	if jsonOut {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	writeDryRunSummary(w, res)
	return nil
}

func writeDryRunSummary(w io.Writer, res sandbox.DryRunResult) {
	sandboxLabel := res.SandboxKind
	if res.Degraded {
		sandboxLabel += " (degraded)"
	}
	_, _ = fmt.Fprintf(w, "Command:        %s\n", res.Command)
	_, _ = fmt.Fprintf(w, "Sandbox:        %s\n", sandboxLabel)
	_, _ = fmt.Fprintf(w, "Exit code:      %d\n", res.ExitCode)
	_, _ = fmt.Fprintf(w, "Duration:       %s\n", res.Duration.Round(time.Millisecond))
	if res.Note != "" {
		_, _ = fmt.Fprintf(w, "Note:           %s\n", res.Note)
	}
	if len(res.ModifiedFiles) == 0 {
		_, _ = fmt.Fprintln(w, "Modified files: none")
	} else {
		_, _ = fmt.Fprintf(w, "Modified files: %s\n", strings.Join(res.ModifiedFiles, ", "))
	}
	if strings.TrimSpace(res.Stdout) != "" {
		_, _ = fmt.Fprintf(w, "\nStdout:\n%s\n", strings.TrimRight(res.Stdout, "\r\n"))
	}
	if strings.TrimSpace(res.Stderr) != "" {
		_, _ = fmt.Fprintf(w, "\nStderr:\n%s\n", strings.TrimRight(res.Stderr, "\r\n"))
	}
}

func runDaemon(args []string, w io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: asksh daemon <start|stop|status|serve>")
	}
	switch args[0] {
	case "start":
		return runDaemonStart(args[1:], w)
	case "stop":
		return runDaemonStop(args[1:], w)
	case "status":
		return runDaemonStatus(args[1:], w)
	case "serve":
		return runDaemonServe(args[1:], w)
	default:
		return errors.New("usage: asksh daemon <start|stop|status|serve>")
	}
}

func runDaemonServe(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("daemon serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh daemon serve")
	}

	sessStore, err := session.Open(paths.SessionsDBPath())
	if err != nil {
		return fmt.Errorf("opening sessions database: %w", err)
	}
	defer func() {
		_ = sessStore.Close()
	}()

	pidPath := paths.DaemonPIDPath()
	if err := writePIDFile(pidPath, os.Getpid()); err != nil {
		return err
	}
	defer func() {
		_ = os.Remove(pidPath)
	}()

	srv, err := daemon.NewServer(newDaemonOptions(sessStore))
	if err != nil {
		return err
	}
	defer func() {
		_ = srv.Close()
	}()

	ctx, stop := daemonSignalNotifyCtx(context.Background())
	defer stop()

	_, _ = fmt.Fprintf(w, "askshd listening on %s (pid %d)\n", srv.SocketPath(), os.Getpid())
	return srv.Serve(ctx)
}

func newDaemonOptions(sessStore *session.Store) daemon.Options {
	return daemon.Options{
		SocketPath: paths.DaemonSocketPath(),
		JobsDir:    paths.JobsDir(),
		OnTelemetry: func(p daemon.TelemetryPayload) error {
			ts := p.TS
			if ts.IsZero() {
				ts = time.Now()
			}
			return sessStore.RecordShellEvent(session.ShellEvent{
				TS:          ts,
				Shell:       p.Shell,
				CWD:         p.CWD,
				VCSRoot:     p.VCSRoot,
				Command:     p.Command,
				ExitCode:    p.ExitCode,
				DurationMS:  p.DurationMS,
				StderrTail:  truncateStderrTail(p.StderrTail, 4096),
				ContextJSON: p.ContextJSON,
			})
		},
		RunBG: func(ctx context.Context, job daemon.Job) (string, error) {
			return runDaemonHeadless(ctx, job.Prompt, job.WorkDir, job.TargetURI)
		},
		DiagnoseWatch: func(ctx context.Context, job daemon.Job, stdout, stderr string, exitCode int) (string, error) {
			prompt := buildWatchDiagnosisPrompt(job, stdout, stderr, exitCode)
			return runDaemonHeadless(ctx, prompt, job.WorkDir, job.TargetURI)
		},
	}
}

func runDaemonHeadless(ctx context.Context, prompt, workDir, targetURI string) (string, error) {
	if strings.TrimSpace(workDir) == "" {
		workDir, _ = os.Getwd()
	}
	vcsRoot := paths.VCSRoot(workDir)

	cfg, err := config.Load(paths.ConfigFile())
	if err != nil {
		return "", err
	}
	ep := cfg.ResolveModel("")
	if strings.TrimSpace(ep.Model) == "" && cfg.Routing.Enabled {
		fallback := strings.TrimSpace(cfg.Routing.FastModel)
		if fallback == "" {
			fallback = strings.TrimSpace(cfg.Routing.StrongModel)
		}
		if fallback != "" {
			ep = cfg.ResolveModel(fallback)
		}
	}
	provider, err := llm.ParseProvider(ep.Provider)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(ep.BaseURL) == "" && provider != llm.ProviderCopilot {
		return "", errors.New("no base_url configured for daemon task")
	}
	if strings.TrimSpace(ep.Model) == "" {
		return "", errors.New("no model configured for daemon task")
	}

	tgt, err := target.ParseTarget(targetURI)
	if err != nil {
		return "", err
	}
	perms, err := permissions.NewResolver(workDir, paths.GlobalPermissionsFile())
	if err != nil {
		return "", fmt.Errorf("loading permissions: %w", err)
	}

	projectRoot := effectiveProjectRoot(workDir, vcsRoot)
	skillReg := skills.Discover(projectRoot, paths.GlobalSkillsDir())
	skillSummaries, skillOverflow := skillReg.ModelSummaries(skills.DefaultBudgetChars)

	var projectMemFile string
	if permissions.DetectProjectScope(vcsRoot, workDir) != permissions.ScopeHome {
		projectMemFile = paths.ProjectMemoryFile(projectRoot)
	}
	var memPrompt string
	if memStore, memErr := memory.Load(projectMemFile, paths.GlobalMemoryFile()); memErr == nil && memStore != nil {
		memPrompt = memStore.FormatForPrompt(memory.DefaultPromptBudgetChars)
	}

	userShell := detectShell()
	sysCWD := ""
	if cfg.Opening.ShouldSendCWD() {
		sysCWD = workDir
	}
	targetLabel := ""
	if tgt.Kind() != target.KindLocal {
		targetLabel = tgt.URI()
	}
	amb := telemetry.Collect(workDir, vcsRoot)

	res, err := headless.Run(ctx, headless.Options{
		Prompt:        prompt,
		WorkingDir:    workDir,
		VCSRoot:       vcsRoot,
		UserShell:     userShell,
		Target:        tgt,
		Yolo:          cfg.Yolo,
		Config:        cfg,
		Permissions:   perms,
		Skills:        skillReg,
		ToolRegistry:  tools.NewDefaultRegistry(),
		LLMClient:     llm.NewClient().WithCopilotAuth(copilotauth.NewDefaultStore()),
		FileTracker:   tools.NewFileReadTracker(),
		SystemContext: llm.SystemContext{
			Date:           time.Now().Format("January 2, 2006"),
			OS:             runtime.GOOS,
			Shell:          userShell,
			CWD:            sysCWD,
			Target:         targetLabel,
			AmbientContext: amb.Format(),
			Memory:         memPrompt,
			Skills:         skillSummaries,
			SkillsOverflow: skillOverflow,
		},
	})
	if err != nil {
		return "", err
	}

	text := strings.TrimSpace(res.Text)
	cmd := strings.TrimSpace(res.Command)
	switch {
	case text != "" && cmd != "":
		return text + "\n\nSuggested command:\n  " + cmd, nil
	case cmd != "":
		return cmd, nil
	default:
		return text, nil
	}
}

func buildWatchDiagnosisPrompt(job daemon.Job, stdout, stderr string, exitCode int) string {
	var b strings.Builder
	if strings.TrimSpace(job.Prompt) != "" {
		b.WriteString(strings.TrimSpace(job.Prompt))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Watched command `%s` failed with exit code %d.", job.Command, exitCode)
	if strings.TrimSpace(stdout) != "" {
		fmt.Fprintf(&b, "\n\nStdout:\n%s", strings.TrimRight(stdout, "\r\n"))
	}
	if strings.TrimSpace(stderr) != "" {
		fmt.Fprintf(&b, "\n\nStderr:\n%s", strings.TrimRight(stderr, "\r\n"))
	}
	if strings.TrimSpace(job.Prompt) == "" {
		b.WriteString("\n\nDiagnose the failure concisely and suggest a fix.")
	}
	return b.String()
}

func runDaemonStart(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("daemon start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh daemon start")
	}

	sockPath := paths.DaemonSocketPath()
	client := daemon.NewClient(sockPath)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	h, hErr := client.Health(ctx)
	cancel()
	if hErr == nil {
		_, _ = fmt.Fprintf(w, "askshd already running (pid %d).\n", h.PID)
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolving executable: %w", err)
	}
	cmd := exec.Command(exe, "daemon", "serve")
	detachDaemonCmd(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting askshd: %w", err)
	}

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case exitErr := <-exitCh:
			if exitErr != nil {
				return fmt.Errorf("askshd exited before becoming healthy: %w", exitErr)
			}
			return errors.New("askshd exited unexpectedly")
		default:
		}

		pollCtx, pollCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		health, err := client.Health(pollCtx)
		pollCancel()
		if err == nil {
			_, _ = fmt.Fprintf(w, "askshd started (pid %d).\n", health.PID)
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}

	return errors.New("timed out waiting for askshd health check")
}

func runDaemonStop(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("daemon stop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh daemon stop")
	}

	sockPath := paths.DaemonSocketPath()
	pidPath := paths.DaemonPIDPath()
	client := daemon.NewClient(sockPath)
	defer client.Close()

	pid := 0
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	h, hErr := client.Health(ctx)
	cancel()
	if hErr == nil {
		pid = h.PID
	} else if filePID, ok := readPIDFile(pidPath); ok {
		pid = filePID
	}

	if pid <= 0 {
		_, _ = fmt.Fprintln(w, "askshd is not running.")
		return nil
	}

	if err := signalDaemonStop(pid); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			_ = os.Remove(pidPath)
			_, _ = fmt.Fprintln(w, "askshd is not running.")
			return nil
		}
		return fmt.Errorf("stopping askshd (pid %d): %w", pid, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := client.Health(checkCtx)
		checkCancel()
		if err != nil {
			_ = os.Remove(pidPath)
			_, _ = fmt.Fprintf(w, "askshd stopped (pid %d).\n", pid)
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}

	return fmt.Errorf("timed out waiting for askshd (pid %d) to stop", pid)
}

func runDaemonStatus(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("daemon status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh daemon status")
	}

	sockPath := paths.DaemonSocketPath()
	client := daemon.NewClient(sockPath)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	h, err := client.Health(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(w, "askshd: stopped")
		return nil
	}
	jobs, _ := client.ListJobs(ctx)
	_, _ = fmt.Fprintf(w, "askshd: running (pid %d, socket %s, %d jobs)\n", h.PID, sockPath, len(jobs))
	return nil
}

func runBG(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("bg", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		targetURI string
		dir       string
	)
	fs.StringVar(&targetURI, "target", "", "")
	fs.StringVar(&dir, "dir", "", "")

	if err := fs.Parse(args); err != nil {
		return errors.New("usage: asksh bg [--target uri] [--dir path] <prompt...>")
	}
	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if prompt == "" {
		return errors.New("usage: asksh bg [--target uri] [--dir path] <prompt...>")
	}
	if strings.TrimSpace(dir) == "" {
		dir, _ = os.Getwd()
	}

	var parsedURI string
	if strings.TrimSpace(targetURI) != "" {
		tgt, err := target.ParseTarget(targetURI)
		if err != nil {
			return err
		}
		parsedURI = tgt.URI()
	}

	client := daemon.NewClient(paths.DaemonSocketPath())
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	job, err := client.CreateJob(ctx, daemon.JobSpec{
		Kind:      daemon.JobBG,
		Prompt:    prompt,
		WorkDir:   dir,
		TargetURI: parsedURI,
	})
	if err != nil {
		return wrapDaemonConnErr(err)
	}
	_, _ = fmt.Fprintf(w, "Started background job %s (%s)\n", job.ID, job.Status)
	return nil
}

func runWatch(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		cmdStr    string
		interval  time.Duration
		onFail    string
		targetURI string
		dir       string
	)
	fs.StringVar(&cmdStr, "cmd", "", "")
	fs.DurationVar(&interval, "interval", 5*time.Second, "")
	fs.StringVar(&onFail, "on-fail", "", "")
	fs.StringVar(&targetURI, "target", "", "")
	fs.StringVar(&dir, "dir", "", "")

	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 || strings.TrimSpace(cmdStr) == "" {
		return errors.New("usage: asksh watch --cmd <command> [--interval 5s] [--on-fail <prompt>] [--target uri]")
	}
	if strings.TrimSpace(dir) == "" {
		dir, _ = os.Getwd()
	}
	intervalSecs := int(math.Ceil(interval.Seconds()))
	if intervalSecs < 1 {
		intervalSecs = 1
	}

	var parsedURI string
	if strings.TrimSpace(targetURI) != "" {
		tgt, err := target.ParseTarget(targetURI)
		if err != nil {
			return err
		}
		parsedURI = tgt.URI()
	}

	client := daemon.NewClient(paths.DaemonSocketPath())
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	job, err := client.CreateJob(ctx, daemon.JobSpec{
		Kind:                 daemon.JobWatch,
		Command:              cmdStr,
		Prompt:               onFail,
		WorkDir:              dir,
		TargetURI:            parsedURI,
		IntervalSecs:         intervalSecs,
		DiagnoseFirstFailure: strings.TrimSpace(onFail) != "",
	})
	if err != nil {
		return wrapDaemonConnErr(err)
	}
	_, _ = fmt.Fprintf(w, "Started watch job %s (every %ds): %s\n", job.ID, job.IntervalSecs, job.Command)
	return nil
}

func runJobs(args []string, w io.Writer) error {
	action := "list"
	var rest []string
	if len(args) > 0 {
		action = args[0]
		rest = args[1:]
	}

	client := daemon.NewClient(paths.DaemonSocketPath())
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	switch action {
	case "list":
		if len(rest) > 0 {
			return errors.New("usage: asksh jobs [list|logs <id>|cancel <id>]")
		}
		jobs, err := client.ListJobs(ctx)
		if err != nil {
			return wrapDaemonConnErr(err)
		}
		if len(jobs) == 0 {
			_, _ = fmt.Fprintln(w, "No jobs.")
			return nil
		}
		for _, j := range jobs {
			summary := j.Command
			if summary == "" {
				summary = j.Prompt
			}
			_, _ = fmt.Fprintf(w, "%s  %-5s  %-9s  %s  %s\n",
				j.ID, j.Kind, j.Status, j.CreatedAt.Local().Format("2006-01-02 15:04"), summary)
		}
		return nil

	case "logs":
		if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
			return errors.New("usage: asksh jobs logs <id>")
		}
		job, err := client.GetJob(ctx, rest[0])
		if err != nil {
			return wrapDaemonConnErr(err)
		}
		writeJobDetails(w, job)
		return nil

	case "cancel":
		if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
			return errors.New("usage: asksh jobs cancel <id>")
		}
		job, err := client.CancelJob(ctx, rest[0])
		if err != nil {
			return wrapDaemonConnErr(err)
		}
		_, _ = fmt.Fprintf(w, "Cancelled job %s (%s).\n", job.ID, job.Status)
		return nil

	default:
		return errors.New("usage: asksh jobs [list|logs <id>|cancel <id>]")
	}
}

func writeJobDetails(w io.Writer, job daemon.Job) {
	_, _ = fmt.Fprintf(w, "ID:     %s\n", job.ID)
	_, _ = fmt.Fprintf(w, "Kind:   %s\n", job.Kind)
	_, _ = fmt.Fprintf(w, "Status: %s\n", job.Status)
	if job.TargetURI != "" {
		_, _ = fmt.Fprintf(w, "Target: %s\n", job.TargetURI)
	}
	if job.Command != "" {
		_, _ = fmt.Fprintf(w, "Cmd:    %s\n", job.Command)
	}
	if job.Prompt != "" {
		_, _ = fmt.Fprintf(w, "Prompt: %s\n", job.Prompt)
	}
	if job.LastExitCode != nil {
		_, _ = fmt.Fprintf(w, "Exit:   %d\n", *job.LastExitCode)
	}
	if job.Error != "" {
		_, _ = fmt.Fprintf(w, "Error:  %s\n", job.Error)
	}
	if strings.TrimSpace(job.Output) != "" {
		_, _ = fmt.Fprintf(w, "\nOutput:\n%s\n", strings.TrimRight(job.Output, "\r\n"))
	}
	if strings.TrimSpace(job.Diagnosis) != "" {
		_, _ = fmt.Fprintf(w, "\nDiagnosis:\n%s\n", strings.TrimRight(job.Diagnosis, "\r\n"))
	}
}

func runPrompt(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("prompt", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh prompt")
	}
	if out := daemon.PromptStatus(paths.DaemonSocketPath()); out != "" {
		_, _ = fmt.Fprintln(w, out)
	}
	return nil
}

func wrapDaemonConnErr(err error) error {
	if err == nil || errors.Is(err, daemon.ErrJobNotFound) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file or directory") || strings.Contains(err.Error(), "connection refused") {
		return fmt.Errorf("askshd is not running (start it with 'asksh daemon start'): %w", err)
	}
	return err
}

func writePIDFile(path string, pid int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating PID dir: %w", err)
	}
	return os.WriteFile(path, []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

func readPIDFile(path string) (int, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}
