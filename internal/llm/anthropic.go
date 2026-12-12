package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/rselbach/asksh/internal/config"
)

const (
	anthropicAPIVersion      = "2023-06-01"
	defaultAnthropicMaxToken = 4096
)

// AnthropicMessagesURL appends /messages to baseURL, preserving any existing path prefix.
func AnthropicMessagesURL(baseURL string) (string, error) {
	u, err := parseEndpointURL(baseURL)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(trimmed, "/messages") {
		u.Path = trimmed + "/messages"
	} else {
		u.Path = trimmed
	}
	return u.String(), nil
}

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []anthropicBlock `json:"content"`
}

type anthropicBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Input     any    `json:"input,omitempty"`
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthropicSSEEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		StopReason  string `json:"stop_reason"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
	Usage *anthropicUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type anthropicUsage struct {
	InputTokens          int `json:"input_tokens"`
	OutputTokens         int `json:"output_tokens"`
	CacheReadInputTokens int `json:"cache_read_input_tokens"`
}

// StreamAnthropic translates req into Anthropic Messages SSE format, calls endpoint, and emits StreamEvents.
func StreamAnthropic(
	ctx context.Context,
	httpClient *http.Client,
	ep config.ResolvedEndpoint,
	apiKey string,
	req ChatRequest,
	emit func(StreamEvent),
) error {
	endpoint, err := AnthropicMessagesURL(ep.BaseURL)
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

	payload := make(map[string]any, len(ep.Body)+6)
	for k, v := range ep.Body {
		payload[k] = v
	}
	if _, ok := payload["max_tokens"]; !ok {
		payload["max_tokens"] = defaultAnthropicMaxToken
	}
	payload["model"] = ep.Model
	payload["stream"] = true

	systemPrompt, msgs := translateAnthropicMessages(req.Messages)
	if systemPrompt != "" {
		payload["system"] = systemPrompt
	}
	payload["messages"] = msgs

	if tools := translateAnthropicTools(req.Tools); len(tools) > 0 {
		payload["tools"] = tools
	}

	headers := map[string]string{
		"anthropic-version": anthropicAPIVersion,
	}
	if apiKey != "" {
		headers["x-api-key"] = apiKey
	}

	resp, err := postProviderSSE(ctx, httpClient, endpoint, payload, headers, ep.Headers, apiKey)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	return req.parseAnthropicSSE(ctx, resp.Body, ep.Model, emit)
}

func translateAnthropicMessages(messages []Message) (string, []anthropicMessage) {
	var systemParts []string
	var out []anthropicMessage

	appendMsg := func(role string, blocks []anthropicBlock) {
		if len(blocks) == 0 {
			return
		}
		// Anthropic rejects consecutive messages with the same role (e.g., parallel tool results).
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, anthropicMessage{
			Role:    role,
			Content: blocks,
		})
	}

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			if trimmed := strings.TrimSpace(msg.Content); trimmed != "" {
				systemParts = append(systemParts, trimmed)
			}
		case "user":
			if msg.Content != "" {
				appendMsg("user", []anthropicBlock{{Type: "text", Text: msg.Content}})
			}
		case "assistant":
			var blocks []anthropicBlock
			if msg.Content != "" {
				blocks = append(blocks, anthropicBlock{Type: "text", Text: msg.Content})
			}
			for i, tc := range msg.ToolCalls {
				id := tc.ID
				if id == "" {
					id = fmt.Sprintf("toolu_%d", i)
				}
				blocks = append(blocks, anthropicBlock{
					Type:  "tool_use",
					ID:    id,
					Name:  tc.Function.Name,
					Input: parseJSONObject(tc.Function.Arguments),
				})
			}
			appendMsg("assistant", blocks)
		case "tool":
			appendMsg("user", []anthropicBlock{{
				Type:      "tool_result",
				ToolUseID: msg.ToolCallID,
				Content:   msg.Content,
			}})
		}
	}

	return strings.Join(systemParts, "\n\n"), out
}

func translateAnthropicTools(defs []ToolDefinition) []anthropicTool {
	if len(defs) == 0 {
		return nil
	}
	tools := make([]anthropicTool, 0, len(defs))
	for _, d := range defs {
		schema := d.Function.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object"}
		}
		tools = append(tools, anthropicTool{
			Name:        d.Function.Name,
			Description: d.Function.Description,
			InputSchema: schema,
		})
	}
	return tools
}

func (req ChatRequest) parseAnthropicSSE(ctx context.Context, r io.Reader, model string, emit func(StreamEvent)) error {
	var result streamResult
	err := readSSEEvents(ctx, r, func(eventName, payload string) (bool, error) {
		var ev anthropicSSEEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return false, fmt.Errorf("invalid anthropic event: %w", err)
		}
		kind := ev.Type
		if kind == "" {
			kind = eventName
		}

		switch kind {
		case "message_start":
			if ev.Message != nil && ev.Message.Usage != nil {
				applyAnthropicUsage(&result.usage, ev.Message.Usage)
				result.hasUsage = true
			}
		case "content_block_start":
			if ev.ContentBlock == nil {
				return false, nil
			}
			switch ev.ContentBlock.Type {
			case "text":
				if ev.ContentBlock.Text != "" {
					emit(StreamEvent{Kind: EventTextDelta, Text: ev.ContentBlock.Text})
				}
			case "tool_use":
				call := result.call(ev.Index)
				call.ID = ev.ContentBlock.ID
				call.Function.Name = ev.ContentBlock.Name
				call.Function.Arguments = string(ev.ContentBlock.Input)
				if call.Function.Arguments == "" || call.Function.Arguments == "null" {
					call.Function.Arguments = "{}"
				}
			}
		case "content_block_delta":
			if ev.Delta == nil {
				return false, nil
			}
			switch ev.Delta.Type {
			case "text_delta":
				if ev.Delta.Text != "" {
					emit(StreamEvent{Kind: EventTextDelta, Text: ev.Delta.Text})
				}
			case "input_json_delta":
				result.call(ev.Index).fragments.WriteString(ev.Delta.PartialJSON)
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason == "max_tokens" {
				return false, errors.New("anthropic response reached the token limit")
			}
			if ev.Usage != nil {
				applyAnthropicUsage(&result.usage, ev.Usage)
				result.hasUsage = true
			}
		case "message_stop":
			result.complete = true
			return true, nil
		case "error":
			if ev.Error != nil {
				if ev.Error.Message != "" {
					return false, errors.New(ev.Error.Message)
				}
				if ev.Error.Type != "" {
					return false, errors.New(ev.Error.Type)
				}
			}
			return false, errors.New("anthropic stream error")
		}
		return false, nil
	})
	if err != nil {
		return err
	}

	return result.finish(req.Tools, model, true, emit)
}

func applyAnthropicUsage(dst *Usage, src *anthropicUsage) {
	if src.InputTokens > 0 {
		dst.PromptTokens = src.InputTokens
	}
	if src.OutputTokens > 0 {
		dst.CompletionTokens = src.OutputTokens
	}
	if src.CacheReadInputTokens > 0 {
		dst.CachedTokens = src.CacheReadInputTokens
	}
}

func parseEndpointURL(baseURL string) (*url.URL, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return nil, errors.New("base_url is not configured")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid base_url %q: %w", raw, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("base_url %q must include scheme and host", raw)
	}
	return u, nil
}

func postProviderSSE(
	ctx context.Context,
	httpClient *http.Client,
	endpoint string,
	payload map[string]any,
	defaultHeaders map[string]string,
	overrideHeaders map[string]string,
	apiKey string,
) (*http.Response, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshaling chat request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("creating HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("User-Agent", UserAgent)
	for k, v := range defaultHeaders {
		httpReq.Header.Set(k, v)
	}
	for k, v := range overrideHeaders {
		httpReq.Header.Set(k, strings.ReplaceAll(v, "{{api_key}}", apiKey))
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("sending chat request: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := readAPIStatusError(resp, apiKey)
		_ = resp.Body.Close()
		return nil, err
	}

	return resp, nil
}

func parseJSONObject(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return map[string]any{"raw": raw}
	}
	return obj
}
