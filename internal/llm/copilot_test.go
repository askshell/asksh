package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/copilotauth"
	"github.com/stretchr/testify/require"
)

type stubCopilotAuth struct {
	resolveFn func(ctx context.Context, explicitToken, explicitBaseURL string, forceRefresh bool) (string, string, error)
	preferred map[string]string
	recorded  map[string]string
}

func (s *stubCopilotAuth) Resolve(ctx context.Context, explicitToken, explicitBaseURL string, forceRefresh bool) (string, string, error) {
	return s.resolveFn(ctx, explicitToken, explicitBaseURL, forceRefresh)
}

func (s *stubCopilotAuth) PreferredEndpoint(model string) string {
	if s.preferred == nil {
		return ""
	}
	return s.preferred[model]
}

func (s *stubCopilotAuth) RecordEndpoint(model, endpoint string) {
	if s.recorded == nil {
		s.recorded = make(map[string]string)
	}
	s.recorded[model] = endpoint
}

func TestStreamCopilotHeadersInitiatorAndZeroCost(t *testing.T) {
	tests := map[string]struct {
		messages      []Message
		wantInitiator string
	}{
		"user turn": {
			messages: []Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: "list files"},
			},
			wantInitiator: "user",
		},
		"agent tool continuation": {
			messages: []Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: "list files"},
				{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: ToolCallFunction{Name: "read_file", Arguments: "{}"}}}},
				{Role: "tool", ToolCallID: "c1", Content: "ok"},
			},
			wantInitiator: "agent",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var gotHeaders http.Header
			var gotPath string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				gotPath = req.URL.Path
				gotHeaders = req.Header.Clone()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Troy\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1200,\"completion_tokens\":300}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			auth := &stubCopilotAuth{
				resolveFn: func(_ context.Context, _, _ string, _ bool) (string, string, error) {
					return "tid=copilot-session", srv.URL, nil
				},
			}
			client := NewClient().WithCopilotAuth(auth)

			var text string
			var gotUsage *Usage
			err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
				Provider: "copilot",
				Model:    "claude-sonnet-4",
			}, "", ChatRequest{Messages: tc.messages}, func(ev StreamEvent) {
				switch ev.Kind {
				case EventTextDelta:
					text += ev.Text
				case EventUsage:
					gotUsage = ev.Usage
				}
			})

			r.NoError(err)
			r.Equal("/chat/completions", gotPath)
			r.Equal("Troy", text)
			r.Equal("Bearer tid=copilot-session", gotHeaders.Get("Authorization"))
			r.Equal(copilotauth.CopilotIntegrationID, gotHeaders.Get("Copilot-Integration-Id"))
			r.Equal(copilotauth.EditorVersion, gotHeaders.Get("Editor-Version"))
			r.Equal(copilotauth.EditorPluginVersion, gotHeaders.Get("Editor-Plugin-Version"))
			r.Equal(copilotauth.OpenAIIntent, gotHeaders.Get("Openai-Intent"))
			r.Equal(copilotauth.GitHubAPIVersion, gotHeaders.Get("X-GitHub-Api-Version"))
			r.Equal(copilotauth.UserAgent, gotHeaders.Get("User-Agent"))
			r.Equal(tc.wantInitiator, gotHeaders.Get("X-Initiator"))
			r.NotNil(gotUsage)
			r.Equal(1200, gotUsage.PromptTokens)
			r.Equal(300, gotUsage.CompletionTokens)
			r.Zero(gotUsage.EstimatedCostUSD)
		})
	}
}

func TestStreamCopilotCodexRoutingAndEndpointFallback(t *testing.T) {
	t.Run("codex model routes directly to /responses", func(t *testing.T) {
		r := require.New(t)
		var gotPath string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			gotPath = req.URL.Path
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Codex ok\"}\n\n")
			_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":50,\"output_tokens\":10}}}\n\n")
		}))
		defer srv.Close()

		auth := &stubCopilotAuth{
			resolveFn: func(_ context.Context, _, _ string, _ bool) (string, string, error) {
				return "tid=codex", srv.URL, nil
			},
		}
		client := NewClient().WithCopilotAuth(auth)

		var text string
		var gotUsage *Usage
		err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
			Provider: "copilot",
			Model:    "gpt-5.3-codex",
		}, "", ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) {
			switch ev.Kind {
			case EventTextDelta:
				text += ev.Text
			case EventUsage:
				gotUsage = ev.Usage
			}
		})

		r.NoError(err)
		r.Equal("/responses", gotPath)
		r.Equal("Codex ok", text)
		r.NotNil(gotUsage)
		r.Zero(gotUsage.EstimatedCostUSD)
	})

	t.Run("400 unsupported_api_for_model falls back /chat/completions -> /responses and caches", func(t *testing.T) {
		r := require.New(t)
		var paths []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			paths = append(paths, req.URL.Path)
			if req.URL.Path == "/chat/completions" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":{"code":"unsupported_api_for_model","message":"model is not accessible via the /chat/completions endpoint"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Fallback ok\"}\n\n")
			_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		}))
		defer srv.Close()

		auth := &stubCopilotAuth{
			resolveFn: func(_ context.Context, _, _ string, _ bool) (string, string, error) {
				return "tid=tok", srv.URL, nil
			},
		}
		client := NewClient().WithCopilotAuth(auth)

		var text string
		err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
			Provider: "copilot",
			Model:    "gpt-5.1-preview",
		}, "", ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) {
			if ev.Kind == EventTextDelta {
				text += ev.Text
			}
		})

		r.NoError(err)
		r.Equal([]string{"/chat/completions", "/responses"}, paths)
		r.Equal("Fallback ok", text)
		r.Equal("/responses", auth.recorded["gpt-5.1-preview"])
	})

	t.Run("400 unsupported_api_for_model falls back /responses -> /chat/completions and caches", func(t *testing.T) {
		r := require.New(t)
		var paths []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			paths = append(paths, req.URL.Path)
			if req.URL.Path == "/responses" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":{"code":"unsupported_api_for_model","message":"model is not accessible via the /responses endpoint"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Chat ok\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		auth := &stubCopilotAuth{
			resolveFn: func(_ context.Context, _, _ string, _ bool) (string, string, error) {
				return "tid=tok", srv.URL, nil
			},
			preferred: map[string]string{"codex-legacy": "/responses"},
		}
		client := NewClient().WithCopilotAuth(auth)

		var text string
		err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
			Provider: "copilot",
			Model:    "codex-legacy",
		}, "", ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) {
			if ev.Kind == EventTextDelta {
				text += ev.Text
			}
		})

		r.NoError(err)
		r.Equal([]string{"/responses", "/chat/completions"}, paths)
		r.Equal("Chat ok", text)
		r.Equal("/chat/completions", auth.recorded["codex-legacy"])
	})
}

func TestStreamCopilot401RefreshRetryOnce(t *testing.T) {
	r := require.New(t)
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			r.Equal("Bearer tid=stale", req.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":{"message":"expired token"}}`)
			return
		}
		r.Equal("Bearer tid=fresh", req.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Refreshed!\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var forceFlags []bool
	auth := &stubCopilotAuth{
		resolveFn: func(_ context.Context, _, _ string, forceRefresh bool) (string, string, error) {
			forceFlags = append(forceFlags, forceRefresh)
			if forceRefresh {
				return "tid=fresh", srv.URL, nil
			}
			return "tid=stale", srv.URL, nil
		},
	}
	client := NewClient().WithCopilotAuth(auth)

	var text string
	err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
		Provider: "copilot",
		Model:    "gpt-4o",
	}, "", ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, func(ev StreamEvent) {
		if ev.Kind == EventTextDelta {
			text += ev.Text
		}
	})

	r.NoError(err)
	r.Equal("Refreshed!", text)
	r.Equal([]bool{false, true}, forceFlags)
	r.Equal(int32(2), calls.Load())
}
