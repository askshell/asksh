package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/copilotauth"
	"github.com/rselbach/asksh/internal/daemon"
	"github.com/rselbach/asksh/internal/headless"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/memory"
	"github.com/rselbach/asksh/internal/paths"
	"github.com/rselbach/asksh/internal/runbook"
	"github.com/rselbach/asksh/internal/sandbox"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/tools"
	"github.com/rselbach/asksh/internal/updater"
	"github.com/stretchr/testify/require"
)

func TestWriteSetupSuccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgPath := filepath.Join(home, ".config", "asksh", "config.toml")

	tests := map[string]struct {
		userShell     string
		showShellHint bool
		want          string
	}{
		"shows shell hook hint by default": {
			userShell:     "zsh",
			showShellHint: true,
			want: "✓ Saved ~/.config/asksh/config.toml\n\n" +
				"To bind `?` at an empty prompt in zsh, add this to ~/.zshrc:\n" +
				"  eval \"$(asksh init zsh)\"\n",
		},
		"suppresses shell hook hint when run from installer": {
			userShell:     "zsh",
			showShellHint: false,
			want:          "✓ Saved ~/.config/asksh/config.toml\n",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var buf bytes.Buffer
			writeSetupSuccess(&buf, cfgPath, tc.userShell, tc.showShellHint)
			r.Equal(tc.want, buf.String())
		})
	}
}

func TestWriteUpdateResult(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	execPath := filepath.Join(home, ".local", "bin", "asksh")

	tests := map[string]struct {
		res  updater.Result
		want string
	}{
		"already latest": {
			res: updater.Result{
				Previous:      "0.2.0",
				Updated:       "0.2.0",
				AlreadyLatest: true,
			},
			want: "asksh v0.2.0 is already up to date.\n",
		},
		"updated from release": {
			res: updater.Result{
				Previous: "0.1.0",
				Updated:  "0.2.0",
				ExecPath: execPath,
			},
			want: "✓ Updated asksh v0.1.0 → v0.2.0 (~/.local/bin/asksh)\n",
		},
		"installed from dev build": {
			res: updater.Result{
				Previous: "0.0.0-abc1234",
				Updated:  "0.2.0",
				ExecPath: execPath,
			},
			want: "✓ Installed asksh v0.2.0 (~/.local/bin/asksh)\n",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var buf bytes.Buffer
			writeUpdateResult(&buf, tc.res)
			r.Equal(tc.want, buf.String())
		})
	}
}

func TestRunUpdateRejectsExtraArgs(t *testing.T) {
	tests := map[string]struct {
		args []string
	}{
		"positional arg": {args: []string{"v0.2.0"}},
		"unknown flag":   {args: []string{"--channel", "beta"}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			err := runUpdate(tc.args)
			r.Error(err)
			r.Equal("usage: asksh update", err.Error())
		})
	}
}

func TestRunDiffAndUndoSubcommands(t *testing.T) {
	r := require.New(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	work := t.TempDir()
	notePath := filepath.Join(work, "study-notes.txt")
	r.NoError(os.WriteFile(notePath, []byte("Troy Barnes\nAbed Nadir\n"), 0o600))

	snapDir := filepath.Join(home, "data", "snapshots", "sess_greendale")
	store := tools.NewSnapshotStore(snapDir)
	tracker := tools.NewFileReadTracker()
	r.False(tools.ReadFile(notePath, 0, 100, tracker).IsError)
	r.False(tools.EditFile(notePath, "Abed Nadir", "Jeff Winger", false, tracker, store).IsError)

	// Diff against latest snapshot session.
	var diffOut bytes.Buffer
	r.NoError(runDiff(nil, &diffOut))
	r.Contains(diffOut.String(), "-Abed Nadir")
	r.Contains(diffOut.String(), "+Jeff Winger")

	// Undo single file with explicit session.
	var undoOut bytes.Buffer
	r.NoError(runUndo([]string{"--session", "sess_greendale", "--file", notePath}, &undoOut))
	r.Contains(undoOut.String(), "Restored")

	restored, err := os.ReadFile(notePath)
	r.NoError(err)
	r.Equal("Troy Barnes\nAbed Nadir\n", string(restored))

	// Explicit missing session fails cleanly.
	r.Error(runUndo([]string{"--session", "sess_missing"}, &bytes.Buffer{}))
}

func TestRunSessionsSearchAndExportSubcommands(t *testing.T) {
	r := require.New(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	sessStore, err := session.Open(filepath.Join(home, "data", "sessions.db"))
	r.NoError(err)

	_, err = sessStore.CreateSession("sess_active", "/tmp/greendale", "")
	r.NoError(err)
	_, err = sessStore.CreateSession("sess_archived", "/tmp/greendale", "")
	r.NoError(err)
	r.NoError(sessStore.Archive("sess_archived"))

	for _, ev := range []agent.ConversationEvent{
		{Kind: agent.EventUserMessage, Content: "find paintball rules"},
		{Kind: agent.EventToolCall, ToolID: "tc_1", ToolName: "suggest_command", ToolArgs: `{"command":"grep -rn paintball .","danger":"low","confidence":"high"}`},
	} {
		payload, mErr := ev.MarshalPayload()
		r.NoError(mErr)
		r.NoError(sessStore.AppendEvent("sess_active", string(ev.Kind), payload))
	}

	evArch, err := (agent.ConversationEvent{Kind: agent.EventUserMessage, Content: "archived blanket fort plan"}).MarshalPayload()
	r.NoError(err)
	r.NoError(sessStore.AppendEvent("sess_archived", string(agent.EventUserMessage), evArch))
	r.NoError(sessStore.Close())

	// sessions without --all hides archived; with --all includes archived.
	var sessOut bytes.Buffer
	r.NoError(runSessions([]string{"--limit", "10"}, &sessOut))
	r.Contains(sessOut.String(), "sess_active")
	r.NotContains(sessOut.String(), "sess_archived")

	sessOut.Reset()
	r.NoError(runSessions([]string{"--all"}, &sessOut))
	r.Contains(sessOut.String(), "sess_active")
	r.Contains(sessOut.String(), "sess_archived")
	r.Contains(sessOut.String(), "[archived]")

	// search supports interspersed --limit after positional query.
	var searchOut bytes.Buffer
	r.NoError(runSearch([]string{"paintball", "--limit", "5"}, &searchOut))
	r.Contains(searchOut.String(), "sess_active")
	r.Contains(searchOut.String(), "paintball")

	// export supports both md and sh with interspersed --format.
	var expMD bytes.Buffer
	r.NoError(runExport([]string{"sess_active", "--format", "md"}, &expMD))
	r.Contains(expMD.String(), "# Session sess_active")
	r.Contains(expMD.String(), "grep -rn paintball .")

	var expSH bytes.Buffer
	r.NoError(runExport([]string{"--format", "sh", "sess_active"}, &expSH))
	r.Contains(expSH.String(), "#!/usr/bin/env bash")
	r.Contains(expSH.String(), "grep -rn paintball .")

	r.Error(runExport([]string{"sess_active", "--format", "xml"}, &bytes.Buffer{}))
	r.Error(runSearch(nil, &bytes.Buffer{}))
}

func TestResolvePipeInputAndHeadlessCLI(t *testing.T) {
	r := require.New(t)

	// Non-TTY stdin triggers pipe mode unless --hook is true.
	pipeFile := filepath.Join(t.TempDir(), "stdin.txt")
	oversized := strings.Repeat("a", maxPipeStdinBytes+100)
	r.NoError(os.WriteFile(pipeFile, []byte(oversized), 0o600))

	f, err := os.Open(pipeFile)
	r.NoError(err)
	defer func() {
		_ = f.Close()
	}()

	isPipe, text, err := resolvePipeInput(false, false, false, false, f)
	r.NoError(err)
	r.True(isPipe)
	r.Len(text, maxPipeStdinBytes+4)

	_, err = f.Seek(0, io.SeekStart)
	r.NoError(err)
	isPipeHook, hookText, err := resolvePipeInput(false, false, false, true, f)
	r.NoError(err)
	r.False(isPipeHook)
	r.Empty(hookText)

	// End-to-end runInlineWithIO with piped stdin, --json, and --exec.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch mode {
		case "danger":
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"rm -rf ./greendale\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		default:
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Counting lines.\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c2\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"printf 'pop pop'\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	// Piped stdin (non-TTY) auto-enables pipe mode and emits --json output.
	stdinPath := filepath.Join(t.TempDir(), "piped.log")
	r.NoError(os.WriteFile(stdinPath, []byte("ERROR Troy dropped the beaker\n"), 0o600))
	inFile, err := os.Open(stdinPath)
	r.NoError(err)
	defer func() {
		_ = inFile.Close()
	}()

	var jsonBuf bytes.Buffer
	r.NoError(runInlineWithIO([]string{
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "abed-model",
		"--json",
		"summarize",
	}, inFile, &jsonBuf))

	var decoded headless.Result
	r.NoError(json.Unmarshal(jsonBuf.Bytes(), &decoded))
	r.Equal("printf 'pop pop'", decoded.Command)
	r.Equal("low", decoded.Danger)
	r.False(decoded.Executed)

	// -x executes low-danger command and writes stdout.
	_, err = inFile.Seek(0, io.SeekStart)
	r.NoError(err)
	var execBuf bytes.Buffer
	r.NoError(runInlineWithIO([]string{
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "abed-model",
		"-x",
		"run it",
	}, inFile, &execBuf))
	r.Equal("pop pop\n", execBuf.String())

	// -x refuses AST-escalated high-danger command without --yolo.
	mode = "danger"
	_, err = inFile.Seek(0, io.SeekStart)
	r.NoError(err)
	err = runInlineWithIO([]string{
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "abed-model",
		"-x",
		"wipe it",
	}, inFile, &bytes.Buffer{})
	r.Error(err)
	r.Contains(err.Error(), "refusing to execute high-danger command")
}

func TestRunRecordAndFixSubcommands(t *testing.T) {
	r := require.New(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	repoDir := filepath.Join(home, "greendale-repo")
	r.NoError(os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("ref: refs/heads/rselbach/study-room\n"), 0o600))
	t.Chdir(repoDir)

	devNull, err := os.Open(os.DevNull)
	r.NoError(err)
	defer func() {
		_ = devNull.Close()
	}()

	// Before any failure is recorded, asksh fix prints a clean message.
	var emptyOut bytes.Buffer
	r.NoError(runFixWithIO([]string{"--last"}, devNull, &emptyOut))
	r.Contains(emptyOut.String(), "No failed command recorded.")

	// Record a failed command and a later successful command via asksh record.
	r.NoError(runRecord([]string{
		"--shell", "zsh",
		"--exit", "2",
		"--duration", "420",
		"--cmd", "go test ./studyroom",
		"--stderr", "undefined: TroyBarnes",
	}))
	r.NoError(runRecord([]string{
		"--shell", "zsh",
		"--exit", "0",
		"--duration", "18",
		"--cmd", "git status",
	}))
	// Blank command is ignored cleanly.
	r.NoError(runRecord([]string{"--shell", "zsh", "--exit", "0", "--cmd", "   "}))

	sessStore, err := session.Open(filepath.Join(home, "data", "sessions.db"))
	r.NoError(err)
	recent, err := sessStore.RecentShellEvents(repoDir, repoDir, 10)
	r.NoError(err)
	r.Len(recent, 2)
	r.Equal("git status", recent[0].Command)
	r.Contains(recent[0].ContextJSON, "rselbach/study-room")
	r.Equal("go test ./studyroom", recent[1].Command)
	r.NoError(sessStore.Close())

	// asksh fix --last sends diagnosis prompt & telemetry context to LLM.
	var seenSystem, seenUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, readErr := io.ReadAll(req.Body)
		r.NoError(readErr)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		r.NoError(json.Unmarshal(raw, &body))
		for _, m := range body.Messages {
			switch m.Role {
			case "system":
				seenSystem = m.Content
			case "user":
				seenUser = m.Content
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"TroyBarnes is in package community.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_fix\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"go test ./...\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var fixOut bytes.Buffer
	r.NoError(runFixWithIO([]string{
		"--last",
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "abed-model",
		"--json",
	}, devNull, &fixOut))

	r.Contains(seenSystem, "Ambient context:")
	r.Contains(seenSystem, "vcs=git(rselbach/study-room)")
	r.Contains(seenSystem, "Recent commands:")
	r.Contains(seenSystem, "Last failure:")
	r.Contains(seenUser, "go test ./studyroom")
	r.Contains(seenUser, "exit code 2")
	r.Contains(seenUser, "undefined: TroyBarnes")

	var decoded headless.Result
	r.NoError(json.Unmarshal(fixOut.Bytes(), &decoded))
	r.Equal("go test ./...", decoded.Command)
}

func TestRunInlineBufferFlagAndTelemetryContext(t *testing.T) {
	r := require.New(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	workDir := filepath.Join(home, "greendale-study")
	r.NoError(os.MkdirAll(filepath.Join(workDir, ".git"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(workDir, ".git", "HEAD"), []byte("ref: refs/heads/rselbach/paintball\n"), 0o600))
	t.Chdir(workDir)

	r.NoError(runRecord([]string{
		"--shell", "zsh",
		"--exit", "1",
		"--duration", "55",
		"--cmd", "awk '{print $1}' missing.txt",
		"--stderr", "cannot open file missing.txt",
	}))

	var seenSystem, seenUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, readErr := io.ReadAll(req.Body)
		r.NoError(readErr)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		r.NoError(json.Unmarshal(raw, &body))
		for _, m := range body.Messages {
			switch m.Role {
			case "system":
				seenSystem = m.Content
			case "user":
				seenUser = m.Content
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_buf\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"awk '{print $1}' rosters.txt\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	devNull, err := os.Open(os.DevNull)
	r.NoError(err)
	defer func() {
		_ = devNull.Close()
	}()

	var out bytes.Buffer
	r.NoError(runInlineWithIO([]string{
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "abed-model",
		"--buffer", "awk '{print $1}' ",
		"--json",
	}, devNull, &out))

	r.Contains(seenSystem, "Mid-buffer mode:")
	r.Contains(seenSystem, "Current shell buffer: awk '{print $1}' ")
	r.Contains(seenSystem, "vcs=git(rselbach/paintball)")
	r.Contains(seenSystem, "Recent commands:")
	r.Contains(seenSystem, "Last failure:")
	r.Contains(seenUser, "awk '{print $1}'")
	r.Contains(seenUser, "suggest_command")

	var decoded headless.Result
	r.NoError(json.Unmarshal(out.Bytes(), &decoded))
	r.Equal("awk '{print $1}' rosters.txt", decoded.Command)
}

func TestRunRunbooksMemoryAndStatsSubcommands(t *testing.T) {
	r := require.New(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	work := filepath.Join(home, "greendale-repo")
	r.NoError(os.MkdirAll(filepath.Join(work, ".git"), 0o755))
	t.Chdir(work)

	// Save a parameterized runbook in the project directory.
	_, err := runbook.Save(paths.ProjectRunbooksDir(work), runbook.Runbook{
		Name:        "greet-student",
		Description: "Greet a Greendale student",
		Params: []runbook.ParamDef{
			{Name: "student", Required: true},
		},
		Steps: []runbook.StepDef{
			{Title: "Say hello", Command: "echo hello {{student}} | tee greeting.txt", Verify: "true"},
		},
	})
	r.NoError(err)

	var listOut bytes.Buffer
	r.NoError(runRunbooks(nil, &listOut))
	r.Contains(listOut.String(), "greet-student")
	r.Contains(listOut.String(), "1 steps")

	devNull, err := os.Open(os.DevNull)
	r.NoError(err)
	defer func() {
		_ = devNull.Close()
	}()

	// Non-interactive run without --yolo rejects approval safely.
	r.Error(runRunbook([]string{"greet-student", "student=Troy Barnes"}, devNull, &bytes.Buffer{}))

	// With --yolo runs deterministically and substitutes safely.
	var runOut bytes.Buffer
	r.NoError(runRunbook([]string{"greet-student", "student=Troy Barnes", "--yolo"}, devNull, &runOut))
	r.Contains(runOut.String(), "✓ Say hello")
	r.Contains(runOut.String(), "hello Troy Barnes")

	// Missing required param or unknown runbook fails cleanly.
	r.Error(runRunbook([]string{"greet-student", "--yolo"}, devNull, &bytes.Buffer{}))
	r.Error(runRunbook([]string{"nonexistent", "--yolo"}, devNull, &bytes.Buffer{}))

	// Memory set/list/rm (project + global).
	var memOut bytes.Buffer
	r.NoError(runMemory([]string{"set", "build_cmd", "go", "test", "./..."}, &memOut))
	r.Contains(memOut.String(), "Saved project memory")

	memOut.Reset()
	r.NoError(runMemory([]string{"set", "--global", "editor", "nvim"}, &memOut))
	r.Contains(memOut.String(), "Saved global memory")

	memOut.Reset()
	r.NoError(runMemory([]string{"list"}, &memOut))
	r.Contains(memOut.String(), "[project] build_cmd = go test ./...")
	r.Contains(memOut.String(), "[global] editor = nvim")

	memOut.Reset()
	r.NoError(runMemory([]string{"rm", "build_cmd"}, &memOut))
	r.Contains(memOut.String(), "Removed project memory")

	// Stats subcommand reports per-session and all-time usage.
	sessStore, err := session.Open(paths.SessionsDBPath())
	r.NoError(err)
	r.NoError(sessStore.RecordUsage(session.UsageRecord{
		SessionID:        "sess_stats_1",
		Model:            "gpt-4o-mini",
		Provider:         "openai",
		PromptTokens:     400,
		CompletionTokens: 100,
		CachedTokens:     50,
		CostUSD:          0.0012,
	}))
	r.NoError(sessStore.RecordUsage(session.UsageRecord{
		SessionID:        "sess_stats_2",
		Model:            "claude-sonnet-4",
		Provider:         "anthropic",
		PromptTokens:     600,
		CompletionTokens: 200,
		CostUSD:          0.0048,
	}))
	r.NoError(sessStore.Close())

	var statsOut bytes.Buffer
	r.NoError(runStats([]string{"--session", "sess_stats_1"}, &statsOut))
	r.Contains(statsOut.String(), "Session sess_stats_1")
	r.Contains(statsOut.String(), "Total tokens:      500")
	r.Contains(statsOut.String(), "$0.0012")

	statsOut.Reset()
	r.NoError(runStats(nil, &statsOut))
	r.Contains(statsOut.String(), "All sessions")
	r.Contains(statsOut.String(), "Total tokens:      1300")
	r.Contains(statsOut.String(), "$0.0060")
}

func TestRunInlineInjectsMemoryAndToleratesFailingMCP(t *testing.T) {
	r := require.New(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))

	work := filepath.Join(home, "greendale-app")
	r.NoError(os.MkdirAll(filepath.Join(work, ".git"), 0o755))
	t.Chdir(work)

	// Persist a project memory entry.
	memStore, err := memory.Load(paths.ProjectMemoryFile(work), paths.GlobalMemoryFile())
	r.NoError(err)
	r.NoError(memStore.Set(paths.ProjectMemoryFile(work), "deploy_target", "fly-greendale"))

	// Write config with a broken MCP server to verify clean warning without aborting.
	cfgPath := filepath.Join(home, "cfg", "config.toml")
	r.NoError(os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	r.NoError(os.WriteFile(cfgPath, []byte(`
[[mcp_servers]]
name = "broken-city-college"
transport = "http"
url = "http://127.0.0.1:1/unreachable"
`), 0o600))

	var seenSystem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		for _, m := range body.Messages {
			if m.Role == "system" {
				seenSystem = m.Content
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"fly status\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	devNull, err := os.Open(os.DevNull)
	r.NoError(err)
	defer func() {
		_ = devNull.Close()
	}()

	var out bytes.Buffer
	r.NoError(runInlineWithIO([]string{
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "troy-model",
		"--config", cfgPath,
		"-p",
		"check deploy",
	}, devNull, &out))

	r.Contains(seenSystem, "Procedural memory:")
	r.Contains(seenSystem, "deploy_target: fly-greendale")
	r.Equal("fly status\n", out.String())
}

func TestRunDryRunAndTargetFlags(t *testing.T) {
	r := require.New(t)
	work := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(work, "roster.txt"), []byte("Troy Barnes\n"), 0o600))

	// dry-run executes command with flags (like -f) without mutating source workspace.
	var dryOut bytes.Buffer
	r.NoError(runDryRun([]string{"--dir", work, "rm", "-f", "roster.txt"}, &dryOut))
	r.Contains(dryOut.String(), "Command:        rm -f roster.txt")
	r.Contains(dryOut.String(), "Exit code:      0")
	r.Contains(dryOut.String(), "Modified files: roster.txt")

	_, statErr := os.Stat(filepath.Join(work, "roster.txt"))
	r.NoError(statErr)

	// dry-run --json emits structured DryRunResult.
	var dryJSON bytes.Buffer
	r.NoError(runDryRun([]string{"--dir", work, "--json", "echo pop pop"}, &dryJSON))
	var parsed sandbox.DryRunResult
	r.NoError(json.Unmarshal(dryJSON.Bytes(), &parsed))
	r.Equal(0, parsed.ExitCode)
	r.Contains(parsed.Stdout, "pop pop")

	r.Error(runDryRun(nil, &bytes.Buffer{}))

	// --target validation and propagation on runInlineWithIO and fix.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ASKSH_CONFIG_DIR", filepath.Join(home, "cfg"))
	t.Setenv("ASKSH_DATA_DIR", filepath.Join(home, "data"))
	t.Chdir(work)

	var seenSystem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		for _, m := range body.Messages {
			if m.Role == "system" {
				seenSystem = m.Content
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"docker ps\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	devNull, err := os.Open(os.DevNull)
	r.NoError(err)
	defer func() { _ = devNull.Close() }()

	// Record a failed command so asksh fix --last --target exercises stripFixLastFlag.
	r.NoError(runRecord([]string{"--shell", "zsh", "--exit", "1", "--cmd", "false"}))

	var fixOut bytes.Buffer
	r.NoError(runFixWithIO([]string{
		"--last",
		"--target", "ssh://troy@greendale.edu?env=prod",
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "abed-model",
		"-p",
	}, devNull, &fixOut))
	r.Contains(seenSystem, "Target: ssh://troy@greendale.edu?env=prod")
	r.Equal("docker ps\n", fixOut.String())

	// Invalid --target URI returns error cleanly.
	r.Error(runInlineWithIO([]string{
		"--base-url", srv.URL + "/v1",
		"--api-key", "test-key",
		"--model", "abed-model",
		"--target", "ftp://invalid",
		"-p", "hi",
	}, devNull, &bytes.Buffer{}))
}

func TestDaemonRecordPromptBGWatchAndJobs(t *testing.T) {
	r := require.New(t)
	shortDir, err := os.MkdirTemp("/tmp", "asksh-cli-*")
	r.NoError(err)
	t.Cleanup(func() {
		_ = os.RemoveAll(shortDir)
	})

	cfgDir := filepath.Join(shortDir, "cfg")
	dataDir := filepath.Join(shortDir, "data")
	workDir := filepath.Join(shortDir, "repo")
	r.NoError(os.MkdirAll(cfgDir, 0o755))
	r.NoError(os.MkdirAll(workDir, 0o755))

	t.Setenv("HOME", shortDir)
	t.Setenv("ASKSH_CONFIG_DIR", cfgDir)
	t.Setenv("ASKSH_DATA_DIR", dataDir)
	t.Chdir(workDir)

	// When daemon is down, status reports stopped, prompt is empty, stop is idempotent, and record falls back to SQLite.
	var statusBuf bytes.Buffer
	r.NoError(runDaemon([]string{"status"}, &statusBuf))
	r.Contains(statusBuf.String(), "stopped")

	var promptBuf bytes.Buffer
	r.NoError(runPrompt(nil, &promptBuf))
	r.Empty(promptBuf.String())

	var stopBuf bytes.Buffer
	r.NoError(runDaemon([]string{"stop"}, &stopBuf))
	r.Contains(stopBuf.String(), "not running")

	r.NoError(runRecord([]string{"--shell", "zsh", "--exit", "0", "--cmd", "echo fallback-sqlite"}))

	// Mock LLM server for BG and Watch diagnosis jobs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Greendale study room checked.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_bg\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"echo diagnosed\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	t.Setenv("ASKSH_BASE_URL", srv.URL+"/v1")
	t.Setenv("ASKSH_API_KEY", "test-key")
	t.Setenv("ASKSH_MODEL", "troy-model")

	// Start askshd server using the production wiring (single session.Store, PID file, RunBG, DiagnoseWatch).
	sessStore, err := session.Open(paths.SessionsDBPath())
	r.NoError(err)
	defer func() {
		_ = sessStore.Close()
	}()

	dSrv, err := daemon.NewServer(newDaemonOptions(sessStore))
	r.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- dSrv.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = dSrv.Close()
		<-serveDone
	})

	// Running status shows running daemon.
	statusBuf.Reset()
	r.NoError(runDaemon([]string{"status"}, &statusBuf))
	r.Contains(statusBuf.String(), "running")

	// asksh record now sends telemetry through the daemon socket into the single SQLite store.
	r.NoError(runRecord([]string{"--shell", "zsh", "--exit", "0", "--cmd", "echo via-daemon"}))
	recent, err := sessStore.RecentShellEvents(workDir, "", 10)
	r.NoError(err)
	r.Len(recent, 2)
	r.Equal("echo via-daemon", recent[0].Command)
	r.Equal("echo fallback-sqlite", recent[1].Command)

	// asksh bg queues background job wired to headless.Run.
	var bgBuf bytes.Buffer
	r.NoError(runBG([]string{"inspect", "study", "room"}, &bgBuf))
	r.Contains(bgBuf.String(), "Started background job ")

	// asksh watch starts watch job with --on-fail.
	var watchBuf bytes.Buffer
	r.NoError(runWatch([]string{"--cmd", "echo watch-fail >&2; exit 2", "--interval", "1s", "--on-fail", "explain watch failure"}, &watchBuf))
	r.Contains(watchBuf.String(), "Started watch job ")

	// Wait for BG job completion and watch diagnosis.
	client := daemon.NewClient(paths.DaemonSocketPath())
	defer client.Close()

	var bgID, watchID string
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		jobs, listErr := client.ListJobs(t.Context())
		if listErr == nil && len(jobs) == 2 {
			var bgDone, watchDiag bool
			for _, j := range jobs {
				if j.Kind == daemon.JobBG && j.Status == daemon.JobDone {
					bgID = j.ID
					bgDone = true
				}
				if j.Kind == daemon.JobWatch && j.Diagnosis != "" {
					watchID = j.ID
					watchDiag = true
				}
			}
			if bgDone && watchDiag {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	r.NotEmpty(bgID)
	r.NotEmpty(watchID)

	// asksh prompt reports the active watch + alert badge.
	promptBuf.Reset()
	r.NoError(runPrompt(nil, &promptBuf))
	r.Contains(promptBuf.String(), "[asksh: 1 watch, 1 alert]")

	// asksh jobs list, logs, and cancel.
	var jobsOut bytes.Buffer
	r.NoError(runJobs([]string{"list"}, &jobsOut))
	r.Contains(jobsOut.String(), bgID)
	r.Contains(jobsOut.String(), watchID)

	var logsOut bytes.Buffer
	r.NoError(runJobs([]string{"logs", bgID}, &logsOut))
	r.Contains(logsOut.String(), "Greendale study room checked.")
	r.Contains(logsOut.String(), "echo diagnosed")

	var watchLogs bytes.Buffer
	r.NoError(runJobs([]string{"logs", watchID}, &watchLogs))
	r.Contains(watchLogs.String(), "Diagnosis:")
	r.Contains(watchLogs.String(), "Greendale study room checked.")

	var cancelOut bytes.Buffer
	r.NoError(runJobs([]string{"cancel", watchID}, &cancelOut))
	r.Contains(cancelOut.String(), "Cancelled job "+watchID)
}

func TestRunAuthCopilot(t *testing.T) {
	r := require.New(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/login/device/code":
			_, _ = fmt.Fprint(w, `{"device_code":"dc-greendale","user_code":"ABED-4242","verification_uri":"https://github.com/login/device","expires_in":60,"interval":1}`)
		case "/login/oauth/access_token":
			_, _ = fmt.Fprint(w, `{"access_token":"gho_greendale_oauth"}`)
		case "/copilot_internal/v2/token":
			r.Equal("token gho_greendale_oauth", req.Header.Get("Authorization"))
			_, _ = fmt.Fprintf(w, `{"token":"tid=copilot_session","expires_at":%d,"endpoints":{"api":"https://api.githubcopilot.com"}}`, time.Now().Add(time.Hour).Unix())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	authPath := filepath.Join(t.TempDir(), "copilot_auth.json")
	store := copilotauth.NewStore(authPath).WithBaseURLs(srv.URL, srv.URL)

	var out bytes.Buffer
	r.NoError(runAuthWithStore([]string{"copilot", "--status"}, &out, store))
	r.Contains(out.String(), "Not signed in")

	out.Reset()
	r.NoError(runAuthWithStore([]string{"copilot"}, &out, store))
	r.Contains(out.String(), "ABED-4242")
	r.Contains(out.String(), "https://github.com/login/device")
	r.Contains(out.String(), "Signed in to GitHub Copilot (github.com)")

	out.Reset()
	r.NoError(runAuthWithStore([]string{"copilot", "--status"}, &out, store))
	r.Contains(out.String(), "Signed in to GitHub Copilot")
	r.Contains(out.String(), "Host:     github.com")
	r.Contains(out.String(), "https://api.githubcopilot.com")
	r.NotContains(out.String(), "gho_greendale_oauth")
	r.NotContains(out.String(), "tid=copilot_session")

	out.Reset()
	r.NoError(runAuthWithStore([]string{"copilot", "--logout"}, &out, store))
	r.Contains(out.String(), "Signed out of GitHub Copilot.")

	_, statErr := os.Stat(authPath)
	r.ErrorIs(statErr, os.ErrNotExist)
}

func TestRunInlineCopilotAllowsEmptyBaseURL(t *testing.T) {
	r := require.New(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.Equal("/chat/completions", req.URL.Path)
		r.Equal("Bearer tid=inline-session", req.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Greendale ls.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	workDir := filepath.Join(tmp, "work")
	r.NoError(os.MkdirAll(cfgDir, 0o755))
	r.NoError(os.MkdirAll(workDir, 0o755))
	r.NoError(os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("provider = \"copilot\"\nmodel = \"claude-sonnet-4\"\n"), 0o600))

	t.Setenv("HOME", tmp)
	t.Setenv("ASKSH_CONFIG_DIR", cfgDir)
	t.Setenv("ASKSH_DATA_DIR", dataDir)
	t.Chdir(workDir)

	store := copilotauth.NewDefaultStore()
	r.NoError(store.Save(copilotauth.AuthState{
		GitHubHost:   "github.com",
		OAuthToken:   "gho_inline",
		CopilotToken: "tid=inline-session",
		APIBaseURL:   srv.URL,
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}))

	var out bytes.Buffer
	err := runInlineWithIO([]string{"-p", "list files"}, os.Stdin, &out)
	r.NoError(err)
	r.Contains(out.String(), "Greendale ls.")
}
