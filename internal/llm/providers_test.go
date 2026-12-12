package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rselbach/asksh/internal/config"
	"github.com/stretchr/testify/require"
)

func TestParseAndInferProvider(t *testing.T) {
	parseTests := map[string]struct {
		raw     string
		want    Provider
		wantErr bool
	}{
		"empty defaults to openai": {raw: "", want: ProviderOpenAI},
		"openai":                   {raw: "openai", want: ProviderOpenAI},
		"openai compatible":        {raw: "openai-compatible", want: ProviderOpenAI},
		"anthropic":                {raw: "Anthropic", want: ProviderAnthropic},
		"claude alias":             {raw: "claude", want: ProviderAnthropic},
		"gemini":                   {raw: "gemini", want: ProviderGemini},
		"google alias":             {raw: "Google", want: ProviderGemini},
		"openai responses":         {raw: "openai-responses", want: ProviderOpenAIResponses},
		"responses alias":          {raw: "responses", want: ProviderOpenAIResponses},
		"copilot":                  {raw: "copilot", want: ProviderCopilot},
		"github-copilot alias":     {raw: "github-copilot", want: ProviderCopilot},
		"unknown errors":           {raw: "inspector-spacetime", wantErr: true},
	}
	for name, tc := range parseTests {
		t.Run("parse/"+name, func(t *testing.T) {
			r := require.New(t)
			got, err := ParseProvider(tc.raw)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}

	inferTests := map[string]struct {
		model   string
		baseURL string
		want    Provider
	}{
		"anthropic url": {
			model:   "custom-alias",
			baseURL: "https://api.anthropic.com/v1",
			want:    ProviderAnthropic,
		},
		"gemini url": {
			model:   "custom-alias",
			baseURL: "https://generativelanguage.googleapis.com/v1beta",
			want:    ProviderGemini,
		},
		"copilot url": {
			model:   "claude-sonnet-4",
			baseURL: "https://api.githubcopilot.com",
			want:    ProviderCopilot,
		},
		"openrouter anthropic keeps openai": {
			model:   "anthropic/claude-sonnet-4",
			baseURL: "https://openrouter.ai/api/v1",
			want:    ProviderOpenAI,
		},
		"claude model prefix": {
			model: "claude-sonnet-4-20250514",
			want:  ProviderAnthropic,
		},
		"gemini model prefix": {
			model: "models/gemini-2.5-flash",
			want:  ProviderGemini,
		},
		"gpt defaults to openai": {
			model: "gpt-4o-mini",
			want:  ProviderOpenAI,
		},
	}
	for name, tc := range inferTests {
		t.Run("infer/"+name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, InferProvider(tc.model, tc.baseURL))
		})
	}
}

func TestProviderURLs(t *testing.T) {
	anthropicTests := map[string]struct {
		base    string
		want    string
		wantErr bool
	}{
		"appends messages":      {base: "https://api.anthropic.com/v1", want: "https://api.anthropic.com/v1/messages"},
		"preserves messages":    {base: "https://api.anthropic.com/v1/messages/", want: "https://api.anthropic.com/v1/messages"},
		"empty base_url errors": {base: "", wantErr: true},
		"missing scheme errors": {base: "api.anthropic.com/v1", wantErr: true},
	}
	for name, tc := range anthropicTests {
		t.Run("anthropic/"+name, func(t *testing.T) {
			r := require.New(t)
			got, err := AnthropicMessagesURL(tc.base)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}

	geminiTests := map[string]struct {
		base    string
		model   string
		want    string
		wantErr bool
	}{
		"standard v1beta": {
			base:  "https://generativelanguage.googleapis.com/v1beta",
			model: "gemini-2.5-flash",
			want:  "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
		},
		"strips models prefix": {
			base:  "https://generativelanguage.googleapis.com/v1beta/",
			model: "models/gemini-2.5-pro",
			want:  "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse",
		},
		"missing model": {
			base:    "https://generativelanguage.googleapis.com/v1beta",
			model:   "",
			wantErr: true,
		},
		"missing base": {
			base:    "",
			model:   "gemini-2.5-flash",
			wantErr: true,
		},
	}
	for name, tc := range geminiTests {
		t.Run("gemini/"+name, func(t *testing.T) {
			r := require.New(t)
			got, err := GeminiStreamURL(tc.base, tc.model)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}

	responsesTests := map[string]struct {
		base    string
		want    string
		wantErr bool
	}{
		"appends responses":     {base: "https://api.openai.com/v1", want: "https://api.openai.com/v1/responses"},
		"preserves responses":   {base: "https://api.githubcopilot.com/responses/", want: "https://api.githubcopilot.com/responses"},
		"empty base_url errors": {base: "", wantErr: true},
	}
	for name, tc := range responsesTests {
		t.Run("responses/"+name, func(t *testing.T) {
			r := require.New(t)
			got, err := ResponsesURL(tc.base)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

func TestStreamAnthropicTextToolCallsAndUsage(t *testing.T) {
	r := require.New(t)

	var gotPath string
	var gotKey string
	var gotVersion string
	var gotCustom string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotPath = req.URL.Path
		gotKey = req.Header.Get("x-api-key")
		gotVersion = req.Header.Get("anthropic-version")
		gotCustom = req.Header.Get("X-Greendale-Auth")
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_greendale\",\"usage\":{\"input_tokens\":1000,\"cache_read_input_tokens\":200,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Troy and \"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Abed \"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_01\",\"name\":\"read_file\",\"input\":{}}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_path\\\":\\\"study\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"group.txt\\\"}\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_02\",\"name\":\"read_file\",\"input\":{\"file_path\":\"studyroom.txt\"}}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":250}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, ev := range events {
			_, _ = fmt.Fprint(w, ev)
		}
	}))
	defer srv.Close()

	ep := config.ResolvedEndpoint{
		Model:   "claude-sonnet-4-20250514",
		BaseURL: srv.URL + "/v1",
		Headers: map[string]string{
			"X-Greendale-Auth": "dean-{{api_key}}",
		},
		Body: map[string]any{
			"temperature": 0.2,
		},
	}

	req := ChatRequest{
		Messages: []Message{
			{Role: "system", Content: "You are Abed in Study Room F."},
			{Role: "system", Content: "Keep output concise."},
			{Role: "user", Content: "Check the blanket fort inventory"},
			{
				Role:    "assistant",
				Content: "Reading inventory.",
				ToolCalls: []ToolCall{
					{ID: "call_troy", Type: "function", Function: ToolCallFunction{Name: "read_file", Arguments: `{"file_path":"blanket.txt"}`}},
					{ID: "call_abed", Type: "function", Function: ToolCallFunction{Name: "read_file", Arguments: `{"file_path":"pillow.txt"}`}},
				},
			},
			{Role: "tool", ToolCallID: "call_troy", Content: "20 blankets"},
			{Role: "tool", ToolCallID: "call_abed", Content: "15 pillows"},
		},
		Tools: append(ResponseTools(), NewTool("read_file", "Read file", map[string]any{"file_path": map[string]any{"type": "string"}}, "file_path")),
	}

	var text string
	var calls []ToolCall
	var gotUsage *Usage
	var done bool

	err := StreamAnthropic(context.Background(), srv.Client(), ep, "secret-key", req, func(ev StreamEvent) {
		switch ev.Kind {
		case EventTextDelta:
			text += ev.Text
		case EventToolCallsReady:
			calls = ev.ToolCalls
		case EventUsage:
			gotUsage = ev.Usage
		case EventDone:
			done = true
		}
	})
	r.NoError(err)
	r.True(done)
	r.Equal("/v1/messages", gotPath)
	r.Equal("secret-key", gotKey)
	r.Equal(anthropicAPIVersion, gotVersion)
	r.Equal("dean-secret-key", gotCustom)

	r.Equal("claude-sonnet-4-20250514", gotBody["model"])
	r.Equal(true, gotBody["stream"])
	r.Equal(float64(defaultAnthropicMaxToken), gotBody["max_tokens"])
	r.Equal(0.2, gotBody["temperature"])
	r.Equal("You are Abed in Study Room F.\n\nKeep output concise.", gotBody["system"])

	// Consecutive tool messages must be merged into a single user message with two tool_result blocks.
	msgs, ok := gotBody["messages"].([]any)
	r.True(ok)
	r.Len(msgs, 3)
	lastUser := msgs[2].(map[string]any)
	r.Equal("user", lastUser["role"])
	lastBlocks := lastUser["content"].([]any)
	r.Len(lastBlocks, 2)
	r.Equal("tool_result", lastBlocks[0].(map[string]any)["type"])
	r.Equal("call_troy", lastBlocks[0].(map[string]any)["tool_use_id"])
	r.Equal("call_abed", lastBlocks[1].(map[string]any)["tool_use_id"])

	tools, ok := gotBody["tools"].([]any)
	r.True(ok)
	r.NotEmpty(tools)
	firstTool := tools[0].(map[string]any)
	r.Equal("suggest_command", firstTool["name"])
	r.Contains(firstTool, "input_schema")

	r.Equal("Troy and Abed ", text)
	r.Len(calls, 2)
	r.Equal("toolu_01", calls[0].ID)
	r.Equal("read_file", calls[0].Function.Name)
	r.JSONEq(`{"file_path":"studygroup.txt"}`, calls[0].Function.Arguments)
	r.Equal("toolu_02", calls[1].ID)
	r.Equal("read_file", calls[1].Function.Name)
	r.JSONEq(`{"file_path":"studyroom.txt"}`, calls[1].Function.Arguments)

	r.NotNil(gotUsage)
	r.Equal(1000, gotUsage.PromptTokens)
	r.Equal(250, gotUsage.CompletionTokens)
	r.Equal(200, gotUsage.CachedTokens)
	r.Greater(gotUsage.EstimatedCostUSD, 0.0)
}

func TestStreamAnthropicErrors(t *testing.T) {
	tests := map[string]struct {
		status  int
		apiKey  string
		body    string
		wantErr string
	}{
		"401 without api key": {
			status:  http.StatusUnauthorized,
			apiKey:  "",
			body:    `{"error":{"message":"missing x-api-key"}}`,
			wantErr: "authentication required (401): set api_key in config.toml or ASKSH_API_KEY: missing x-api-key",
		},
		"403 with api key": {
			status:  http.StatusForbidden,
			apiKey:  "bad-key",
			body:    `{"error":{"message":"forbidden for Dean Pelton"}}`,
			wantErr: "authentication failed (403): check api_key in config.toml or ASKSH_API_KEY: forbidden for Dean Pelton",
		},
		"sse error event": {
			status:  http.StatusOK,
			apiKey:  "ok",
			body:    "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Study room overloaded\"}}\n\n",
			wantErr: "Study room overloaded",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			var done bool
			err := StreamAnthropic(context.Background(), srv.Client(), config.ResolvedEndpoint{
				Model:   "claude-sonnet-4",
				BaseURL: srv.URL + "/v1",
			}, tc.apiKey, ChatRequest{
				Messages: []Message{{Role: "user", Content: "hi"}},
			}, func(ev StreamEvent) {
				if ev.Kind == EventDone {
					done = true
				}
			})
			r.Error(err)
			r.Contains(err.Error(), tc.wantErr)
			r.False(done)
		})
	}
}

func TestStreamGeminiTextToolCallsAndUsage(t *testing.T) {
	r := require.New(t)

	var gotPath string
	var gotQuery string
	var gotAPIKey string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotPath = req.URL.Path
		gotQuery = req.URL.RawQuery
		gotAPIKey = req.Header.Get("x-goog-api-key")
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"internal reasoning\"},{\"text\":\"Cool. \"}]}}],\"usageMetadata\":{\"promptTokenCount\":500,\"candidatesTokenCount\":10,\"cachedContentTokenCount\":100}}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Cool cool cool.\"},{\"functionCall\":{\"name\":\"suggest_command\",\"args\":{\"command\":\"echo greendale\",\"danger\":\"low\",\"confidence\":\"high\"}}}]}}],\"usageMetadata\":{\"promptTokenCount\":500,\"candidatesTokenCount\":40,\"cachedContentTokenCount\":100}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ep := config.ResolvedEndpoint{
		Model:   "gemini-2.5-flash",
		BaseURL: srv.URL + "/v1beta",
	}

	req := ChatRequest{
		Messages: []Message{
			{Role: "system", Content: "Welcome to Greendale Community College."},
			{Role: "user", Content: "List Annie's notes"},
			{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{ID: "call_annie", Type: "function", Function: ToolCallFunction{Name: "read_file", Arguments: `{"file_path":"notes.md"}`}},
				},
			},
			{Role: "tool", ToolCallID: "call_annie", Content: `{"lines":["spanish 101"]}`},
		},
		Tools: ResponseTools(),
	}

	var text string
	var calls []ToolCall
	var gotUsage *Usage
	var done bool

	err := StreamGemini(context.Background(), srv.Client(), ep, "goog-secret", req, func(ev StreamEvent) {
		switch ev.Kind {
		case EventTextDelta:
			text += ev.Text
		case EventToolCallsReady:
			calls = ev.ToolCalls
		case EventUsage:
			gotUsage = ev.Usage
		case EventDone:
			done = true
		}
	})
	r.NoError(err)
	r.True(done)
	r.Equal("/v1beta/models/gemini-2.5-flash:streamGenerateContent", gotPath)
	r.Equal("alt=sse", gotQuery)
	r.Equal("goog-secret", gotAPIKey)

	sysInst := gotBody["systemInstruction"].(map[string]any)
	sysParts := sysInst["parts"].([]any)
	r.Equal("Welcome to Greendale Community College.", sysParts[0].(map[string]any)["text"])

	contents := gotBody["contents"].([]any)
	r.Len(contents, 3)
	modelTurn := contents[1].(map[string]any)
	r.Equal("model", modelTurn["role"])
	modelParts := modelTurn["parts"].([]any)
	r.Equal("read_file", modelParts[0].(map[string]any)["functionCall"].(map[string]any)["name"])

	toolRespTurn := contents[2].(map[string]any)
	r.Equal("user", toolRespTurn["role"])
	respPart := toolRespTurn["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
	r.Equal("read_file", respPart["name"])
	r.Equal([]any{"spanish 101"}, respPart["response"].(map[string]any)["lines"])

	tools := gotBody["tools"].([]any)
	r.Len(tools, 1)
	decls := tools[0].(map[string]any)["functionDeclarations"].([]any)
	r.NotEmpty(decls)

	r.Equal("Cool. Cool cool cool.", text)
	r.Len(calls, 1)
	r.Equal("call_0", calls[0].ID)
	r.Equal("suggest_command", calls[0].Function.Name)
	r.JSONEq(`{"command":"echo greendale","danger":"low","confidence":"high"}`, calls[0].Function.Arguments)

	r.NotNil(gotUsage)
	r.Equal(500, gotUsage.PromptTokens)
	r.Equal(40, gotUsage.CompletionTokens)
	r.Equal(100, gotUsage.CachedTokens)
	r.Greater(gotUsage.EstimatedCostUSD, 0.0)
}

func TestStreamGeminiErrors(t *testing.T) {
	tests := map[string]struct {
		status  int
		apiKey  string
		body    string
		wantErr string
	}{
		"401 without api key": {
			status:  http.StatusUnauthorized,
			apiKey:  "",
			body:    `{"error":{"message":"API key missing"}}`,
			wantErr: "authentication required (401)",
		},
		"stream error payload": {
			status:  http.StatusOK,
			apiKey:  "goog-key",
			body:    "data: {\"error\":{\"code\":500,\"message\":\"Changlorious failure\"}}\n\n",
			wantErr: "Changlorious failure",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			err := StreamGemini(context.Background(), srv.Client(), config.ResolvedEndpoint{
				Model:   "gemini-2.5-flash",
				BaseURL: srv.URL + "/v1beta",
			}, tc.apiKey, ChatRequest{
				Messages: []Message{{Role: "user", Content: "hi"}},
			}, nil)
			r.Error(err)
			r.Contains(err.Error(), tc.wantErr)
		})
	}
}

func TestSelectModel(t *testing.T) {
	opts := RoutingOptions{
		Enabled:     true,
		FastModel:   "gemini-2.5-flash",
		StrongModel: "claude-sonnet-4",
	}
	const fallback = "gpt-4o"

	tests := map[string]struct {
		prompt        string
		hasPriorTools bool
		hasBuffer     bool
		opts          RoutingOptions
		want          string
	}{
		"disabled returns fallback": {
			prompt: "list files",
			opts:   RoutingOptions{Enabled: false, FastModel: "fast", StrongModel: "strong"},
			want:   fallback,
		},
		"empty fast and strong returns fallback": {
			prompt: "list files",
			opts:   RoutingOptions{Enabled: true},
			want:   fallback,
		},
		"short one-liner selects fast": {
			prompt: "find all pdf files modified today",
			opts:   opts,
			want:   "gemini-2.5-flash",
		},
		"buffer completion selects fast": {
			prompt:    "sort by size descending",
			hasBuffer: true,
			opts:      opts,
			want:      "gemini-2.5-flash",
		},
		"word prefix does not match fix": {
			prompt: "add prefix troy- to txt files",
			opts:   opts,
			want:   "gemini-2.5-flash",
		},
		"active tool loop selects strong": {
			prompt:        "check status",
			hasPriorTools: true,
			opts:          opts,
			want:          "claude-sonnet-4",
		},
		"debug keyword selects strong": {
			prompt: "debug why make test fails in study room",
			opts:   opts,
			want:   "claude-sonnet-4",
		},
		"fix keyword with buffer selects strong": {
			prompt:    "fix this jq filter",
			hasBuffer: true,
			opts:      opts,
			want:      "claude-sonnet-4",
		},
		"multiline prompt selects strong": {
			prompt: "line one\nline two",
			opts:   opts,
			want:   "claude-sonnet-4",
		},
		"long prompt selects strong": {
			prompt: strings.Repeat("greendale ", 20),
			opts:   opts,
			want:   "claude-sonnet-4",
		},
		"missing strong model falls back": {
			prompt:        "debug crash",
			hasPriorTools: true,
			opts:          RoutingOptions{Enabled: true, FastModel: "gemini-2.5-flash"},
			want:          fallback,
		},
		"empty prompt without buffer falls back": {
			prompt: "",
			opts:   opts,
			want:   fallback,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got := SelectModel(tc.prompt, tc.hasPriorTools, tc.hasBuffer, tc.opts, fallback)
			r.Equal(tc.want, got)
		})
	}
}

func TestEstimateCostUSD(t *testing.T) {
	tests := map[string]struct {
		model string
		usage Usage
		want  float64
	}{
		"claude sonnet 4 with cache": {
			model: "claude-sonnet-4-20250514",
			usage: Usage{PromptTokens: 1_000_000, CachedTokens: 500_000, CompletionTokens: 1_000_000},
			want:  1.50 + 0.15 + 15.00,
		},
		"openrouter prefixed claude opus": {
			model: "anthropic/claude-opus-4",
			usage: Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000},
			want:  90.00,
		},
		"gpt-4o-mini matches before gpt-4o": {
			model: "gpt-4o-mini",
			usage: Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000},
			want:  0.75,
		},
		"gemini 2.5 flash": {
			model: "models/gemini-2.5-flash",
			usage: Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000},
			want:  2.80,
		},
		"unknown model returns zero": {
			model: "greendale-air-vent-7b",
			usage: Usage{PromptTokens: 5000, CompletionTokens: 1000},
			want:  0,
		},
		"negative tokens clamped": {
			model: "gpt-4o",
			usage: Usage{PromptTokens: -10, CompletionTokens: -5, CachedTokens: -2},
			want:  0,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.InDelta(tc.want, EstimateCostUSD(tc.model, tc.usage), 1e-9)
		})
	}
}

func TestStreamResponsesTextToolCallsAndUsage(t *testing.T) {
	r := require.New(t)

	var gotPath string
	var gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotPath = req.URL.Path
		gotAuth = req.Header.Get("Authorization")
		raw, _ := io.ReadAll(req.Body)
		r.NoError(json.Unmarshal(raw, &gotBody))

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":\"Six seasons \"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":\"and a movie.\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"text\":\"Six seasons and a movie.\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_abed\",\"name\":\"suggest_command\",\"arguments\":\"\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"item_id\":\"fc_1\",\"delta\":\"{\\\"command\\\":\\\"ls\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"item_id\":\"fc_1\",\"delta\":\" -la\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"output_index\":1,\"item_id\":\"fc_1\",\"arguments\":\"{\\\"command\\\":\\\"ls -la\\\",\\\"danger\\\":\\\"low\\\",\\\"confidence\\\":\\\"high\\\"}\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":500,\"output_tokens\":80,\"input_tokens_details\":{\"cached_tokens\":100}}}}\n\n")
	}))
	defer srv.Close()

	req := ChatRequest{
		Messages: []Message{
			{Role: "system", Content: "You are asksh at Greendale."},
			{Role: "user", Content: "check files"},
			{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "call_prev",
					Type:     "function",
					Function: ToolCallFunction{Name: "read_file", Arguments: `{"file_path":"study.txt"}`},
				}},
			},
			{Role: "tool", ToolCallID: "call_prev", Content: "dean pelton notes"},
		},
		Tools: ResponseTools(),
	}

	var text string
	var calls []ToolCall
	var gotUsage *Usage
	var done bool

	client := NewClient()
	err := client.StreamChat(context.Background(), config.ResolvedEndpoint{
		Provider: "openai-responses",
		Model:    "gpt-5",
		BaseURL:  srv.URL + "/v1",
	}, "sk-troy", req, func(ev StreamEvent) {
		switch ev.Kind {
		case EventTextDelta:
			text += ev.Text
		case EventToolCallsReady:
			calls = ev.ToolCalls
		case EventUsage:
			gotUsage = ev.Usage
		case EventDone:
			done = true
		}
	})

	r.NoError(err)
	r.True(done)
	r.Equal("/v1/responses", gotPath)
	r.Equal("Bearer sk-troy", gotAuth)
	r.Equal("You are asksh at Greendale.", gotBody["instructions"])
	r.Equal(false, gotBody["store"])
	r.Equal(true, gotBody["stream"])

	input := gotBody["input"].([]any)
	r.Len(input, 3)
	r.Equal("message", input[0].(map[string]any)["type"])
	r.Equal("function_call", input[1].(map[string]any)["type"])
	r.Equal("call_prev", input[1].(map[string]any)["call_id"])
	r.Equal("function_call_output", input[2].(map[string]any)["type"])
	r.Equal("dean pelton notes", input[2].(map[string]any)["output"])

	tools := gotBody["tools"].([]any)
	r.NotEmpty(tools)
	firstTool := tools[0].(map[string]any)
	r.Equal("function", firstTool["type"])
	r.NotEmpty(firstTool["name"])
	r.NotContains(firstTool, "function")
	r.NotContains(firstTool, "strict")

	r.Equal("Six seasons and a movie.", text)
	r.Len(calls, 1)
	r.Equal("call_abed", calls[0].ID)
	r.Equal("suggest_command", calls[0].Function.Name)
	r.JSONEq(`{"command":"ls -la","danger":"low","confidence":"high"}`, calls[0].Function.Arguments)
	r.NotNil(gotUsage)
	r.Equal(500, gotUsage.PromptTokens)
	r.Equal(80, gotUsage.CompletionTokens)
	r.Equal(100, gotUsage.CachedTokens)
	r.Greater(gotUsage.EstimatedCostUSD, 0.0)
}

func TestStreamResponsesFailedEvent(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"message\":\"darkest timeline\"}}}\n\n")
	}))
	defer srv.Close()

	err := StreamResponses(context.Background(), srv.Client(), config.ResolvedEndpoint{
		Model:   "gpt-5",
		BaseURL: srv.URL,
	}, "sk-test", ChatRequest{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, nil)
	r.Error(err)
	r.Contains(err.Error(), "darkest timeline")
}

func TestResponsesRequiresCompletion(t *testing.T) {
	const call = "data: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"abed","name":"suggest_command","arguments":"{\"command\":\"pwd\"}"}}` + "\n\n"
	for name, tc := range map[string]struct {
		end       string
		wantCalls int
	}{
		"complete":     {end: `{"type":"response.completed","response":{"status":"completed"}}`, wantCalls: 1},
		"incomplete":   {end: `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`},
		"disconnected": {},
		"malformed":    {end: `{"type":`},
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			stream := call
			if tc.end != "" {
				stream += "data: " + tc.end + "\n\n"
			}
			var calls []ToolCall
			var done bool
			err := (ChatRequest{Tools: ResponseTools()}).parseResponsesSSE(t.Context(), strings.NewReader(stream), "codex", false, func(ev StreamEvent) {
				calls = append(calls, ev.ToolCalls...)
				done = done || ev.Kind == EventDone
			})
			r.Len(calls, tc.wantCalls)
			r.Equal(tc.wantCalls > 0, done)
			if done {
				r.NoError(err)
			} else {
				r.Error(err)
			}
		})
	}
}

func TestInterruptedToolStreams(t *testing.T) {
	req := ChatRequest{Tools: []ToolDefinition{NewTool("shell_history", "Search shell history", nil)}}
	for name, tc := range map[string]struct {
		parse func(context.Context, io.Reader, string, func(StreamEvent)) error
		data  string
	}{
		"chat": {func(ctx context.Context, r io.Reader, model string, emit func(StreamEvent)) error {
			return req.parseSSEStream(ctx, r, model, true, emit)
		}, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"shell_history","arguments":"{}"}}]}}]}`},
		"anthropic": {req.parseAnthropicSSE, `{"type":"content_block_start","content_block":{"type":"tool_use","name":"shell_history","input":{}}}`},
		"gemini":    {req.parseGeminiSSE, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"shell_history","args":{}}}]}}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.parse(t.Context(), strings.NewReader("data: "+tc.data+"\n\n"), "abed", func(ev StreamEvent) {
				t.Errorf("unexpected event %v", ev.Kind)
			})
			require.Error(t, err)
		})
	}
}

func TestCompletedResponseReplacesPreview(t *testing.T) {
	const preview = `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"troy","name":"suggest_command","arguments":"{\"command\":\"pwd\"}"}}`
	const suggestion = `{"type":"function_call","call_id":"abed","name":"suggest_command","arguments":"{\"command\":\"ls\"}"}`
	const inspection = `{"type":"function_call","call_id":"troy","name":"read_file","arguments":"{}"}`
	for name, tc := range map[string]struct {
		output    string
		wantError bool
		wantCalls int
	}{
		"final command":                   {suggestion, false, 1},
		"withdrawn":                       {"", false, 0},
		"blank command":                   {strings.Replace(suggestion, "ls", "  ", 1), true, 0},
		"duplicate id":                    {inspection + "," + inspection, true, 0},
		"two suggestions":                 {suggestion + "," + strings.Replace(suggestion, "abed", "troy", 1), true, 0},
		"invalid second call":             {inspection + `,{"type":"function_call","call_id":"abed","name":"read_file","arguments":"{"}`, true, 0},
		"mixed suggestion and inspection": {suggestion + "," + inspection, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			req := ChatRequest{Tools: append(ResponseTools(), NewTool("read_file", "Read file", nil))}
			input := preview + "\n\ndata: " + `{"type":"response.completed","response":{"status":"completed","output":[` + tc.output + `]}}` + "\n\n"
			var calls []ToolCall
			var done bool
			err := req.parseResponsesSSE(t.Context(), strings.NewReader(input), "codex", false, func(ev StreamEvent) {
				calls = append(calls, ev.ToolCalls...)
				done = done || ev.Kind == EventDone
			})
			r.Equal(tc.wantError, err != nil)
			r.Equal(!tc.wantError, done)
			r.Len(calls, tc.wantCalls)
			if len(calls) > 0 {
				r.Equal("abed", calls[0].ID)
				r.JSONEq(`{"command":"ls"}`, calls[0].Function.Arguments)
			}
		})
	}
}
