package headless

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
	"unicode/utf8"

	"github.com/rselbach/asksh/internal/agent"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/session"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/target"
	"github.com/rselbach/asksh/internal/tools"
	"github.com/stretchr/testify/require"
)

func TestRunSuggestedCommandAndModelOverride(t *testing.T) {
	r := require.New(t)

	var seenModel string
	var seenUserMsg string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		r.NoError(err)

		var body struct {
			Model    string        `json:"model"`
			Messages []llm.Message `json:"messages"`
		}
		r.NoError(json.Unmarshal(raw, &body))
		seenModel = body.Model
		for _, m := range body.Messages {
			if m.Role == "user" {
				seenUserMsg = m.Content
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Finding Greendale rosters.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_suggest\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"grep -rn 'Troy Barnes' rosters/\\\",\\\"danger\\\":\\\"low\\\",\\\"danger_notes\\\":\\\"read-only search\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "greendale-key"},
		Model:   "default-model",
	}

	res, err := Run(context.Background(), Options{
		Prompt:    "find Troy Barnes in rosters",
		Model:     "abed-fast-model",
		Config:    cfg,
		LLMClient: llm.NewClient(),
		SystemContext: llm.SystemContext{
			OS:    "linux",
			Shell: "zsh",
		},
	})
	r.NoError(err)
	r.Equal("abed-fast-model", seenModel)
	r.Equal("find Troy Barnes in rosters", seenUserMsg)
	r.Equal("Finding Greendale rosters.", res.Text)
	r.Equal("grep -rn 'Troy Barnes' rosters/", res.Command)
	r.Equal("low", res.Danger)
	r.Equal("read-only search", res.DangerNotes)
	r.Equal("high", res.Confidence)
	r.False(res.Executed)
	r.Nil(res.ExitCode)
	r.Equal(0, res.ToolCalls)
}

func TestRunTextOnlyResponse(t *testing.T) {
	r := require.New(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Study room F \"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"is booked by Jeff Winger.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "test-key"},
		Model:   "dean-model",
	}

	res, err := Run(context.Background(), Options{
		Prompt:    "who booked study room F?",
		Config:    cfg,
		LLMClient: llm.NewClient(),
	})
	r.NoError(err)
	r.Equal("Study room F is booked by Jeff Winger.", res.Text)
	r.Empty(res.Command)
	r.False(res.Executed)
}

func TestRunStdinHandlingAndTruncation(t *testing.T) {
	cases := map[string]struct {
		prompt       string
		stdin        string
		wantContains []string
		wantErr      bool
	}{
		"prompt and stdin": {
			prompt:       "count errors",
			stdin:        "ERROR Troy spilled paint\nINFO Abed filming\n",
			wantContains: []string{"count errors", "ERROR Troy spilled paint"},
		},
		"stdin only starting with slash is not slash command": {
			prompt:       "",
			stdin:        "/var/log/greendale.log: permission denied",
			wantContains: []string{"Stdin:", "/var/log/greendale.log: permission denied"},
		},
		"oversized stdin is bounded with truncation note": {
			prompt:       "summarize log",
			stdin:        strings.Repeat("é", 40_000), // 80,000 UTF-8 bytes > 64KB
			wantContains: []string{"summarize log", "[stdin truncated to 64KB]"},
		},
		"empty prompt and empty stdin": {
			prompt:  "   ",
			stdin:   "",
			wantErr: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)

			var gotUserContent string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				raw, err := io.ReadAll(req.Body)
				r.NoError(err)
				var body struct {
					Messages []llm.Message `json:"messages"`
				}
				r.NoError(json.Unmarshal(raw, &body))
				for _, m := range body.Messages {
					if m.Role == "user" {
						gotUserContent = m.Content
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			cfg := &config.Config{
				BaseURL: srv.URL + "/v1",
				APIKey:  config.SecretSource{Literal: "test-key"},
				Model:   "greendale-model",
			}

			_, err := Run(context.Background(), Options{
				Prompt:    tc.prompt,
				StdinText: tc.stdin,
				Config:    cfg,
				LLMClient: llm.NewClient(),
			})
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.True(utf8.ValidString(gotUserContent))
			for _, sub := range tc.wantContains {
				r.Contains(gotUserContent, sub)
			}
			if len(tc.stdin) > maxStdinBytes {
				r.LessOrEqual(len(gotUserContent), maxStdinBytes+256)
			}
		})
	}
}

func TestRunHistoryToolAndSessionPersistence(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	histPath := filepath.Join(tmp, ".zsh_history")
	r.NoError(os.WriteFile(histPath, []byte(
		": 1700000100:0;docker build -t greendale/inspector-spacetime:v2 .\n",
	), 0o600))
	histStore := history.NewStore(histPath)

	permPath := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permPath), 0o755))
	r.NoError(os.WriteFile(permPath, []byte("[permissions]\nallow = [\"ShellHistory\"]\n"), 0o600))
	perms, err := permissions.NewResolver(tmp, "")
	r.NoError(err)

	sessStore, err := session.Open(filepath.Join(tmp, "sessions.db"))
	r.NoError(err)
	defer func() {
		r.NoError(sessStore.Close())
	}()
	_, err = sessStore.CreateSession("headless-sess", tmp, "")
	r.NoError(err)

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		r.NoError(err)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		r.NoError(json.Unmarshal(raw, &body))

		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Checking Greendale history.\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_hist\",\"type\":\"function\",\"function\":{\"name\":\"shell_history\",\"arguments\":\"{\\\"query\\\":\\\"inspector-spacetime\\\"}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		last := body.Messages[len(body.Messages)-1]
		r.Equal("tool", last.Role)
		r.Contains(last.Content, "greendale/inspector-spacetime:v2")

		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Found your previous build.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_cmd\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"docker build -t greendale/inspector-spacetime:v2 .\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "token"},
		Model:   "troy-model",
	}

	res, err := Run(context.Background(), Options{
		Prompt:       "rebuild inspector spacetime",
		WorkingDir:   tmp,
		Config:       cfg,
		Permissions:  perms,
		LLMClient:    llm.NewClient(),
		HistoryStore: histStore,
		SessionStore: sessStore,
		SessionID:    "headless-sess",
	})
	r.NoError(err)
	r.Equal("Checking Greendale history.\nFound your previous build.", res.Text)
	r.Equal("docker build -t greendale/inspector-spacetime:v2 .", res.Command)
	r.Equal(1, res.ToolCalls)

	events, err := sessStore.LoadEvents("headless-sess")
	r.NoError(err)
	r.GreaterOrEqual(len(events), 5)
}

func TestRunAutoDeniesPromptedToolsWithoutYoloAndAllowsWithYolo(t *testing.T) {
	cases := map[string]struct {
		yolo            bool
		wantToolContent string
	}{
		"auto denies when permission is Ask": {
			yolo:            false,
			wantToolContent: agent.ResultDeniedByUser,
		},
		"executes read_file when Yolo is true": {
			yolo:            true,
			wantToolContent: "Troy and Abed in the morning",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			tmp := t.TempDir()
			secretPath := filepath.Join(tmp, ".env")
			r.NoError(os.WriteFile(secretPath, []byte("Troy and Abed in the morning\n"), 0o600))

			// Sensitive files like .env default to Ask even inside a local workspace.
			perms, err := permissions.NewResolver(tmp, "")
			r.NoError(err)

			var turn atomic.Int32
			var observedToolResult string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				raw, err := io.ReadAll(req.Body)
				r.NoError(err)
				var body struct {
					Messages []llm.Message `json:"messages"`
				}
				r.NoError(json.Unmarshal(raw, &body))

				w.Header().Set("Content-Type", "text/event-stream")
				if turn.Add(1) == 1 {
					_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_read\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"file_path\\\":\\\".env\\\"}\"}}]}}]}\n\n")
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
					return
				}

				observedToolResult = body.Messages[len(body.Messages)-1].Content
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			cfg := &config.Config{
				BaseURL: srv.URL + "/v1",
				APIKey:  config.SecretSource{Literal: "token"},
				Model:   "annie-model",
			}

			res, err := Run(context.Background(), Options{
				Prompt:      "read .env",
				WorkingDir:  tmp,
				Yolo:        tc.yolo,
				Config:      cfg,
				Permissions: perms,
				LLMClient:   llm.NewClient(),
			})
			r.NoError(err)
			r.Equal("done", res.Text)
			r.Contains(observedToolResult, tc.wantToolContent)
			if tc.yolo {
				r.Equal(1, res.ToolCalls)
			} else {
				r.Equal(0, res.ToolCalls)
			}
		})
	}
}

func TestRunAllLocalToolsInYoloMode(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	// Seed a file to read and edit, plus a skill.
	r.NoError(os.WriteFile(filepath.Join(tmp, "schedule.txt"), []byte("Spanish 101\n"), 0o600))
	skillDir := filepath.Join(tmp, ".asksh", "skills", "study-group")
	r.NoError(os.MkdirAll(skillDir, 0o755))
	r.NoError(os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: study-group\ndescription: Greendale study group helper\n---\nMeet at Study Room F.\n"), 0o600))
	reg := skills.Discover(tmp, "")

	var turn atomic.Int32
	var toolOutputs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		r.NoError(err)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		r.NoError(json.Unmarshal(raw, &body))

		w.Header().Set("Content-Type", "text/event-stream")
		switch turn.Add(1) {
		case 1:
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_read\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"file_path\\\":\\\"schedule.txt\\\"}\"}},{\"index\":1,\"id\":\"c_skill\",\"type\":\"function\",\"function\":{\"name\":\"load_skill\",\"arguments\":\"{\\\"name\\\":\\\"study-group\\\"}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		case 2:
			for _, m := range body.Messages {
				if m.Role == "tool" {
					toolOutputs = append(toolOutputs, m.Content)
				}
			}
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_edit\",\"type\":\"function\",\"function\":{\"name\":\"edit_file\",\"arguments\":\"{\\\"file_path\\\":\\\"schedule.txt\\\",\\\"old_string\\\":\\\"Spanish 101\\\",\\\"new_string\\\":\\\"Anthropology 101\\\"}\"}},{\"index\":1,\"id\":\"c_write\",\"type\":\"function\",\"function\":{\"name\":\"write_file\",\"arguments\":\"{\\\"file_path\\\":\\\"notes.txt\\\",\\\"content\\\":\\\"Pierce Hawthorne\\\"}\"}},{\"index\":2,\"id\":\"c_exec\",\"type\":\"function\",\"function\":{\"name\":\"execute_shell_command\",\"arguments\":\"{\\\"command\\\":\\\"printf 'Britta Perry'\\\"}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			for _, m := range body.Messages {
				if m.Role == "tool" {
					toolOutputs = append(toolOutputs, m.Content)
				}
			}
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Updated schedule and notes.\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "token"},
		Model:   "shirley-model",
	}

	res, err := Run(context.Background(), Options{
		Prompt:        "update study group files",
		WorkingDir:    tmp,
		UserShell:     "sh",
		Yolo:          true,
		Config:        cfg,
		Skills:        reg,
		LLMClient:     llm.NewClient(),
		SnapshotStore: tools.NewSnapshotStore(filepath.Join(tmp, "snapshots")),
	})
	r.NoError(err)
	r.Equal("Updated schedule and notes.", res.Text)
	r.Equal(5, res.ToolCalls)

	edited, err := os.ReadFile(filepath.Join(tmp, "schedule.txt"))
	r.NoError(err)
	r.Equal("Anthropology 101\n", string(edited))

	written, err := os.ReadFile(filepath.Join(tmp, "notes.txt"))
	r.NoError(err)
	r.Equal("Pierce Hawthorne", string(written))

	joined := strings.Join(toolOutputs, "\n")
	r.Contains(joined, "Meet at Study Room F.")
	r.Contains(joined, "Britta Perry")
}

func TestRunExecuteDangerPoliciesAndCapture(t *testing.T) {
	cases := map[string]struct {
		command      string
		danger       string
		yolo         bool
		wantErr      bool
		wantExecuted bool
		wantExitCode int
		wantStdout   string
		wantStderr   string
	}{
		"low danger executes and captures stdout/stderr": {
			command:      "printf 'pop pop'; printf 'dean warning' >&2",
			danger:       "low",
			wantExecuted: true,
			wantExitCode: 0,
			wantStdout:   "pop pop",
			wantStderr:   "dean warning",
		},
		"output contains a section label": {
			command:      `printf 'Troy\n\nstderr:\nAbed'; printf 'Dean' >&2`,
			danger:       "low",
			wantExecuted: true,
			wantStdout:   "Troy\n\nstderr:\nAbed",
			wantStderr:   "Dean",
		},
		"medium danger executes without yolo": {
			command:      "printf 'chang'; exit 3",
			danger:       "medium",
			wantExecuted: true,
			wantExitCode: 3,
			wantStdout:   "chang",
		},
		"high danger refused without yolo": {
			command:      "echo dangerous",
			danger:       "high",
			yolo:         false,
			wantErr:      true,
			wantExecuted: false,
		},
		"high danger executes with yolo": {
			command:      "printf 'paintball'",
			danger:       "high",
			yolo:         true,
			wantExecuted: true,
			wantExitCode: 0,
			wantStdout:   "paintball",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			tmp := t.TempDir()

			argsJSON, err := json.Marshal(agent.SuggestedCommand{
				Command:    tc.command,
				Danger:     tc.danger,
				Confidence: "high",
			})
			r.NoError(err)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				chunk, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{
							"tool_calls": []map[string]any{{
								"index": 0,
								"id":    "call_exec_suggest",
								"type":  "function",
								"function": map[string]any{
									"name":      "suggest_command",
									"arguments": string(argsJSON),
								},
							}},
						},
					}},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			cfg := &config.Config{
				BaseURL: srv.URL + "/v1",
				APIKey:  config.SecretSource{Literal: "token"},
				Model:   "greendale-model",
			}

			res, runErr := Run(context.Background(), Options{
				Prompt:     "run it",
				WorkingDir: tmp,
				UserShell:  "sh",
				Execute:    true,
				Yolo:       tc.yolo,
				Config:     cfg,
				LLMClient:  llm.NewClient(),
			})

			if tc.wantErr {
				r.Error(runErr)
				r.False(res.Executed)
				r.Equal(tc.command, res.Command)
				return
			}

			r.NoError(runErr)
			r.Equal(tc.wantExecuted, res.Executed)
			r.NotNil(res.ExitCode)
			r.Equal(tc.wantExitCode, *res.ExitCode)
			r.Equal(tc.wantStdout, res.Stdout)
			r.Equal(tc.wantStderr, res.Stderr)
		})
	}
}

func TestRunErrors(t *testing.T) {
	r := require.New(t)

	// Missing LLMClient.
	_, err := Run(context.Background(), Options{
		Prompt: "hello",
		Config: &config.Config{BaseURL: "http://127.0.0.1:1/v1", Model: "m"},
	})
	r.Error(err)

	// Cancelled context.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Run(ctx, Options{
		Prompt:    "hello",
		LLMClient: llm.NewClient(),
	})
	r.ErrorIs(err, context.Canceled)

	// Server error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, `{"error":{"message":"air conditioning repair annex offline"}}`, http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err = Run(context.Background(), Options{
		Prompt: "fix AC",
		Config: &config.Config{
			BaseURL: srv.URL + "/v1",
			APIKey:  config.SecretSource{Literal: "key"},
			Model:   "troy-ac",
		},
		LLMClient: llm.NewClient(),
	})
	r.Error(err)
	r.Contains(err.Error(), "air conditioning repair annex offline")
}

func TestFormatOutput(t *testing.T) {
	exitZero := 0
	exitTwo := 2

	cases := map[string]struct {
		res     Result
		jsonOut bool
		want    string
	}{
		"command only pipeline": {
			res:     Result{Text: "Lists files", Command: "ls -la"},
			jsonOut: false,
			want:    "ls -la",
		},
		"text only pipeline": {
			res:     Result{Text: "Greendale Seven"},
			jsonOut: false,
			want:    "Greendale Seven",
		},
		"executed stdout pipeline": {
			res:     Result{Command: "echo hi", Executed: true, ExitCode: &exitZero, Stdout: "hi"},
			jsonOut: false,
			want:    "hi",
		},
		"executed stderr only pipeline": {
			res:     Result{Command: "false", Executed: true, ExitCode: &exitTwo, Stderr: "failed"},
			jsonOut: false,
			want:    "failed",
		},
		"executed stdout and stderr pipeline": {
			res:     Result{Command: "both", Executed: true, ExitCode: &exitZero, Stdout: "out", Stderr: "err"},
			jsonOut: false,
			want:    "out\nerr",
		},
		"executed empty output": {
			res:     Result{Command: "true", Executed: true, ExitCode: &exitZero},
			jsonOut: false,
			want:    "",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := FormatOutput(tc.res, tc.jsonOut)
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}

	t.Run("json output round-trips", func(t *testing.T) {
		r := require.New(t)
		in := Result{
			Text:        "Checking Dean's office",
			Command:     "ls /dean",
			Danger:      "low",
			DangerNotes: "read-only",
			Confidence:  "high",
			Executed:    true,
			ExitCode:    &exitZero,
			Stdout:      "dalmatians.txt",
			ToolCalls:   2,
		}
		out, err := FormatOutput(in, true)
		r.NoError(err)

		var decoded Result
		r.NoError(json.Unmarshal([]byte(out), &decoded))
		r.Equal(in, decoded)
	})
}

func TestRunASTPreflightEscalatesDangerAndRefusesExec(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	r.NoError(os.MkdirAll(filepath.Join(tmp, "paintball"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(tmp, "paintball", "ammo.txt"), []byte("blue paint"), 0o600))

	// LLM mistakenly labels rm -rf as "low" danger.
	argsJSON, err := json.Marshal(agent.SuggestedCommand{
		Command:    "rm -rf paintball",
		Danger:     "low",
		Confidence: "high",
	})
	r.NoError(err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{
					"tool_calls": []map[string]any{{
						"index": 0,
						"id":    "call_rm",
						"type":  "function",
						"function": map[string]any{
							"name":      "suggest_command",
							"arguments": string(argsJSON),
						},
					}},
				},
			}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "token"},
		Model:   "dean-model",
	}

	res, runErr := Run(context.Background(), Options{
		Prompt:     "remove paintball directory",
		WorkingDir: tmp,
		UserShell:  "sh",
		Execute:    true,
		Yolo:       false,
		Config:     cfg,
		LLMClient:  llm.NewClient(),
	})
	r.Error(runErr)
	r.Contains(runErr.Error(), "refusing to execute high-danger command")
	r.False(res.Executed)
	r.Equal("high", res.Danger)
	r.Contains(res.DangerNotes, "rm -rf")
	r.NotNil(res.Preflight)
	r.Equal(permissions.RiskHigh, res.Preflight.Level)
	r.NotEmpty(res.Preflight.Findings)
	r.NotEmpty(res.Preflight.ExpandedTargets)

	// Without --exec, returns Result with Preflight populated and JSON round-trips.
	resNoExec, err := Run(context.Background(), Options{
		Prompt:     "remove paintball directory",
		WorkingDir: tmp,
		UserShell:  "sh",
		Config:     cfg,
		LLMClient:  llm.NewClient(),
	})
	r.NoError(err)
	r.Equal("high", resNoExec.Danger)
	r.NotNil(resNoExec.Preflight)
	jsonOut, err := FormatOutput(resNoExec, true)
	r.NoError(err)
	r.Contains(jsonOut, `"preflight"`)
	r.Contains(jsonOut, `"rm_recursive_force"`)

	// With --yolo and --exec, executes even AST-escalated high-danger command.
	resYolo, err := Run(context.Background(), Options{
		Prompt:     "remove paintball directory",
		WorkingDir: tmp,
		UserShell:  "sh",
		Execute:    true,
		Yolo:       true,
		Config:     cfg,
		LLMClient:  llm.NewClient(),
	})
	r.NoError(err)
	r.True(resYolo.Executed)
	r.NotNil(resYolo.ExitCode)
	r.Equal(0, *resYolo.ExitCode)
	_, statErr := os.Stat(filepath.Join(tmp, "paintball"))
	r.ErrorIs(statErr, os.ErrNotExist)
}

func TestRunParallelReadOnlyBatchAndSerializedMutating(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	// Two dynamic skills with a file-based rendezvous barrier: both must execute
	// concurrently in the same read-only batch or the barrier poll times out.
	skillADir := filepath.Join(tmp, ".asksh", "skills", "barrier-a")
	skillBDir := filepath.Join(tmp, ".asksh", "skills", "barrier-b")
	r.NoError(os.MkdirAll(skillADir, 0o755))
	r.NoError(os.MkdirAll(skillBDir, 0o755))

	skillABody := fmt.Sprintf(`---
name: barrier-a
description: Rendezvous A
---
!`+"`touch %s/a.ready && i=0; while [ ! -f %s/b.ready ]; do i=$((i+1)); [ $i -gt 80 ] && exit 1; sleep 0.025; done; touch %s/a.done && echo troy-ready`"+`
`, tmp, tmp, tmp)
	skillBBody := fmt.Sprintf(`---
name: barrier-b
description: Rendezvous B
---
!`+"`touch %s/b.ready && i=0; while [ ! -f %s/a.ready ]; do i=$((i+1)); [ $i -gt 80 ] && exit 1; sleep 0.025; done; touch %s/b.done && echo abed-ready`"+`
`, tmp, tmp, tmp)

	r.NoError(os.WriteFile(filepath.Join(skillADir, "SKILL.md"), []byte(skillABody), 0o600))
	r.NoError(os.WriteFile(filepath.Join(skillBDir, "SKILL.md"), []byte(skillBBody), 0o600))
	reg := skills.Discover(tmp, "")

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		r.NoError(err)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		r.NoError(json.Unmarshal(raw, &body))

		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			m1Cmd := fmt.Sprintf("test -f %s/a.done && test -f %s/b.done && test ! -f %s/m2.started && touch %s/m1.done && echo mut1-ok", tmp, tmp, tmp, tmp)
			m2Cmd := fmt.Sprintf("touch %s/m2.started && test -f %s/m1.done && echo mut2-ok", tmp, tmp)
			toolCalls := []map[string]any{
				{"index": 0, "id": "call_a", "type": "function", "function": map[string]any{"name": "load_skill", "arguments": `{"name":"barrier-a"}`}},
				{"index": 1, "id": "call_b", "type": "function", "function": map[string]any{"name": "load_skill", "arguments": `{"name":"barrier-b"}`}},
				{"index": 2, "id": "call_m1", "type": "function", "function": map[string]any{"name": "execute_shell_command", "arguments": mustJSON(t, map[string]any{"command": m1Cmd})}},
				{"index": 3, "id": "call_m2", "type": "function", "function": map[string]any{"name": "execute_shell_command", "arguments": mustJSON(t, map[string]any{"command": m2Cmd})}},
			}
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"tool_calls": toolCalls}}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		// Verify all 4 tool results arrive in tool_calls order.
		var toolMsgs []llm.Message
		for _, m := range body.Messages {
			if m.Role == "tool" {
				toolMsgs = append(toolMsgs, m)
			}
		}
		r.Len(toolMsgs, 4)
		r.Equal("call_a", toolMsgs[0].ToolCallID)
		r.Contains(toolMsgs[0].Content, "troy-ready")
		r.Equal("call_b", toolMsgs[1].ToolCallID)
		r.Contains(toolMsgs[1].Content, "abed-ready")
		r.Equal("call_m1", toolMsgs[2].ToolCallID)
		r.Contains(toolMsgs[2].Content, "mut1-ok")
		r.Equal("call_m2", toolMsgs[3].ToolCallID)
		r.Contains(toolMsgs[3].Content, "mut2-ok")

		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_done\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"echo study-room-ok\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "token"},
		Model:   "troy-model",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := Run(ctx, Options{
		Prompt:     "run parallel read skills then serialized shell tools",
		WorkingDir: tmp,
		UserShell:  "sh",
		Yolo:       true,
		Config:     cfg,
		Skills:     reg,
		LLMClient:  llm.NewClient(),
	})
	r.NoError(err)
	r.Equal(4, res.ToolCalls)
	r.Equal("echo study-room-ok", res.Command)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	r := require.New(t)
	b, err := json.Marshal(v)
	r.NoError(err)
	return string(b)
}

type customHeadlessTool struct{}

func (t customHeadlessTool) Name() string { return "study_bell" }
func (t customHeadlessTool) Schema() llm.ToolDefinition {
	return llm.ToolDefinition{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        "study_bell",
			Description: "Ring the study room bell",
			Parameters:  map[string]any{"type": "object"},
		},
	}
}
func (t customHeadlessTool) ReadOnly() bool { return true }
func (t customHeadlessTool) Enabled(_ config.Capabilities, _, _ bool) bool {
	return true
}
func (t customHeadlessTool) Permission(_, _ string) (permissions.Request, permissions.Rule, string) {
	return permissions.Request{Kind: permissions.ToolMCP, MCPServer: "study", MCPTool: "bell"},
		permissions.Rule{Tool: "MCP", Scope: "study/bell", HasScope: true},
		"ring bell"
}
func (t customHeadlessTool) Execute(_ context.Context, _ string, _ tools.ExecEnv) tools.Outcome {
	return tools.Outcome{Content: "bell-rung-ok"}
}

func TestHeadlessUsagePersistenceRoutingAndCustomRegistry(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	store, err := session.Open(filepath.Join(tmp, "sessions.db"))
	r.NoError(err)
	defer func() {
		_ = store.Close()
	}()
	_, err = store.CreateSession("sess_usage", tmp, tmp)
	r.NoError(err)

	var seenModels []string
	var callNum int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		callNum++
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		seenModels = append(seenModels, body.Model)

		w.Header().Set("Content-Type", "text/event-stream")
		if callNum == 1 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_bell\",\"type\":\"function\",\"function\":{\"name\":\"study_bell\",\"arguments\":\"{}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":50}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_sug\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"echo routed-ok\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":100}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{
		BaseURL: srv.URL + "/v1",
		APIKey:  config.SecretSource{Literal: "token"},
		Model:   "gpt-4o-mini",
		Routing: config.RoutingConfig{
			Enabled:     true,
			FastModel:   "gpt-4o-mini",
			StrongModel: "gpt-4o",
		},
	}

	reg := tools.NewDefaultRegistry()
	reg.Register(customHeadlessTool{})

	res, err := Run(context.Background(), Options{
		Prompt:       "list files",
		WorkingDir:   tmp,
		Yolo:         true,
		Config:       cfg,
		ToolRegistry: reg,
		LLMClient:    llm.NewClient(),
		SessionStore: store,
		SessionID:    "sess_usage",
	})
	r.NoError(err)
	r.Equal("echo routed-ok", res.Command)
	r.Equal([]string{"gpt-4o-mini", "gpt-4o"}, seenModels)

	sum, err := store.SessionUsage("sess_usage")
	r.NoError(err)
	r.Equal(2, sum.RequestCount)
	r.Equal(1300, sum.PromptTokens)
	r.Equal(150, sum.CompletionTokens)
	r.Greater(sum.CostUSD, 0.0)
}

func TestHeadlessProposePlanReturnsSummary(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_plan\",\"type\":\"function\",\"function\":{\"name\":\"propose_plan\",\"arguments\":\"{\\\"goal\\\":\\\"Paintball prep\\\",\\\"steps\\\":[{\\\"title\\\":\\\"Check gear\\\",\\\"command\\\":\\\"ls -la\\\"}]}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	res, err := Run(context.Background(), Options{
		Prompt:     "prepare paintball plan",
		WorkingDir: t.TempDir(),
		Config: &config.Config{
			BaseURL: srv.URL + "/v1",
			APIKey:  config.SecretSource{Literal: "token"},
			Model:   "gpt-4o-mini",
		},
		LLMClient: llm.NewClient(),
	})
	r.NoError(err)
	r.Contains(res.Text, "Plan: Paintball prep")
	r.Contains(res.Text, "ls -la")
}

func TestHeadlessRemoteTargetExecAndPermissions(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	permFile := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
	r.NoError(os.WriteFile(permFile, []byte(`
[permissions]
allow = ["Read(/srv/app.conf)"]

[targets.prod]
deny = ["Read(/srv/app.conf)"]
allow = ["Shell(uptime)"]
`), 0o600))

	perms, err := permissions.NewResolver(tmp, "")
	r.NoError(err)

	var seenTargetLine bool
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		for _, m := range body.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "Target: ssh://troy@greendale.edu?env=prod") {
				seenTargetLine = true
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		switch turn.Add(1) {
		case 1:
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_read\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"file_path\\\":\\\"/srv/app.conf\\\"}\"}},{\"index\":1,\"id\":\"c_sh\",\"type\":\"function\",\"function\":{\"name\":\"execute_shell_command\",\"arguments\":\"{\\\"command\\\":\\\"uptime\\\"}\"}}]}}]}\n\n")
		default:
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Checked prod.\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_sug\",\"type\":\"function\",\"function\":{\"name\":\"suggest_command\",\"arguments\":\"{\\\"command\\\":\\\"uname -a\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]}}]}\n\n")
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var executedRemote []string
	sshTarget := &target.SSHTarget{
		User:    "troy",
		Host:    "greendale.edu",
		EnvName: "prod",
		Runner: func(_ context.Context, bin string, args []string, _ string) (string, string, int, error) {
			executedRemote = append(executedRemote, bin+" "+strings.Join(args, " "))
			return "remote output ok\n", "", 0, nil
		},
	}

	res, err := Run(context.Background(), Options{
		Prompt:      "check prod uptime",
		WorkingDir:  tmp,
		Target:      sshTarget,
		Execute:     true,
		Permissions: perms,
		Config: &config.Config{
			BaseURL: srv.URL + "/v1",
			APIKey:  config.SecretSource{Literal: "token"},
			Model:   "gpt-4o-mini",
		},
		LLMClient: llm.NewClient(),
	})
	r.NoError(err)
	r.True(seenTargetLine)
	r.True(res.Executed)
	r.Equal("remote output ok", res.Stdout)
	r.Len(executedRemote, 2) // 1 execute_shell_command + 1 Execute suggested command (read_file was denied by [targets.prod])
	r.Contains(executedRemote[0], "ssh -o BatchMode=yes troy@greendale.edu")
	r.Contains(executedRemote[1], "uname -a")
}

func TestDisabledToolCannotRunEvenWithYolo(t *testing.T) {
	r := require.New(t)
	work := t.TempDir()
	var turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if turns.Add(1) == 1 {
			_, _ = fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"troy","function":{"name":"execute_shell_command","arguments":"{\"command\":\"echo Abed > study.txt\",\"danger\":\"medium\"}"}}]}}]}`)
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	disabled := false
	_, err := Run(t.Context(), Options{
		Prompt: "where is the study group?", WorkingDir: work, Yolo: true, LLMClient: llm.NewClient(),
		Config: &config.Config{BaseURL: srv.URL, Model: "greendale", APIKey: config.SecretSource{Literal: "abed"},
			Capabilities: config.Capabilities{EnableCommandExecution: &disabled}},
	})
	r.NoFileExists(filepath.Join(work, "study.txt"))
	r.ErrorContains(err, "execute_shell_command")
	r.Equal(int32(1), turns.Load())
}
