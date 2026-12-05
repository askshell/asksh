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
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/paths"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/setup"
	"github.com/rselbach/asksh/internal/shellinit"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/tools"
	"github.com/rselbach/asksh/internal/tui"
	"github.com/rselbach/asksh/internal/updater"
)

var version = "0.2.0"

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
		}
	}
	return runInline(args)
}

func printUsage() {
	fmt.Println(`asksh - standalone shell command assistant

Usage:
  asksh [flags] [prompt...]        Launch the inline assistant
  asksh inline [flags] [prompt...] Launch the inline assistant
  asksh setup [--config path]      Run interactive configuration wizard
  asksh init <zsh|bash|fish>       Print shell keybinding integration
  asksh update                     Update asksh to the latest release
  asksh version                    Print version

Flags:
  --base-url string   OpenAI-compatible base URL (overrides config / ASKSH_BASE_URL)
  --api-key string    API key (overrides config / ASKSH_API_KEY)
  --model string      Model ID or alias (overrides config / ASKSH_MODEL)
  --config string     Path to config.toml
  --yolo              Auto-approve all tool calls without asking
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

func runInline(args []string) error {
	fs := flag.NewFlagSet("inline", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		hook       bool
		baseURL    string
		apiKey     string
		model      string
		configPath string
		yolo       bool
		verbose    bool
	)

	fs.BoolVar(&hook, "hook", false, "")
	fs.StringVar(&baseURL, "base-url", "", "")
	fs.StringVar(&apiKey, "api-key", "", "")
	fs.StringVar(&model, "model", "", "")
	fs.StringVar(&configPath, "config", "", "")
	fs.BoolVar(&yolo, "yolo", false, "")
	fs.BoolVar(&verbose, "verbose", false, "")
	fs.BoolVar(&verbose, "v", false, "")

	if err := fs.Parse(args); err != nil {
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

	if sessionID == "" {
		sessionID = fmt.Sprintf("sess_%d", time.Now().UnixNano())
		if _, err := sessStore.CreateSession(sessionID, cwd, vcsRoot); err != nil {
			return fmt.Errorf("creating session: %w", err)
		}
	}

	snapshotStore := tools.NewSnapshotStore(filepath.Join(paths.SnapshotsDir(), sessionID))
	fsm := agent.NewFSM(cfg, permResolver, skillReg, cwd, vcsRoot, globalPerm, events, viewStart)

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
		Skills:         skillSummaries,
		SkillsOverflow: skillOverflow,
	}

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

	initialPrompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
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
