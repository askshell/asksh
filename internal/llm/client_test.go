package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rselbach/asksh/internal/config"
	"github.com/stretchr/testify/require"
)

func TestChatCompletionsURL(t *testing.T) {
	tests := map[string]struct {
		base    string
		want    string
		wantErr bool
	}{
		"openrouter":     {base: "https://openrouter.ai/api/v1", want: "https://openrouter.ai/api/v1/chat/completions"},
		"trailing_slash": {base: "http://localhost:11434/v1/", want: "http://localhost:11434/v1/chat/completions"},
		"empty":          {base: "", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := ChatCompletionsURL(tc.base)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

func TestStreamChatTextAndToolCalls(t *testing.T) {
	r := require.New(t)

	var gotHeader string
	var gotUA string
	var gotSession string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.Equal("/v1/chat/completions", req.URL.Path)
		gotHeader = req.Header.Get("X-Custom-Key")
		gotUA = req.Header.Get("User-Agent")
		gotSession = req.Header.Get("x-opencode-session")
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello \"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Troy!\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"suggest_\",\"arguments\":\"{\\\"command\\\":\\\"ls\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"command\",\"arguments\":\" -la\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewClient()
	ep := config.ResolvedEndpoint{
		Model:   "test-model",
		BaseURL: srv.URL + "/v1",
		Headers: map[string]string{
			"X-Custom-Key": "token-{{api_key}}",
		},
		Body: map[string]any{
			"temperature": 0.1,
			"model":       "should-be-overridden",
		},
	}

	var text string
	var calls []ToolCall
	var done bool

	err := client.StreamChat(context.Background(), ep, "secret123", ChatRequest{
		Messages:  []Message{{Role: "user", Content: "list files"}},
		SessionID: "sess-123",
	}, func(ev StreamEvent) {
		switch ev.Kind {
		case EventTextDelta:
			text += ev.Text
		case EventToolCallsReady:
			calls = ev.ToolCalls
		case EventDone:
			done = true
		}
	})
	r.NoError(err)
	r.True(done)
	r.Equal("Hello Troy!", text)
	r.Len(calls, 1)
	r.Equal("call_1", calls[0].ID)
	r.Equal("suggest_command", calls[0].Function.Name)
	r.JSONEq(`{"command":"ls -la","danger":"low","confidence":"high"}`, calls[0].Function.Arguments)
	r.Equal("token-secret123", gotHeader)
	r.Equal(UserAgent, gotUA)
	r.Empty(gotSession)
	r.Equal("test-model", gotBody["model"])
	r.Equal(0.1, gotBody["temperature"])
	r.Equal(true, gotBody["stream"])
}

func TestStreamChatAuthError(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":{"message":"Invalid API key"}}`)
	}))
	defer srv.Close()

	client := NewClient()
	err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
		Model:   "m",
		BaseURL: srv.URL,
	}, "", ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, func(StreamEvent) {})
	r.Error(err)
	r.Contains(err.Error(), "authentication required (401)")
	r.Contains(err.Error(), "Invalid API key")
}

func TestIsOpenCodeHost(t *testing.T) {
	tests := map[string]struct {
		host string
		want bool
	}{
		"apex":      {host: "opencode.ai", want: true},
		"subdomain": {host: "api.opencode.ai", want: true},
		"unrelated": {host: "openrouter.ai", want: false},
		"spoofed":   {host: "evil-opencode.ai", want: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, IsOpenCodeHost(tc.host))
		})
	}
}

func TestBuildSystemPromptContextFields(t *testing.T) {
	tests := map[string]struct {
		ctx         SystemContext
		wantContain []string
		wantAbsent  []string
	}{
		"omits empty optional context sections": {
			ctx: SystemContext{
				OS:    "darwin",
				Shell: "zsh",
				CWD:   "/Users/troy/greendale",
			},
			wantContain: []string{"OS: darwin", "Shell: zsh", "Working directory: /Users/troy/greendale"},
			wantAbsent:  []string{"Recent commands:", "Last failure:", "Ambient context:", "Mid-buffer mode:"},
		},
		"renders recent commands, last failure, and ambient context": {
			ctx: SystemContext{
				OS:             "linux",
				Shell:          "bash",
				RecentCommands: "git status\ngo test ./...",
				LastFailure:    "git push origin main (exit 1)",
				AmbientContext: "repo=greendale branch=rselbach/study-room",
			},
			wantContain: []string{
				"Recent commands:\ngit status\ngo test ./...",
				"Last failure:\ngit push origin main (exit 1)",
				"Ambient context:\nrepo=greendale branch=rselbach/study-room",
			},
			wantAbsent: []string{"Mid-buffer mode:"},
		},
		"notes mid-buffer mode when CurrentBuffer is set": {
			ctx: SystemContext{
				OS:            "darwin",
				Shell:         "zsh",
				CurrentBuffer: `awk '{print $1}' | grep "troy"`,
			},
			wantContain: []string{
				"Mid-buffer mode:",
				`Current shell buffer: awk '{print $1}' | grep "troy"`,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got := BuildSystemPrompt(tc.ctx)
			for _, want := range tc.wantContain {
				r.Contains(got, want)
			}
			for _, absent := range tc.wantAbsent {
				r.NotContains(got, absent)
			}
		})
	}
}
