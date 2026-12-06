// Command asksh is a standalone local CLI harness that translates natural language
// prompts into shell commands using any OpenAI-compatible LLM endpoint.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/headless"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/paths"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/setup"
	"github.com/rselbach/asksh/internal/shellinit"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/telemetry"
	"github.com/rselbach/asksh/internal/tools"
	"github.com/rselbach/asksh/internal/tui"
	"github.com/rselbach/asksh/internal/updater"
)

var version = "0.2.1"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "asksh: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-V":
			fmt.Printf("asksh %s\n", version)
			return nil
		case "help", "--help", "-h":
			printUsage()
			return nil
		case "init":
			if len(args) < 2 {
				return errors.New("usage: asksh init <zsh|bash|fish>")
			}
			script, err := shellinit.Script(args[1])
			if err != nil {
				return err
			}
			fmt.Println(script)
			return nil
		case "setup":
			return runSetup(args[1:])
		case "update", "upgrade":
			return runUpdate(args[1:])
		case "inline":
			return runInline(args[1:])
		case "record":
			return runRecord(args[1:])
		case "fix":
			return runFix(args[1:])
		case "undo":
			return runUndo(args[1:], os.Stdout)
		case "diff":
			return runDiff(args[1:], os.Stdout)
		case "sessions":
			return runSessions(args[1:], os.Stdout)
		case "search":
			return runSearch(args[1:], os.Stdout)
		case "export":
			return runExport(args[1:], os.Stdout)
		}
	}
	return runInline(args)
}

func printUsage() {
	fmt.Println(`asksh - standalone shell command assistant

Usage:
  asksh [flags] [prompt...]                   Launch inline or headless pipe assistant
  asksh inline [flags] [prompt...]            Launch inline or headless pipe assistant
  asksh fix [--last] [flags...]               Diagnose and fix the last failed shell command
  asksh record [flags]                        Record a shell command execution event
  asksh undo [--session id] [--file path]     Restore snapshotted files from a session
  asksh diff [--session id]                   Show diffs for snapshotted files in a session
  asksh sessions [--all] [--limit N]          List recorded sessions
  asksh search <query> [--limit N]            Search session history
  asksh export <session-id> [--format md|sh]  Export a session as Markdown or shell script
  asksh setup [--config path]                 Run interactive configuration wizard
  asksh init <zsh|bash|fish>                  Print shell keybinding integration
  asksh update                                Update asksh to the latest release
  asksh version                               Print version

Flags:
  --base-url string   OpenAI-compatible base URL (overrides config / ASKSH_BASE_URL)
  --api-key string    API key (overrides config / ASKSH_API_KEY)
  --model string      Model ID or alias (overrides config / ASKSH_MODEL)
  --config string     Path to config.toml
  --buffer string     Current shell line buffer for mid-buffer assist
  --yolo              Auto-approve all tool calls without asking
  -p, --pipe          Run non-interactively in pipe mode
  -x, --exec          Execute suggested command non-interactively (refuses high danger without --yolo)
  --json              Emit structured JSON output in pipe mode
  -v, --verbose       Write debug logs to asksh.log`)
}

func runSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var configPath string
	fs.StringVar(&configPath, "config", "", "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if configPath == "" {
		configPath = paths.ConfigFile()
	}

	res, err := setup.Run(configPath)
	if err != nil {
		return err
	}
	if !res.Saved {
		fmt.Println("Setup cancelled.")
		return nil
	}

	writeSetupSuccess(os.Stdout, res.ConfigPath, detectShell(), os.Getenv("ASKSH_FROM_INSTALLER") == "")
	return nil
}

func writeSetupSuccess(w io.Writer, configPath, userShell string, showShellHint bool) {
	fmt.Fprintf(w, "✓ Saved %s\n", paths.DisplayFromHome(configPath))
	if !showShellHint {
		return
	}
	rcFile, snippet := setup.ShellHookHint(userShell)
	fmt.Fprintf(w, "\nTo bind `?` at an empty prompt in %s, add this to %s:\n  %s\n", userShell, rcFile, snippet)
}

func runUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil || len(fs.Args()) > 0 {
		return errors.New("usage: asksh update")
	}

	res, err := updater.Update(context.Background(), updater.Options{
		CurrentVersion: version,
		CachePath:      paths.UpdateCheckFile(),
		Progress:       os.Stdout,
	})
	if err != nil {
		return err
	}
	writeUpdateResult(os.Stdout, res)
	return nil
}

func writeUpdateResult(w io.Writer, res updater.Result) {
	if res.AlreadyLatest {
		_, _ = fmt.Fprintf(w, "asksh v%s is already up to date.\n", res.Updated)
		return
	}
	if updater.IsReleaseVersion(res.Previous) {
		_, _ = fmt.Fprintf(w, "✓ Updated asksh v%s → v%s (%s)\n", res.Previous, res.Updated, paths.DisplayFromHome(res.ExecPath))
		return
	}
	_, _ = fmt.Fprintf(w, "✓ Installed asksh v%s (%s)\n", res.Updated, paths.DisplayFromHome(res.ExecPath))
}

const maxPipeStdinBytes = 64 * 1024

func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positionals []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rem := fs.Args()
		if len(rem) == 0 {
			break
		}
		if rem[0] == "--" {
			positionals = append(positionals, rem[1:]...)
			break
		}
		positionals = append(positionals, rem[0])
		rest = rem[1:]
	}
	return positionals, nil
}

func runUndo(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("undo", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		sessionID string
		filePath  string
	)
	fs.StringVar(&sessionID, "session", "", "")
	fs.StringVar(&filePath, "file", "", "")

	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh undo [--session id] [--file path]")
	}

	explicitSession := sessionID != ""
	snapshotsRoot := paths.SnapshotsDir()
	if sessionID == "" {
		sessionID, err = tools.FindLatestSnapshotSession(snapshotsRoot)
		if err != nil {
			return err
		}
		if sessionID == "" {
			_, _ = fmt.Fprintln(w, "No snapshot sessions found.")
			return nil
		}
	}

	store := tools.NewSnapshotStore(filepath.Join(snapshotsRoot, sessionID))
	if filePath != "" {
		resolved := tools.ResolveToolPath(filePath)
		if err := store.Restore(resolved); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(w, "Restored %s (session %s)\n", paths.DisplayFromHome(resolved), sessionID)
		return nil
	}

	restored, err := store.RestoreAll()
	if err != nil {
		return err
	}
	if len(restored) == 0 {
		if explicitSession {
			return fmt.Errorf("no snapshots found for session %q", sessionID)
		}
		_, _ = fmt.Fprintf(w, "No snapshotted files found in session %s.\n", sessionID)
		return nil
	}

	for _, p := range restored {
		_, _ = fmt.Fprintf(w, "Restored %s\n", paths.DisplayFromHome(p))
	}
	return nil
}

func runDiff(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var sessionID string
	fs.StringVar(&sessionID, "session", "", "")

	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh diff [--session id]")
	}

	snapshotsRoot := paths.SnapshotsDir()
	if sessionID == "" {
		sessionID, err = tools.FindLatestSnapshotSession(snapshotsRoot)
		if err != nil {
			return err
		}
		if sessionID == "" {
			_, _ = fmt.Fprintln(w, "No snapshot sessions found.")
			return nil
		}
	}

	store := tools.NewSnapshotStore(filepath.Join(snapshotsRoot, sessionID))
	diffs, err := store.DiffAll()
	if err != nil {
		return err
	}
	if len(diffs) == 0 {
		_, _ = fmt.Fprintf(w, "No changes in session %s.\n", sessionID)
		return nil
	}

	for _, d := range diffs {
		_, _ = fmt.Fprint(w, d.UnifiedDiff)
	}
	return nil
}

func runSessions(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		includeAll bool
		limit      int
	)
	fs.BoolVar(&includeAll, "all", false, "")
	fs.IntVar(&limit, "limit", 20, "")

	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh sessions [--all] [--limit N]")
	}

	sessStore, err := session.Open(paths.SessionsDBPath())
	if err != nil {
		return fmt.Errorf("opening sessions database: %w", err)
	}
	defer func() {
		_ = sessStore.Close()
	}()

	summaries, err := sessStore.ListSessions(limit, includeAll)
	if err != nil {
		return err
	}
	if len(summaries) == 0 {
		_, _ = fmt.Fprintln(w, "No sessions found.")
		return nil
	}

	for _, s := range summaries {
		archivedTag := ""
		if s.Archived {
			archivedTag = " [archived]"
		}
		preview := ""
		if s.Preview != "" {
			preview = "  " + s.Preview
		}
		_, _ = fmt.Fprintf(
			w,
			"%s  %s  %d events  %s%s%s\n",
			s.ID,
			s.UpdatedAt.Local().Format("2006-01-02 15:04"),
			s.EventCount,
			paths.DisplayFromHome(s.CWD),
			archivedTag,
			preview,
		)
	}
	return nil
}

func runSearch(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var limit int
	fs.IntVar(&limit, "limit", 20, "")

	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return errors.New("usage: asksh search <query> [--limit N]")
	}
	query := strings.TrimSpace(strings.Join(pos, " "))
	if query == "" {
		return errors.New("usage: asksh search <query> [--limit N]")
	}

	sessStore, err := session.Open(paths.SessionsDBPath())
	if err != nil {
		return fmt.Errorf("opening sessions database: %w", err)
	}
	defer func() {
		_ = sessStore.Close()
	}()

	hits, err := sessStore.Search(query, limit)
	if err != nil {
		return err
	}
	if len(hits) == 0 {
		_, _ = fmt.Fprintln(w, "No matching sessions found.")
		return nil
	}

	for _, h := range hits {
		_, _ = fmt.Fprintf(
			w,
			"%s  %s  [%s]  %s\n  %s\n",
			h.SessionID,
			h.CreatedAt.Local().Format("2006-01-02 15:04"),
			h.Kind,
			paths.DisplayFromHome(h.CWD),
			h.Snippet,
		)
	}
	return nil
}

func runExport(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var format string
	fs.StringVar(&format, "format", "md", "")

	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 1 {
		return errors.New("usage: asksh export <session-id> [--format md|sh]")
	}
	sessionID := pos[0]

	sessStore, err := session.Open(paths.SessionsDBPath())
	if err != nil {
		return fmt.Errorf("opening sessions database: %w", err)
	}
	defer func() {
		_ = sessStore.Close()
	}()

	var out string
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "md", "markdown":
		out, err = sessStore.ExportMarkdown(sessionID)
	case "sh", "bash", "shell":
		out, err = sessStore.ExportShellScript(sessionID)
	default:
		return fmt.Errorf("unsupported export format %q (expected md or sh)", format)
	}
	if err != nil {
		return err
	}

	_, _ = fmt.Fprint(w, out)
	return nil
}

func runRecord(args []string) error {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		shellName  string
		exitCode   int
		durationMS int64
		command    string
		stderrTail string
	)
	fs.StringVar(&shellName, "shell", "", "")
	fs.IntVar(&exitCode, "exit", 0, "")
	fs.Int64Var(&durationMS, "duration", 0, "")
	fs.StringVar(&command, "cmd", "", "")
	fs.StringVar(&stderrTail, "stderr", "", "")

	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) > 0 {
		return errors.New("usage: asksh record --shell <shell> --exit <code> --duration <ms> --cmd <command> [--stderr <tail>]")
	}
	if strings.TrimSpace(command) == "" {
		return nil
	}
	if shellName == "" {
		shellName = detectShell()
	}

	cwd, _ := os.Getwd()
	vcsRoot := paths.VCSRoot(cwd)
	amb := telemetry.Collect(cwd, vcsRoot)

	sessStore, err := session.Open(paths.SessionsDBPath())
	if err != nil {
		return fmt.Errorf("opening sessions database: %w", err)
	}
	defer func() {
		_ = sessStore.Close()
	}()

	return sessStore.RecordShellEvent(session.ShellEvent{
		TS:          time.Now(),
		Shell:       shellName,
		CWD:         cwd,
		VCSRoot:     vcsRoot,
		Command:     command,
		ExitCode:    exitCode,
		DurationMS:  durationMS,
		StderrTail:  truncateStderrTail(stderrTail, 4096),
		ContextJSON: amb.JSON(),
	})
}

func truncateStderrTail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && (s[start]&0xc0) == 0x80 {
		start++
	}
	return s[start:]
}

func runFix(args []string) error {
	return runFixWithIO(args, os.Stdin, os.Stdout)
}

func runFixWithIO(args []string, stdin *os.File, stdout io.Writer) error {
	cleanArgs := stripFixLastFlag(args)
	cwd, _ := os.Getwd()
	vcsRoot := paths.VCSRoot(cwd)

	sessStore, err := session.Open(paths.SessionsDBPath())
	if err != nil {
		return fmt.Errorf("opening sessions database: %w", err)
	}
	failed, err := sessStore.LastFailedShellEvent(cwd, vcsRoot)
	_ = sessStore.Close()
	if err != nil {
		return err
	}
	if failed == nil {
		_, _ = fmt.Fprintln(stdout, "No failed command recorded.")
		return nil
	}

	prompt := session.FormatFixPrompt(*failed, "")
	return runInlineWithIO(append(cleanArgs, prompt), stdin, stdout)
}

func stripFixLastFlag(args []string) []string {
	out := make([]string, 0, len(args))
	expectValue := false
	for i, arg := range args {
		if expectValue {
			out = append(out, arg)
			expectValue = false
			continue
		}
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		switch arg {
		case "--last", "-last", "--last=true", "-last=true", "--last=false", "-last=false":
			continue
		case "--base-url", "-base-url", "--api-key", "-api-key", "--model", "-model", "--config", "-config", "--buffer", "-buffer":
			expectValue = true
		}
		out = append(out, arg)
	}
	return out
}

func runInline(args []string) error {
	return runInlineWithIO(args, os.Stdin, os.Stdout)
}

func runInlineWithIO(args []string, stdin *os.File, stdout io.Writer) error {
	fs := flag.NewFlagSet("inline", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		hook       bool
		baseURL    string
		apiKey     string
		model      string
		configPath string
		buffer     string
		yolo       bool
		verbose    bool
		pipeMode   bool
		execMode   bool
		jsonOut    bool
	)

	fs.BoolVar(&hook, "hook", false, "")
	fs.StringVar(&baseURL, "base-url", "", "")
	fs.StringVar(&apiKey, "api-key", "", "")
	fs.StringVar(&model, "model", "", "")
	fs.StringVar(&configPath, "config", "", "")
	fs.StringVar(&buffer, "buffer", "", "")
	fs.BoolVar(&yolo, "yolo", false, "")
	fs.BoolVar(&verbose, "verbose", false, "")
	fs.BoolVar(&verbose, "v", false, "")
	fs.BoolVar(&pipeMode, "pipe", false, "")
	fs.BoolVar(&pipeMode, "p", false, "")
	fs.BoolVar(&execMode, "exec", false, "")
	fs.BoolVar(&execMode, "x", false, "")
	fs.BoolVar(&jsonOut, "json", false, "")

	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}

	pipeMode, stdinText, err := resolvePipeInput(pipeMode, execMode, jsonOut, hook, stdin)
	if err != nil {
		return err
	}

	logger, closeLog := setupLogger(verbose)
	defer closeLog()

	if configPath == "" {
		configPath = paths.ConfigFile()
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}

	if baseURL != "" {
		cfg.BaseURL = baseURL
	}
	if apiKey != "" {
		cfg.APIKey = config.SecretSource{Literal: apiKey}
	}
	if model != "" {
		cfg.Model = model
	}
	if yolo {
		cfg.Yolo = true
	}

	ep := cfg.ResolveModel("")
	if strings.TrimSpace(ep.BaseURL) == "" {
		return fmt.Errorf(
			"no base_url configured; run 'asksh setup' or set `base_url` in %s or ASKSH_BASE_URL (or pass --base-url)",
			paths.DisplayFromHome(configPath),
		)
	}
	if strings.TrimSpace(ep.Model) == "" {
		return fmt.Errorf(
			"no model configured; run 'asksh setup' or set `model` in %s or ASKSH_MODEL (or pass --model)",
			paths.DisplayFromHome(configPath),
		)
	}

	cwd, _ := os.Getwd()
	vcsRoot := paths.VCSRoot(cwd)
	userShell := detectShell()

	var histStore *history.Store
	if cfg.Capabilities.HistorySearch() || cfg.Opening.ShouldSendLastCommand() {
		if histPath := history.LocateHistoryFile(cfg.EffectiveHistoryFile(), userShell); histPath != "" {
			histStore = history.NewStore(histPath)
			logger.Printf("using history file: %s", histPath)
		}
	}

	var lastCmd string
	if cfg.Opening.ShouldSendLastCommand() && histStore != nil {
		if last, err := histStore.Last(); err == nil && last != nil {
			lastCmd = history.FormatLast(last)
		}
	}

	projectRoot := vcsRoot
	if projectRoot == "" {
		projectRoot = cwd
	}
	skillReg := skills.Discover(projectRoot, paths.GlobalSkillsDir())
	skillSummaries, skillOverflow := skillReg.ModelSummaries(skills.DefaultBudgetChars)

	globalPerm := paths.GlobalPermissionsFile()
	permResolver, err := permissions.NewResolver(cwd, globalPerm)
	if err != nil {
		return fmt.Errorf("loading permissions: %w", err)
	}

	sessStore, err := session.Open(paths.SessionsDBPath())
	if err != nil {
		return fmt.Errorf("opening sessions database: %w", err)
	}
	defer func() {
		_ = sessStore.Close()
	}()

	window, err := cfg.SessionContinueWindow()
	if err != nil {
		return err
	}

	var (
		sessionID    string
		events       []agent.ConversationEvent
		viewStart    int
		resumeNotice string
		tracker      = tools.NewFileReadTracker()
	)

	if !pipeMode {
		resumable, err := sessStore.FindResumable(cwd, vcsRoot, window)
		if err != nil {
			logger.Printf("find resumable error: %v", err)
		}
		if resumable != nil {
			stored, loadErr := sessStore.LoadEvents(resumable.ID)
			if loadErr == nil {
				var loaded []agent.ConversationEvent
				hasAPI := false
				for _, se := range stored {
					ev, uErr := agent.UnmarshalConversationEvent(se.Payload)
					if uErr != nil {
						continue
					}
					if ev.IsAPIContent() {
						hasAPI = true
					}
					loaded = append(loaded, ev)
				}
				if hasAPI {
					sessionID = resumable.ID
					events = append(loaded, agent.ConversationEvent{
						Kind:    agent.EventSystemContext,
						Content: "[Note: The user started a new asksh invocation. Earlier messages are from a prior invocation.]",
					})
					viewStart = len(events)
					resumeNotice = fmt.Sprintf(
						"  Continuing previous session (last active %s ago) — type /new to start fresh",
						formatHumanAgo(time.Since(resumable.UpdatedAt)),
					)
					if rawTracker, ok, _ := sessStore.GetMetadata(sessionID, "file_tracker"); ok && rawTracker != "" {
						_ = tracker.UnmarshalJSON([]byte(rawTracker))
					}
				}
			}
		}
	}

	if sessionID == "" {
		sessionID = fmt.Sprintf("sess_%d", time.Now().UnixNano())
		if _, err := sessStore.CreateSession(sessionID, cwd, vcsRoot); err != nil {
			return fmt.Errorf("creating session: %w", err)
		}
	}

	snapshotStore := tools.NewSnapshotStore(filepath.Join(paths.SnapshotsDir(), sessionID))

	amb := telemetry.Collect(cwd, vcsRoot)
	var recentCommands, lastFailure string
	if recent, recErr := sessStore.RecentShellEvents(cwd, vcsRoot, 10); recErr != nil {
		logger.Printf("recent shell events error: %v", recErr)
	} else {
		recentCommands = session.FormatRecentShellEvents(recent)
	}
	if failed, failErr := sessStore.LastFailedShellEvent(cwd, vcsRoot); failErr != nil {
		logger.Printf("last failed shell event error: %v", failErr)
	} else if failed != nil {
		lastFailure = session.FormatRecentShellEvents([]session.ShellEvent{*failed})
	}

	sysCWD := ""
	if cfg.Opening.ShouldSendCWD() {
		sysCWD = cwd
	}
	sysCtx := llm.SystemContext{
		Date:           time.Now().Format("January 2, 2006"),
		OS:             runtime.GOOS,
		Shell:          userShell,
		CWD:            sysCWD,
		LastCommand:    lastCmd,
		RecentCommands: recentCommands,
		LastFailure:    lastFailure,
		AmbientContext: amb.Format(),
		CurrentBuffer:  buffer,
		Skills:         skillSummaries,
		SkillsOverflow: skillOverflow,
	}

	initialPrompt := strings.TrimSpace(strings.Join(pos, " "))
	if initialPrompt == "" && strings.TrimSpace(buffer) != "" {
		initialPrompt = buildBufferAssistPrompt(buffer)
	}
	if pipeMode {
		res, err := headless.Run(context.Background(), headless.Options{
			Prompt:        initialPrompt,
			StdinText:     stdinText,
			Model:         model,
			WorkingDir:    cwd,
			VCSRoot:       vcsRoot,
			UserShell:     userShell,
			Execute:       execMode,
			JSONOutput:    jsonOut,
			Yolo:          cfg.Yolo,
			Config:        cfg,
			Permissions:   permResolver,
			Skills:        skillReg,
			LLMClient:     llm.NewClient(),
			SystemContext: sysCtx,
			HistoryStore:  histStore,
			SessionStore:  sessStore,
			SessionID:     sessionID,
			FileTracker:   tracker,
			SnapshotStore: snapshotStore,
		})
		if err != nil {
			return err
		}
		out, err := headless.FormatOutput(res, jsonOut)
		if err != nil {
			return err
		}
		if out != "" {
			if strings.HasSuffix(out, "\n") {
				_, _ = fmt.Fprint(stdout, out)
			} else {
				_, _ = fmt.Fprintln(stdout, out)
			}
		}
		return nil
	}

	fsm := agent.NewFSM(cfg, permResolver, skillReg, cwd, vcsRoot, globalPerm, events, viewStart)

	checker := updater.NewChecker(paths.UpdateCheckFile())
	cachedUpdate, needsRefresh := checker.CachedCheck(version)
	var updateNotice *tui.UpdateNotice
	if cachedUpdate.Available() {
		updateNotice = &tui.UpdateNotice{
			Current: cachedUpdate.Current,
			Latest:  cachedUpdate.Latest,
		}
	}
	var checkUpdate func(context.Context) *tui.UpdateNotice
	if needsRefresh {
		checkUpdate = func(ctx context.Context) *tui.UpdateNotice {
			info, err := checker.Refresh(ctx, version)
			if err != nil {
				logger.Printf("update check error: %v", err)
				return nil
			}
			if !info.Available() {
				return nil
			}
			return &tui.UpdateNotice{
				Current: info.Current,
				Latest:  info.Latest,
			}
		}
	}

	deps := tui.Deps{
		ConfigPath:    configPath,
		SessionID:     sessionID,
		ResumeNotice:  resumeNotice,
		InitialPrompt: initialPrompt,
		LLMClient:     llm.NewClient(),
		SystemContext: sysCtx,
		HistoryStore:  histStore,
		SessionStore:  sessStore,
		FileTracker:   tracker,
		SnapshotStore: snapshotStore,
		UserShell:     userShell,
		ResolvedAuthor: func(ctx context.Context, modelName string) (config.ResolvedEndpoint, string, error) {
			resolved := cfg.ResolveModel(modelName)
			key, err := resolved.APIKey.Resolve(ctx)
			if err != nil {
				return config.ResolvedEndpoint{}, "", err
			}
			return resolved, key, nil
		},
		UpdateNotice: updateNotice,
		CheckUpdate:  checkUpdate,
	}

	fmt.Println()
	res, err := tui.Run(fsm, deps)
	if err != nil {
		return err
	}

	emitShellResult(res, hook)
	return nil
}

func buildBufferAssistPrompt(buffer string) string {
	return fmt.Sprintf(
		"Complete, improve, or explain the current shell command buffer (`%s`) and provide the resulting command via `suggest_command`.",
		strings.TrimSpace(buffer),
	)
}

func emitShellResult(res tui.Result, hook bool) {
	if hook {
		switch res.Kind {
		case tui.ExitExecute:
			fmt.Fprintln(os.Stderr, shellinit.DirectiveExecute+res.Command)
		case tui.ExitInsert:
			fmt.Fprintln(os.Stderr, shellinit.DirectiveInsert+res.Command)
		default:
			fmt.Fprintln(os.Stderr, shellinit.DirectiveCancel)
		}
		return
	}

	if res.Kind == tui.ExitExecute || res.Kind == tui.ExitInsert {
		fmt.Println(res.Command)
	}
}

func resolvePipeInput(pipeFlag, execFlag, jsonFlag, hook bool, stdin *os.File) (bool, string, error) {
	stdinIsTTY := isCharDevice(stdin)
	pipeMode := pipeFlag || execFlag || jsonFlag || (!hook && !stdinIsTTY)
	if hook || stdinIsTTY || stdin == nil {
		return pipeMode, "", nil
	}
	limited := io.LimitReader(stdin, maxPipeStdinBytes+4)
	rawStdin, err := io.ReadAll(limited)
	if err != nil {
		return false, "", fmt.Errorf("reading stdin: %w", err)
	}
	return pipeMode, string(rawStdin), nil
}

func isCharDevice(f *os.File) bool {
	if f == nil {
		return true
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func detectShell() string {
	for _, envName := range []string{"ASKSH_SHELL", "SHELL"} {
		val := strings.TrimSpace(os.Getenv(envName))
		if val == "" {
			continue
		}
		base := strings.TrimPrefix(filepath.Base(val), "-")
		base = strings.ToLower(base)
		if base != "" {
			return base
		}
	}
	return "sh"
}

func formatHumanAgo(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", max(1, int(d.Seconds())))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh", int(d.Hours()))
}

func setupLogger(verbose bool) (*log.Logger, func()) {
	if !verbose && os.Getenv("ASKSH_LOG") == "" {
		return log.New(io.Discard, "", 0), func() {}
	}
	logPath := paths.LogFile()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return log.New(io.Discard, "", 0), func() {}
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return log.New(io.Discard, "", 0), func() {}
	}
	return log.New(f, "asksh: ", log.LstdFlags), func() { _ = f.Close() }
}
