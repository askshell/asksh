package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rselbach/asksh/internal/config"
)

// UserAgent identifies asksh on outbound LLM HTTP requests.
const UserAgent = "asksh/0.1.0"

// CopilotAuth resolves short-lived GitHub Copilot tokens and remembers per-model endpoint preferences.
type CopilotAuth interface {
	Resolve(ctx context.Context, explicitToken, explicitBaseURL string, forceRefresh bool) (token string, baseURL string, err error)
	PreferredEndpoint(model string) string
	RecordEndpoint(model, endpoint string)
}

// Client calls configured LLM provider endpoints over HTTP SSE.
type Client struct {
	http        *http.Client
	copilotAuth CopilotAuth
}

// NewClient returns a Client with sensible transport timeouts and no overall request deadline (streams may run long).
func NewClient() *Client {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	return &Client{
		http: &http.Client{Transport: transport},
	}
}

// WithCopilotAuth configures Copilot OAuth/session resolution on c.
func (c *Client) WithCopilotAuth(auth CopilotAuth) *Client {
	c.copilotAuth = auth
	return c
}

// ChatCompletionsURL appends /chat/completions to baseURL, preserving any existing path prefix.
func ChatCompletionsURL(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", errors.New("base_url is not configured")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid base_url %q: %w", raw, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("base_url %q must include scheme and host", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/chat/completions"
	return u.String(), nil
}

// IsOpenCodeHost reports whether host belongs to opencode.ai.
func IsOpenCodeHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "opencode.ai" || strings.HasSuffix(h, ".opencode.ai")
}

// StreamChat posts a streaming request to the configured provider and emits incremental events.
func (c *Client) StreamChat(
	ctx context.Context,
	ep config.ResolvedEndpoint,
	apiKey string,
	req ChatRequest,
	emit func(StreamEvent),
) error {
	if emit == nil {
		emit = func(StreamEvent) {}
	}
	provider, err := ParseProvider(ep.Provider)
	if err != nil {
		return err
	}
	switch provider {
	case ProviderAnthropic:
		return StreamAnthropic(ctx, c.http, ep, apiKey, req, emit)
	case ProviderGemini:
		return StreamGemini(ctx, c.http, ep, apiKey, req, emit)
	case ProviderOpenAIResponses:
		return StreamResponses(ctx, c.http, ep, apiKey, req, emit)
	case ProviderCopilot:
		return c.streamCopilot(ctx, ep, apiKey, req, emit)
	default:
		return streamChatCompletions(ctx, c.http, ep, apiKey, nil, req, true, emit)
	}
}

func streamChatCompletions(
	ctx context.Context,
	httpClient *http.Client,
	ep config.ResolvedEndpoint,
	apiKey string,
	defaultHeaders map[string]string,
	req ChatRequest,
	estimateCost bool,
	emit func(StreamEvent),
) error {
	endpoint, err := ChatCompletionsURL(ep.BaseURL)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ep.Model) == "" {
		return errors.New("model is not configured")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if emit == nil {
		emit = func(StreamEvent) {}
	}

	payload := make(map[string]any, len(ep.Body)+5)
	for k, v := range ep.Body {
		payload[k] = v
	}
	payload["model"] = ep.Model
	payload["messages"] = req.Messages
	payload["stream"] = true
	if _, ok := payload["stream_options"]; !ok {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(req.Tools) > 0 {
		payload["tools"] = req.Tools
	}

	headers := maps.Clone(defaultHeaders)
	if headers == nil {
		headers = make(map[string]string)
	}
	if req.SessionID != "" {
		if parsed, parseErr := url.Parse(endpoint); parseErr == nil && IsOpenCodeHost(parsed.Hostname()) {
			headers["x-opencode-session"] = req.SessionID
		}
	}
	if apiKey != "" && headers["Authorization"] == "" {
		headers["Authorization"] = "Bearer " + apiKey
	}

	resp, err := postProviderSSE(ctx, httpClient, endpoint, payload, headers, ep.Headers, apiKey)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	return req.parseSSEStream(ctx, resp.Body, ep.Model, estimateCost, emit)
}

type apiStatusError struct {
	statusCode int
	code       string
	message    string
	err        error
}

func (e *apiStatusError) Error() string {
	return e.err.Error()
}

func (e *apiStatusError) Unwrap() error {
	return e.err
}

func readAPIStatusError(resp *http.Response, apiKey string) error {
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		code, msg := extractAPIErrorDetails(rawErr)
		var inner error
		if apiKey == "" {
			inner = fmt.Errorf("authentication required (%d): set api_key in config.toml or ASKSH_API_KEY%s", resp.StatusCode, suffixIfNonEmpty(msg))
		} else {
			inner = fmt.Errorf("authentication failed (%d): check api_key in config.toml or ASKSH_API_KEY%s", resp.StatusCode, suffixIfNonEmpty(msg))
		}
		return &apiStatusError{
			statusCode: resp.StatusCode,
			code:       code,
			message:    msg,
			err:        inner,
		}
	}
	rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	code, msg := extractAPIErrorDetails(rawErr)
	if msg == "" {
		msg = strings.TrimSpace(string(rawErr))
	}
	return &apiStatusError{
		statusCode: resp.StatusCode,
		code:       code,
		message:    msg,
		err:        fmt.Errorf("LLM API error (%d): %s", resp.StatusCode, msg),
	}
}

func suffixIfNonEmpty(s string) string {
	if s == "" {
		return ""
	}
	return ": " + s
}

func extractAPIErrorDetails(body []byte) (code, msg string) {
	var parsed struct {
		Error struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", ""
	}
	if s, ok := parsed.Error.Code.(string); ok {
		code = s
	} else if s, ok := parsed.Code.(string); ok {
		code = s
	}
	msg = parsed.Error.Message
	if msg == "" {
		msg = parsed.Message
	}
	return code, msg
}

type sseUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type sseChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *sseUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (req ChatRequest) parseSSEStream(ctx context.Context, r io.Reader, model string, estimateCost bool, emit func(StreamEvent)) error {
	var result streamResult
	err := readSSEEvents(ctx, r, func(_ string, payload string) (bool, error) {
		if payload == "[DONE]" {
			result.complete = true
			return true, nil
		}

		var chunk sseChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return false, fmt.Errorf("invalid chat event: %w", err)
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return false, errors.New(chunk.Error.Message)
		}

		if chunk.Usage != nil {
			result.usage.PromptTokens = chunk.Usage.PromptTokens
			result.usage.CompletionTokens = chunk.Usage.CompletionTokens
			if chunk.Usage.PromptTokensDetails != nil {
				result.usage.CachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			result.hasUsage = true
		}

		for _, ch := range chunk.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				switch *ch.FinishReason {
				case "tool_calls", "stop", "function_call":
					result.complete = true
				default:
					return false, fmt.Errorf("chat response stopped: %s", *ch.FinishReason)
				}
			}
			if ch.Delta.Content != "" {
				emit(StreamEvent{
					Kind: EventTextDelta,
					Text: ch.Delta.Content,
				})
			}
			for _, tc := range ch.Delta.ToolCalls {
				cur := result.call(tc.Index)
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				cur.Function.Name += tc.Function.Name
				cur.fragments.WriteString(tc.Function.Arguments)
			}
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	return result.finish(req.Tools, model, estimateCost, emit)
}

// Providers stream text immediately. Release calls together only after the
// provider confirms completion and every call has valid arguments.
type streamResult struct {
	complete bool
	calls    map[int]*streamedCall
	usage    Usage
	hasUsage bool
}

type streamedCall struct {
	ToolCall
	fragments strings.Builder
}

func (r *streamResult) call(index int) *streamedCall {
	if r.calls == nil {
		r.calls = make(map[int]*streamedCall)
	}
	if r.calls[index] == nil {
		r.calls[index] = &streamedCall{ToolCall: ToolCall{Type: "function"}}
	}
	return r.calls[index]
}

func (r *streamResult) finish(tools []ToolDefinition, model string, estimateCost bool, emit func(StreamEvent)) error {
	if !r.complete {
		return errors.New("model stream ended before completion")
	}
	if len(r.calls) > 0 {
		calls := make([]ToolCall, 0, len(r.calls))
		seen := make(map[string]bool, len(r.calls))
		for i, index := range slices.Sorted(maps.Keys(r.calls)) {
			call := r.calls[index]
			tc := call.ToolCall
			if call.fragments.Len() != 0 {
				tc.Function.Arguments = call.fragments.String()
			}
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%d", i)
			}
			name := tc.Function.Name
			args := strings.TrimSpace(tc.Function.Arguments)
			if seen[tc.ID] || name == "" || !strings.HasPrefix(args, "{") || !json.Valid([]byte(args)) {
				return fmt.Errorf("invalid or duplicate tool call %q", tc.ID)
			}
			if !slices.ContainsFunc(tools, func(d ToolDefinition) bool { return d.Function.Name == name }) {
				return fmt.Errorf("model requested unavailable tool %q", name)
			}
			if (name == "suggest_command" || name == "propose_plan") && len(r.calls) > 1 {
				return fmt.Errorf("%s must be the only tool call in a reply", name)
			}
			if name == "suggest_command" || name == "execute_shell_command" {
				var a struct{ Command string }
				if json.Unmarshal([]byte(args), &a) != nil || strings.TrimSpace(a.Command) == "" {
					return fmt.Errorf("missing command for %s", name)
				}
			}
			seen[tc.ID] = true
			calls = append(calls, tc)
		}
		emit(StreamEvent{Kind: EventToolCallsReady, ToolCalls: calls})
	}
	if r.hasUsage {
		if estimateCost {
			r.usage.EstimatedCostUSD = EstimateCostUSD(model, r.usage)
		}
		emit(StreamEvent{Kind: EventUsage, Usage: &r.usage})
	}
	emit(StreamEvent{Kind: EventDone})
	return nil
}

func readSSEEvents(ctx context.Context, r io.Reader, handle func(eventName, payload string) (bool, error)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var eventName string
	var dataLines []string

	flush := func() (bool, error) {
		if len(dataLines) == 0 {
			eventName = ""
			return false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		name := eventName
		dataLines = dataLines[:0]
		eventName = ""
		if payload == "" {
			return false, nil
		}
		return handle(name, payload)
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			done, err := flush()
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "event:"); ok {
			eventName = strings.TrimSpace(after)
			continue
		}
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimPrefix(after, " "))
		}
	}

	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("reading SSE stream: %w", err)
	}

	_, err := flush()
	return err
}
