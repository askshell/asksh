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
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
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
		SessionID:     "e2e-sess",
		InitialPrompt: "rerun docker build for arm64",
		LLMClient:     llm.NewClient(),
		SystemContext: llm.SystemContext{OS: "darwin", Shell: "zsh"},
		HistoryStore:  histStore,
		SessionStore:  sessStore,
		FileTracker:   tools.NewFileReadTracker(),
		SnapshotStore: tools.NewSnapshotStore(filepath.Join(tmp, "snapshots")),
		UserShell:     "sh",
		ResolvedAuthor: func(ctx context.Context, model string) (config.ResolvedEndpoint, string, error) {
			ep := cfg.ResolveModel(model)
			key, err := ep.APIKey.Resolve(ctx)
			return ep, key, err
		},
	})

	runCommandsUntilIdleOrQuit(t, m, m.Init())

	r.Equal(agent.StateIdle, m.fsm.State)
	sc, ok := m.fsm.LatestSuggestedCommand()
	r.True(ok)
	r.Equal("docker buildx build --platform linux/amd64,linux/arm64 -t greendale/dean:v1 .", sc.Command)

	// Enter executes the safe suggested command.
	_, quitCmd := m.Update(keySpecial(tea.KeyEnter))
	r.NotNil(quitCmd)
	r.Equal(ExitExecute, m.Result().Kind)
	r.Equal(sc.Command, m.Result().Command)

	// Session events persisted cleanly to SQLite.
	persisted, err := sessStore.LoadEvents("e2e-sess")
	r.NoError(err)
	r.GreaterOrEqual(len(persisted), 5)
}
