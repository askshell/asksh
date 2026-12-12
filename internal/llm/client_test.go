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
		Tools:     ResponseTools(),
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

func TestStreamChatProviderDispatchAndUsage(t *testing.T) {
	tests := map[string]struct {
		provider string
		model    string
		handler  func(t *testing.T, w http.ResponseWriter, req *http.Request)
		wantText string
		wantErr  string
		wantIn   int
		wantOut  int
		wantCach int
	}{
		"openai sse emits usage and cost": {
			provider: "openai",
			model:    "gpt-4o-mini",
			handler: func(t *testing.T, w http.ResponseWriter, req *http.Request) {
				r := require.New(t)
				r.Equal("/v1/chat/completions", req.URL.Path)
				raw, _ := io.ReadAll(req.Body)
				var body map[string]any
				r.NoError(json.Unmarshal(raw, &body))
				r.Equal(map[string]any{"include_usage": true}, body["stream_options"])

				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Greendale\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500,\"prompt_tokens_details\":{\"cached_tokens\":200}}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			},
			wantText: "Greendale",
			wantIn:   1000,
			wantOut:  500,
			wantCach: 200,
		},
		"anthropic dispatch": {
			provider: "anthropic",
			model:    "claude-sonnet-4-20250514",
			handler: func(t *testing.T, w http.ResponseWriter, req *http.Request) {
				r := require.New(t)
				r.Equal("/v1/messages", req.URL.Path)
				r.Equal("secret", req.Header.Get("x-api-key"))

				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":400,\"cache_read_input_tokens\":100}}}\n\n")
				_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Troy\"}}\n\n")
				_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":100}}\n\n")
				_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			},
			wantText: "Troy",
			wantIn:   400,
			wantOut:  100,
			wantCach: 100,
		},
		"gemini dispatch": {
			provider: "gemini",
			model:    "gemini-2.5-flash",
			handler: func(t *testing.T, w http.ResponseWriter, req *http.Request) {
				r := require.New(t)
				r.Equal("/v1/models/gemini-2.5-flash:streamGenerateContent", req.URL.Path)
				r.Equal("sse", req.URL.Query().Get("alt"))

				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"text\":\"Abed\"}]}}],\"usageMetadata\":{\"promptTokenCount\":300,\"candidatesTokenCount\":50,\"cachedContentTokenCount\":30}}\n\n")
			},
			wantText: "Abed",
			wantIn:   300,
			wantOut:  50,
			wantCach: 30,
		},
		"unknown provider returns error": {
			provider: "city-college",
			model:    "m",
			wantErr:  "unknown provider",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if tc.handler != nil {
					tc.handler(t, w, req)
				}
			}))
			defer srv.Close()

			client := NewClient()
			var text string
			var gotUsage *Usage
			var done bool
			err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
				Provider: tc.provider,
				Model:    tc.model,
				BaseURL:  srv.URL + "/v1",
			}, "secret", ChatRequest{
				Messages: []Message{{Role: "user", Content: "hi"}},
			}, func(ev StreamEvent) {
				switch ev.Kind {
				case EventTextDelta:
					text += ev.Text
				case EventUsage:
					gotUsage = ev.Usage
				case EventDone:
					done = true
				}
			})

			if tc.wantErr != "" {
				r.Error(err)
				r.Contains(err.Error(), tc.wantErr)
				return
			}
			r.NoError(err)
			r.True(done)
			r.Equal(tc.wantText, text)
			r.NotNil(gotUsage)
			r.Equal(tc.wantIn, gotUsage.PromptTokens)
			r.Equal(tc.wantOut, gotUsage.CompletionTokens)
			r.Equal(tc.wantCach, gotUsage.CachedTokens)
			r.Greater(gotUsage.EstimatedCostUSD, 0.0)
		})
	}
}

func TestBuildSystemPromptMemoryAndProposePlanSchema(t *testing.T) {
	r := require.New(t)

	promptWithHeader := BuildSystemPrompt(SystemContext{
		OS:     "darwin",
		Memory: "Procedural memory:\n- [project] test_cmd: go test ./...",
	})
	r.Contains(promptWithHeader, "Procedural memory:\n- [project] test_cmd: go test ./...")
	r.NotContains(promptWithHeader, "Procedural memory:\nProcedural memory:")

	promptBare := BuildSystemPrompt(SystemContext{
		OS:     "linux",
		Memory: "- [global] pkg: uv",
	})
	r.Contains(promptBare, "Procedural memory:\n- [global] pkg: uv")

	defs := ResponseTools()
	var found bool
	for _, d := range defs {
		if d.Function.Name == "propose_plan" {
			found = true
			props := d.Function.Parameters["properties"].(map[string]any)
			r.Contains(props, "goal")
			r.Contains(props, "steps")
		}
	}
	r.True(found)
}
