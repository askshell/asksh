package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/sandbox"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/target"
	"github.com/rselbach/asksh/internal/tools"
	"github.com/stretchr/testify/require"
)

func runCommandsUntilIdleOrQuit(t *testing.T, m *Model, initial tea.Cmd) {
	t.Helper()
	msgCh := make(chan tea.Msg, 64)

	var dispatch func(cmd tea.Cmd)
	dispatch = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		go func() {
			msg := cmd()
			if msg == nil {
				return
			}
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					dispatch(sub)
				}
				return
			}
			msgCh <- msg
		}()
	}

	dispatch(initial)

	deadline := time.After(5 * time.Second)
	for m.fsm.State == agent.StateStreaming || m.fsm.State == agent.StateRunningTools {
		select {
		case msg := <-msgCh:
			if _, isQuit := msg.(tea.QuitMsg); isQuit {
				return
			}
			_, nextCmd := m.Update(msg)
			if _, isTick := msg.(spinnerTickMsg); isTick &&
				(m.fsm.State != agent.StateStreaming && m.fsm.State != agent.StateRunningTools) {
				continue
			}
			dispatch(nextCmd)
		case <-deadline:
			t.Fatalf("timed out waiting for E2E flow; state=%v events=%d", m.fsm.State, len(m.fsm.Events))
		}
	}
}

func TestE2EHistoryToolToSuggestedCommandAndSQLite(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	// Real native zsh history file.
	histPath := filepath.Join(tmp, ".zsh_history")
	r.NoError(os.WriteFile(histPath, []byte(
		": 1700000100:0;docker buildx build --platform linux/amd64 -t greendale/dean:v1 .\n",
	), 0o600))
	histStore := history.NewStore(histPath)

	// Allow ShellHistory via real permissions.toml.
	permPath := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permPath), 0o755))
	r.NoError(os.WriteFile(permPath, []byte("[permissions]\nallow = [\"ShellHistory\"]\n"), 0o600))
	perms, err := permissions.NewResolver(tmp, "")
	r.NoError(err)

	// Real SQLite session store.
	sessDB := filepath.Join(tmp, "sessions.db")
	sessStore, err := session.Open(sessDB)
	r.NoError(err)
	defer func() {
		r.NoError(sessStore.Close())
	}()
	_, err = sessStore.CreateSession("e2e-sess", tmp, "")
	r.NoError(err)

	// Mock OpenAI Chat Completions SSE server with 2 turns:
	// Turn 1 -> shell_history tool call
	// Turn 2 -> reads tool result and calls suggest_command
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)

		w.Header().Set("Content-Type", "text/event-stream")
		n := turn.Add(1)
		if n == 1 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Checking your history.\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_hist\",\"type\":\"function\",\"function\":{\"name\":\"shell_history\",\"arguments\":\"{\\\"query\\\":\\\"docker buildx\\\"}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		// Verify tool result from history store arrived in Turn 2 messages.
		lastMsg := body.Messages[len(body.Messages)-1]
		r.Equal("tool", lastMsg.Role)
		r.Contains(lastMsg.Content, "greendale/dean:v1")

		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Here is the arm64 build command:\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_cmd\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"docker buildx build --platform linux/amd64,linux/arm64 -t greendale/dean:v1 .\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "test-token"},
		Model:   "e2e-model",
	}

	fsm := agent.NewFSM(cfg, perms, skills.Discover("", ""), tmp, "", "", nil, 0)
	m := NewModel(fsm, Deps{
		Hook:          true,
		SessionID:     "e2e-sess",
		InitialPrompt: "rerun docker build for arm64",
		LLMClient:     llm.NewClient(),
		SystemContext: llm.SystemContext{OS: "darwin", Shell: "zsh"},
		HistoryStore:  histStore,
		SessionStore:  sessStore,
		FileTracker:   tools.NewFileReadTracker(),
		SnapshotStore: tools.NewSnapshotStore(filepath.Join(tmp, "snapshots")),
		UserShell:     "sh",
	})

	runCommandsUntilIdleOrQuit(t, m, m.Init())

	r.Equal(agent.StateIdle, m.fsm.State)
	sc, ok := m.fsm.LatestSuggestedCommand()
	r.True(ok)
	r.Equal("docker buildx build --platform linux/amd64,linux/arm64 -t greendale/dean:v1 .", sc.Command)

	// Enter executes the safe suggested command.
	_, quitCmd := m.Update(keySpecial(tea.KeyEnter))
	r.NotNil(quitCmd)
	r.Equal(agent.ExitExecute, m.Result().Kind)
	r.Equal(sc.Command, m.Result().Command)

	// Session events persisted cleanly to SQLite.
	persisted, err := sessStore.LoadEvents("e2e-sess")
	r.NoError(err)
	r.GreaterOrEqual(len(persisted), 5)
}

func TestE2ESlashDiffAndUndo(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	rosterPath := filepath.Join(tmp, "rosters.txt")
	original := "Troy Barnes\nAbed Nadir\n"
	r.NoError(os.WriteFile(rosterPath, []byte(original), 0o600))

	sessStore, err := session.Open(filepath.Join(tmp, "sessions.db"))
	r.NoError(err)
	defer func() {
		r.NoError(sessStore.Close())
	}()
	_, err = sessStore.CreateSession("sess-undo", tmp, "")
	r.NoError(err)

	tracker := tools.NewFileReadTracker()
	snapDir := filepath.Join(tmp, "snapshots", "sess-undo")
	snapshots := tools.NewSnapshotStore(snapDir)

	readOut := tools.ReadFile(rosterPath, 0, 100, tracker)
	r.False(readOut.IsError)
	editOut := tools.EditFile(rosterPath, "Abed Nadir", "Jeff Winger", false, tracker, snapshots)
	r.False(editOut.IsError)

	fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, tmp, "", "", nil, 0)
	m := NewModel(fsm, Deps{
		SessionID:     "sess-undo",
		SessionStore:  sessStore,
		FileTracker:   tracker,
		SnapshotStore: snapshots,
	})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// /diff displays unified diff for modified snapshot.
	m.ed.SetValue("/diff")
	m.Update(keySpecial(tea.KeyEnter))
	view := m.View().Content
	r.Contains(view, "-Abed Nadir")
	r.Contains(view, "+Jeff Winger")

	// /undo restores original contents and keeps FileTracker fresh.
	m.ed.SetValue("/undo")
	m.Update(keySpecial(tea.KeyEnter))

	restoredData, err := os.ReadFile(rosterPath)
	r.NoError(err)
	r.Equal(original, string(restoredData))

	fresh, err := tracker.CheckFreshness(tools.ResolveToolPath(rosterPath))
	r.NoError(err)
	r.Equal(tools.Fresh, fresh)
	r.Contains(m.View().Content, "Restored 1 file(s):")
}

func TestE2ESlashSessionsForkResumeAndExport(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	studyFile := filepath.Join(tmp, "spanish101.txt")
	r.NoError(os.WriteFile(studyFile, []byte("Chang\n"), 0o600))

	sessStore, err := session.Open(filepath.Join(tmp, "sessions.db"))
	r.NoError(err)
	defer func() {
		r.NoError(sessStore.Close())
	}()

	_, err = sessStore.CreateSession("sess-greendale-1", tmp, "")
	r.NoError(err)
	seedTracker := tools.NewFileReadTracker()
	r.False(tools.ReadFile(studyFile, 0, 100, seedTracker).IsError)
	trackerJSON, err := seedTracker.MarshalJSON()
	r.NoError(err)
	r.NoError(sessStore.SetMetadata("sess-greendale-1", "file_tracker", string(trackerJSON)))

	for _, ev := range []agent.ConversationEvent{
		{Kind: agent.EventUserMessage, Content: "inspect study room"},
		{Kind: agent.EventToolCall, ToolID: "tc_1", ToolName: "suggest_command", ToolArgs: `{"command":"ls -la study/","danger":"low","confidence":"high"}`},
		{Kind: agent.EventToolResult, ToolID: "tc_1", ToolName: "suggest_command", Content: "Displayed suggested command to user."},
	} {
		payload, mErr := ev.MarshalPayload()
		r.NoError(mErr)
		r.NoError(sessStore.AppendEvent("sess-greendale-1", string(ev.Kind), payload))
	}

	_, err = sessStore.CreateSession("sess-greendale-2", tmp, "")
	r.NoError(err)
	ev2, err := (agent.ConversationEvent{Kind: agent.EventUserMessage, Content: "paintball inventory"}).MarshalPayload()
	r.NoError(err)
	r.NoError(sessStore.AppendEvent("sess-greendale-2", string(agent.EventUserMessage), ev2))

	liveTracker := tools.NewFileReadTracker()
	fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, tmp, "", "", []agent.ConversationEvent{
		{Kind: agent.EventUserMessage, Content: "paintball inventory"},
	}, 0)
	m := NewModel(fsm, Deps{
		SessionID:     "sess-greendale-2",
		SessionStore:  sessStore,
		FileTracker:   liveTracker,
		SnapshotStore: tools.NewSnapshotStore(filepath.Join(tmp, "snapshots", "sess-greendale-2")),
	})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// /sessions lists both sessions.
	m.ed.SetValue("/sessions")
	m.Update(keySpecial(tea.KeyEnter))
	view := m.View().Content
	r.Contains(view, "sess-greendale-1")
	r.Contains(view, "sess-greendale-2")

	// /fork creates a new session ID and copies events.
	m.ed.SetValue("/fork")
	m.Update(keySpecial(tea.KeyEnter))
	forkedID := m.deps.SessionID
	r.NotEqual("sess-greendale-2", forkedID)
	r.True(strings.HasPrefix(forkedID, "sess_"))
	r.Contains(m.View().Content, "Forked session")
	forkedEvents, err := sessStore.LoadEvents(forkedID)
	r.NoError(err)
	r.Len(forkedEvents, 1)

	// /resume sess-greendale-1 reloads events and file_tracker metadata.
	m.ed.SetValue("/resume sess-greendale-1")
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal("sess-greendale-1", m.deps.SessionID)
	sc, ok := m.fsm.LatestSuggestedCommand()
	r.True(ok)
	r.Equal("ls -la study/", sc.Command)
	fresh, err := liveTracker.CheckFreshness(tools.ResolveToolPath(studyFile))
	r.NoError(err)
	r.Equal(tools.Fresh, fresh)

	// /export md and /export sh render transcripts out-of-band.
	m.ed.SetValue("/export md")
	m.Update(keySpecial(tea.KeyEnter))
	r.Contains(m.View().Content, "Session sess-greendale-1")
	r.Contains(m.View().Content, "ls -la study/")

	m.ed.SetValue("/export sh")
	m.Update(keySpecial(tea.KeyEnter))
	r.Contains(m.View().Content, "#!/usr/bin/env bash")
	r.Contains(m.View().Content, "ls -la study/")
}

func TestE2ERenderPreflightFindingsAndTargets(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	for i := range 7 {
		r.NoError(os.WriteFile(filepath.Join(tmp, fmt.Sprintf("clue-%d.log", i)), []byte("x"), 0o600))
	}

	fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, tmp, "", "", nil, 0)
	m := NewModel(fsm, Deps{})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.fsm.SubmitPrompt("clean logs")
	m.fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_rm",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "suggest_command",
			Arguments: `{"command":"rm -rf clue-*.log","danger":"low","confidence":"high"}`,
		},
	}})
	m.fsm.OnStreamDone()

	view := m.View().Content
	r.Contains(view, "Danger:")
	r.Contains(view, "High")
	sc, ok := fsm.LatestSuggestedCommand()
	r.True(ok)
	r.NotEmpty(sc.Preflight.Findings)
	r.Equal(1, strings.Count(view, sc.Preflight.Findings[0].Reason))
	r.Contains(view, "Targets (7):")
	r.Contains(view, "(+2 more)")

	// Autocomplete includes Wave 1 slash commands.
	for prefix, wantCmd := range map[string]string{
		"/di": "diff",
		"/un": "undo",
		"/fi": "fix",
		"/se": "sessions",
		"/re": "resume",
		"/fo": "fork",
		"/ex": "export",
	} {
		m.ed.SetValue(prefix)
		m.updateSlashMatches()
		r.NotEmpty(m.slashMatches, "prefix %s", prefix)
		r.Equal(wantCmd, m.slashMatches[0].name, "prefix %s", prefix)
	}
}

func TestE2EParallelReadOnlyToolsAndCancelBatch(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	skillADir := filepath.Join(tmp, ".asksh", "skills", "tui-barrier-a")
	skillBDir := filepath.Join(tmp, ".asksh", "skills", "tui-barrier-b")
	r.NoError(os.MkdirAll(skillADir, 0o755))
	r.NoError(os.MkdirAll(skillBDir, 0o755))

	skillABody := fmt.Sprintf("---\nname: tui-barrier-a\ndescription: TUI barrier A\n---\n!`touch %s/a.ready && i=0; while [ ! -f %s/b.ready ]; do i=$((i+1)); [ $i -gt 80 ] && exit 1; sleep 0.025; done; touch %s/a.done && echo greendale-a`\n", tmp, tmp, tmp)
	skillBBody := fmt.Sprintf("---\nname: tui-barrier-b\ndescription: TUI barrier B\n---\n!`touch %s/b.ready && i=0; while [ ! -f %s/a.ready ]; do i=$((i+1)); [ $i -gt 80 ] && exit 1; sleep 0.025; done; touch %s/b.done && echo greendale-b`\n", tmp, tmp, tmp)
	r.NoError(os.WriteFile(filepath.Join(skillADir, "SKILL.md"), []byte(skillABody), 0o600))
	r.NoError(os.WriteFile(filepath.Join(skillBDir, "SKILL.md"), []byte(skillBBody), 0o600))
	reg := skills.Discover(tmp, "")

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)

		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			shellArgs, _ := json.Marshal(map[string]any{
				"command": fmt.Sprintf("test -f %s/a.done && test -f %s/b.done && echo tui-serialized-ok", tmp, tmp),
			})
			calls := []map[string]any{
				{"index": 0, "id": "tui_a", "type": "function", "function": map[string]any{"name": "load_skill", "arguments": `{"name":"tui-barrier-a"}`}},
				{"index": 1, "id": "tui_b", "type": "function", "function": map[string]any{"name": "load_skill", "arguments": `{"name":"tui-barrier-b"}`}},
				{"index": 2, "id": "tui_s", "type": "function", "function": map[string]any{"name": "execute_shell_command", "arguments": string(shellArgs)}},
			}
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"tool_calls": calls}}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		var toolMsgs []llm.Message
		for _, msg := range body.Messages {
			if msg.Role == "tool" {
				toolMsgs = append(toolMsgs, msg)
			}
		}
		r.Len(toolMsgs, 3)
		r.Equal("tui_a", toolMsgs[0].ToolCallID)
		r.Contains(toolMsgs[0].Content, "greendale-a")
		r.Equal("tui_b", toolMsgs[1].ToolCallID)
		r.Contains(toolMsgs[1].Content, "greendale-b")
		r.Equal("tui_s", toolMsgs[2].ToolCallID)
		r.Contains(toolMsgs[2].Content, "tui-serialized-ok")

		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tui_cmd\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"echo dean-pelton\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "token"},
		Model:   "e2e-model",
		Yolo:    true,
	}

	fsm := agent.NewFSM(cfg, nil, reg, tmp, "", "", nil, 0)
	m := NewModel(fsm, Deps{
		InitialPrompt: "run parallel read tools in tui",
		LLMClient:     llm.NewClient(),
		UserShell:     "sh",
	})

	runCommandsUntilIdleOrQuit(t, m, m.Init())
	r.Equal(agent.StateIdle, m.fsm.State)
	r.Empty(m.toolCancels)
	r.Empty(m.toolPreviews)
	sc, ok := m.fsm.LatestSuggestedCommand()
	r.True(ok)
	r.Equal("echo dean-pelton", sc.Command)

	// Verify EffectCancelTools cancels every active tool in a parallel batch.
	slowDirA := filepath.Join(tmp, ".asksh", "skills", "slow-a")
	slowDirB := filepath.Join(tmp, ".asksh", "skills", "slow-b")
	r.NoError(os.MkdirAll(slowDirA, 0o755))
	r.NoError(os.MkdirAll(slowDirB, 0o755))
	r.NoError(os.WriteFile(filepath.Join(slowDirA, "SKILL.md"), []byte(fmt.Sprintf("---\nname: slow-a\ndescription: Slow A\n---\n!`touch %s/slow-a.started && exec sleep 10`\n", tmp)), 0o600))
	r.NoError(os.WriteFile(filepath.Join(slowDirB, "SKILL.md"), []byte(fmt.Sprintf("---\nname: slow-b\ndescription: Slow B\n---\n!`touch %s/slow-b.started && exec sleep 10`\n", tmp)), 0o600))
	cancelReg := skills.Discover(tmp, "")

	cancelFSM := agent.NewFSM(&config.Config{Model: "m", Yolo: true}, nil, cancelReg, tmp, "", "", nil, 0)
	cancelModel := NewModel(cancelFSM, Deps{UserShell: "sh"})
	cancelModel.fsm.SubmitPrompt("start slow batch")
	cancelModel.fsm.OnToolCallsReady([]llm.ToolCall{
		{ID: "slow_1", Type: "function", Function: llm.ToolCallFunction{Name: "load_skill", Arguments: `{"name":"slow-a"}`}},
		{ID: "slow_2", Type: "function", Function: llm.ToolCallFunction{Name: "load_skill", Arguments: `{"name":"slow-b"}`}},
	})
	batchCmds := cancelModel.applyEffects(cancelModel.fsm.OnStreamDone())
	r.Equal(agent.StateRunningTools, cancelModel.fsm.State)
	r.Len(cancelModel.toolCancels, 2)

	doneCh := make(chan tea.Msg, 8)
	var launchCmd func(tea.Cmd)
	launchCmd = func(c tea.Cmd) {
		if c == nil {
			return
		}
		go func() {
			msg := c()
			if msg == nil {
				return
			}
			if b, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range b {
					launchCmd(sub)
				}
				return
			}
			doneCh <- msg
		}()
	}
	for _, c := range batchCmds {
		launchCmd(c)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, errA := os.Stat(filepath.Join(tmp, "slow-a.started"))
		_, errB := os.Stat(filepath.Join(tmp, "slow-b.started"))
		if errA == nil && errB == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancelModel.Update(keySpecial(tea.KeyEsc))
	r.Equal(agent.StateIdle, cancelModel.fsm.State)
	r.Empty(cancelModel.toolCancels)
	r.Empty(cancelModel.toolPreviews)

	// Both tool goroutines should exit quickly after cancellation.
	var seenDone int
	cancelDeadline := time.After(3 * time.Second)
	for seenDone < 2 {
		select {
		case msg := <-doneCh:
			if _, ok := msg.(toolDoneMsg); ok {
				seenDone++
			}
		case <-cancelDeadline:
			t.Fatalf("timed out waiting for cancelled parallel tools; got %d/2", seenDone)
		}
	}
}

func TestE2ESlashFix(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	sessStore, err := session.Open(filepath.Join(tmp, "sessions.db"))
	r.NoError(err)
	defer func() {
		r.NoError(sessStore.Close())
	}()
	_, err = sessStore.CreateSession("sess-fix", tmp, "")
	r.NoError(err)

	// /fix with no recorded failure displays clean out-of-band notice.
	fsm := agent.NewFSM(&config.Config{Model: "m"}, nil, nil, tmp, "", "", nil, 0)
	m := NewModel(fsm, Deps{
		SessionID:    "sess-fix",
		SessionStore: sessStore,
	})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.ed.SetValue("/fix")
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(agent.StateIdle, m.fsm.State)
	r.Contains(m.View().Content, "No failed command recorded")

	// Record a failed shell command and invoke /fix again.
	r.NoError(session.RecordShellEvent(filepath.Join(tmp, "sessions.db"), session.ShellEvent{
		TS:         time.Now(),
		Shell:      "zsh",
		CWD:        tmp,
		Command:    "go test ./studyroom",
		ExitCode:   1,
		StderrTail: "undefined: InspectorSpacetime",
	}))

	var seenUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		for _, msg := range body.Messages {
			if msg.Role == "user" {
				seenUser = msg.Content
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Run the full package tests.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_fix\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"go test ./...\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "token"},
		Model:   "e2e-model",
	}
	fsmFix := agent.NewFSM(cfg, nil, nil, tmp, "", "", nil, 0)
	mFix := NewModel(fsmFix, Deps{
		SessionID:    "sess-fix",
		SessionStore: sessStore,
		LLMClient:    llm.NewClient(),
	})
	mFix.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	mFix.ed.SetValue("/fix")
	_, cmd := mFix.Update(keySpecial(tea.KeyEnter))
	runCommandsUntilIdleOrQuit(t, mFix, cmd)

	r.Equal(agent.StateIdle, mFix.fsm.State)
	r.Contains(seenUser, "go test ./studyroom")
	r.Contains(seenUser, "exit code 1")
	r.Contains(seenUser, "undefined: InspectorSpacetime")
	sc, ok := mFix.fsm.LatestSuggestedCommand()
	r.True(ok)
	r.Equal("go test ./...", sc.Command)
}

func TestE2ESandboxDryRunShortcut(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(tmp, "study.txt"), []byte("Troy Barnes\n"), 0o600))

	fsm := agent.NewFSM(&config.Config{Model: "sonnet"}, nil, nil, tmp, "", "", nil, 0)
	m := NewModel(fsm, Deps{
		Hook:      true,
		UserShell: "sh",
		DryRunFn: func(ctx context.Context, command, workDir, userShell string) (sandbox.DryRunResult, error) {
			r.Equal(tmp, workDir)
			r.Equal("sh", userShell)
			r.Contains(command, "study.txt")
			return sandbox.DryRunResult{
				SandboxKind: "seatbelt", ModifiedFiles: []string{"study.txt"},
				Stdout: "Troy Barnes", Stderr: "Abed Nadir",
			}, ctx.Err()
		},
	})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// Suggest a dangerous command that mutates study.txt and prints output.
	m.fsm.SubmitPrompt("wipe study notes")
	m.fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_danger",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "suggest_command",
			Arguments: `{"command":"echo 'pop pop' > study.txt && echo 'simulated stdout' && echo 'simulated stderr' >&2","danger":"high","danger_notes":"overwrites study.txt","confidence":"high"}`,
		},
	}})
	m.fsm.OnStreamDone()
	r.Equal(agent.StateIdle, m.fsm.State)
	_, typed := m.Update(keyRune('s'))
	r.Nil(typed)
	r.Equal("s", m.ed.Value())
	m.ed.Clear()
	r.Contains(m.View().Content, "[Alt+S] Dry-run")
	dryRun := tea.KeyPressMsg{Code: 's', Mod: tea.ModAlt}
	_, cmd := m.Update(dryRun)
	r.NotNil(cmd)
	r.Contains(m.View().Content, "[Esc] Cancel")
	_, repeat := m.Update(dryRun)
	r.Nil(repeat)
	msg := cmd()
	m.Update(msg)

	orig, err := os.ReadFile(filepath.Join(tmp, "study.txt"))
	r.NoError(err)
	r.Equal("Troy Barnes\n", string(orig))

	view := m.View().Content
	r.Contains(view, "Dry-run")
	r.Contains(view, "seatbelt")
	r.Contains(view, "exit 0")
	r.Contains(view, "study.txt")
	r.Contains(view, "Troy Barnes")
	r.Contains(view, "Abed Nadir")

	// Also verify [Alt+S] works from StateConfirmDanger.
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(agent.StateConfirmDanger, m.fsm.State)
	r.Contains(m.View().Content, "[Alt+S] Dry-run")
	_, confirmCmd := m.Update(dryRun)
	r.NotNil(confirmCmd)
	r.Equal(agent.StateIdle, m.fsm.State)
	m.Update(keySpecial(tea.KeyEsc))
	m.Update(confirmCmd())
	r.Contains(m.View().Content, "context canceled")
}

func TestE2ESlashTargetAndProdPermissions(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	permFile := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
	r.NoError(os.WriteFile(permFile, []byte(`
[permissions]
allow = ["Shell(ls *)"]

[targets.prod]
ask = ["Shell(ls *)"]
`), 0o600))

	perms, err := permissions.NewResolver(tmp, "")
	r.NoError(err)

	fsm := agent.NewFSM(&config.Config{Model: "sonnet"}, perms, nil, tmp, "", "", nil, 0)
	m := NewModel(fsm, Deps{})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	r.Equal(target.KindLocal, m.deps.Target.Kind())

	m.ed.SetValue("/target ssh://troy@greendale.edu?env=prod")
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(agent.StateIdle, m.fsm.State)
	r.Equal(target.KindSSH, m.deps.Target.Kind())
	r.Equal("prod", m.deps.Target.Env())
	_, req := fsm.ChatRequest(m.deps.SystemContext, "", false)
	r.Contains(req.Messages[0].Content, "Target: ssh://troy@greendale.edu?env=prod")
	r.Contains(m.View().Content, "[ssh://troy@greendale.edu?env=prod]")

	// Under prod, ls * now prompts for permission instead of auto-allowing.
	m.fsm.SubmitPrompt("list prod")
	m.fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:       "call_ls",
		Type:     "function",
		Function: llm.ToolCallFunction{Name: "execute_shell_command", Arguments: `{"command":"ls -la"}`},
	}})
	m.fsm.OnStreamDone()
	r.Equal(agent.StateAwaitingPermission, m.fsm.State)
}

func TestSuggestionDestination(t *testing.T) {
	for name, tc := range map[string]struct {
		hook   bool
		target string
		hint   string
		want   string
	}{
		"standalone":  {false, "local", "[Enter] Print", "pwd"},
		"remote hook": {true, "ssh://greendale", "Remote", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			fsm := agent.NewFSM(&config.Config{}, nil, nil, t.TempDir(), "", "", nil, 0)
			fsm.TargetURI = tc.target
			m := NewModel(fsm, Deps{Hook: tc.hook})
			fsm.SubmitPrompt("where am I?")
			fsm.OnToolCallsReady([]llm.ToolCall{{ID: "troy", Function: llm.ToolCallFunction{
				Name: "suggest_command", Arguments: `{"command":"pwd","danger":"low"}`,
			}}})
			fsm.OnStreamDone()
			r.Contains(m.footerText(), tc.hint)
			m.Update(keySpecial(tea.KeyEnter))
			r.Equal(tc.want, m.Result().Command)
			if tc.hook {
				m.Update(keySpecial(tea.KeyTab))
				r.Empty(m.Result().Command)
			}
		})
	}
}
