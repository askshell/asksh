package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/rselbach/asksh/internal/config"
)

// UserAgent identifies asksh on outbound LLM HTTP requests.
const UserAgent = "asksh/0.1.0"

// Client calls OpenAI-compatible Chat Completions endpoints over HTTP SSE.
type Client struct {
	http *http.Client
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
	}

	endpoint, err := ChatCompletionsURL(ep.BaseURL)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ep.Model) == "" {
		return errors.New("model is not configured")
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

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling chat request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("creating HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("User-Agent", UserAgent)
	if req.SessionID != "" && httpReq.URL != nil && IsOpenCodeHost(httpReq.URL.Hostname()) {
		httpReq.Header.Set("x-opencode-session", req.SessionID)
	}
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range ep.Headers {
		resolved := strings.ReplaceAll(v, "{{api_key}}", apiKey)
		httpReq.Header.Set(k, resolved)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("sending chat request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := extractAPIError(rawErr)
		if apiKey == "" {
			return fmt.Errorf("authentication required (%d): set api_key in config.toml or ASKSH_API_KEY%s", resp.StatusCode, suffixIfNonEmpty(msg))
		}
		return fmt.Errorf("authentication failed (%d): check api_key in config.toml or ASKSH_API_KEY%s", resp.StatusCode, suffixIfNonEmpty(msg))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		msg := extractAPIError(rawErr)
		if msg == "" {
			msg = strings.TrimSpace(string(rawErr))
		}
		return fmt.Errorf("LLM API error (%d): %s", resp.StatusCode, msg)
	}

	return parseSSEStream(ctx, resp.Body, ep.Model, emit)
}

func suffixIfNonEmpty(s string) string {
	if s == "" {
		return ""
	}
	return ": " + s
}

func extractAPIError(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	if parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return parsed.Message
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

func parseSSEStream(ctx context.Context, r io.Reader, model string, emit func(StreamEvent)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	accum := make(map[int]*ToolCall)
	var dataLines []string
	var usage Usage
	var hasUsage bool

	flushEvent := func() (done bool, err error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" {
			return false, nil
		}
		if payload == "[DONE]" {
			return true, nil
		}

		var chunk sseChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			// Ignore non-JSON keepalive payloads unless clearly malformed error.
			return false, nil
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return false, errors.New(chunk.Error.Message)
		}

		if chunk.Usage != nil {
			usage.PromptTokens = chunk.Usage.PromptTokens
			usage.CompletionTokens = chunk.Usage.CompletionTokens
			if chunk.Usage.PromptTokensDetails != nil {
				usage.CachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			hasUsage = true
		}

		for _, ch := range chunk.Choices {
			if ch.Delta.Content != "" {
				emit(StreamEvent{
					Kind: EventTextDelta,
					Text: ch.Delta.Content,
				})
			}
			for _, tc := range ch.Delta.ToolCalls {
				cur, ok := accum[tc.Index]
				if !ok {
					cur = &ToolCall{Type: "function"}
					accum[tc.Index] = cur
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				if tc.Type != "" {
					cur.Type = tc.Type
				}
				if tc.Function.Name != "" {
					cur.Function.Name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					cur.Function.Arguments += tc.Function.Arguments
				}
			}
		}
		return false, nil
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			done, err := flushEvent()
			if err != nil {
				return err
			}
			if done {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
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

	if _, err := flushEvent(); err != nil {
		return err
	}

	if len(accum) > 0 {
		indices := make([]int, 0, len(accum))
		for idx := range accum {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		calls := make([]ToolCall, 0, len(indices))
		for i, idx := range indices {
			tc := *accum[idx]
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%d", i)
			}
			if tc.Type == "" {
				tc.Type = "function"
			}
			calls = append(calls, tc)
		}
		emit(StreamEvent{
			Kind:      EventToolCallsReady,
			ToolCalls: calls,
		})
	}

	if hasUsage {
		usage.EstimatedCostUSD = EstimateCostUSD(model, usage)
		emit(StreamEvent{
			Kind:  EventUsage,
			Usage: &usage,
		})
	}

	emit(StreamEvent{Kind: EventDone})
	return nil
}
