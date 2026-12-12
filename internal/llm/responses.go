package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"github.com/rselbach/asksh/internal/config"
)

// ResponsesURL appends /responses to baseURL, preserving any existing path prefix.
func ResponsesURL(baseURL string) (string, error) {
	u, err := parseEndpointURL(baseURL)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(trimmed, "/responses") {
		u.Path = trimmed + "/responses"
	} else {
		u.Path = trimmed
	}
	return u.String(), nil
}

// StreamResponses translates req into OpenAI Responses SSE format, posts to endpoint, and emits StreamEvents.
func StreamResponses(
	ctx context.Context,
	httpClient *http.Client,
	ep config.ResolvedEndpoint,
	apiKey string,
	req ChatRequest,
	emit func(StreamEvent),
) error {
	return streamResponsesWithOptions(ctx, httpClient, ep, apiKey, nil, req, true, emit)
}

func streamResponsesWithOptions(
	ctx context.Context,
	httpClient *http.Client,
	ep config.ResolvedEndpoint,
	apiKey string,
	defaultHeaders map[string]string,
	req ChatRequest,
	estimateCost bool,
	emit func(StreamEvent),
) error {
	endpoint, err := ResponsesURL(ep.BaseURL)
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

	payload := make(map[string]any, len(ep.Body)+7)
	for k, v := range ep.Body {
		payload[k] = v
	}
	if _, ok := payload["store"]; !ok {
		payload["store"] = false
	}
	payload["model"] = ep.Model
	payload["stream"] = true

	instructions, input := translateResponsesInput(req.Messages)
	if instructions != "" {
		payload["instructions"] = instructions
	}
	payload["input"] = input

	if tools := translateResponsesTools(req.Tools); len(tools) > 0 {
		payload["tools"] = tools
	}

	headers := maps.Clone(defaultHeaders)
	if headers == nil {
		headers = make(map[string]string)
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

	return req.parseResponsesSSE(ctx, resp.Body, ep.Model, estimateCost, emit)
}

func translateResponsesInput(messages []Message) (string, []map[string]any) {
	var systemParts []string
	input := make([]map[string]any, 0, len(messages))

	for _, msg := range messages {
		switch msg.Role {
		case "system":
			if trimmed := strings.TrimSpace(msg.Content); trimmed != "" {
				systemParts = append(systemParts, trimmed)
			}
		case "user":
			if msg.Content == "" {
				continue
			}
			input = append(input, map[string]any{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": msg.Content},
				},
			})
		case "assistant":
			if msg.Content != "" {
				input = append(input, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": msg.Content},
					},
				})
			}
			for i, tc := range msg.ToolCalls {
				callID := tc.ID
				if callID == "" {
					callID = fmt.Sprintf("call_%d", i)
				}
				args := strings.TrimSpace(tc.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      tc.Function.Name,
					"arguments": args,
				})
			}
		case "tool":
			callID := msg.ToolCallID
			if callID == "" {
				callID = "call_0"
			}
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  msg.Content,
			})
		}
	}

	return strings.Join(systemParts, "\n\n"), input
}

func translateResponsesTools(defs []ToolDefinition) []map[string]any {
	if len(defs) == 0 {
		return nil
	}
	tools := make([]map[string]any, 0, len(defs))
	for _, d := range defs {
		schema := d.Function.Parameters
		if schema == nil {
			schema = map[string]any{"type": "object"}
		}
		tools = append(tools, map[string]any{
			"type":        "function",
			"name":        d.Function.Name,
			"description": d.Function.Description,
			"parameters":  schema,
		})
	}
	return tools
}

type responsesOutputItem struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type responsesUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

type responsesSSEEvent struct {
	Type        string               `json:"type"`
	OutputIndex int                  `json:"output_index"`
	Delta       string               `json:"delta"`
	Text        string               `json:"text"`
	Arguments   string               `json:"arguments"`
	Item        *responsesOutputItem `json:"item"`
	Response    *struct {
		ID                string                `json:"id"`
		Status            string                `json:"status"`
		Output            []responsesOutputItem `json:"output"`
		Usage             *responsesUsage       `json:"usage"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"response"`
	Error *struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Message string `json:"message"`
}

func (req ChatRequest) parseResponsesSSE(ctx context.Context, r io.Reader, model string, estimateCost bool, emit func(StreamEvent)) error {
	var result streamResult
	textSeen := make(map[int]bool)

	// The final output is authoritative. Some compatible endpoints send
	// only usage at completion, so keep indexed items until then.
	record := func(index int, item responsesOutputItem) {
		switch item.Type {
		case "function_call":
			call := result.call(index)
			call.ID = item.CallID
			if call.ID == "" {
				call.ID = item.ID
			}
			call.Function.Name = item.Name
			call.fragments.Reset()
			call.Function.Arguments = item.Arguments
		case "message":
			if !textSeen[index] {
				for _, part := range item.Content {
					if part.Text != "" {
						emit(StreamEvent{Kind: EventTextDelta, Text: part.Text})
						textSeen[index] = true
					}
				}
			}
		}
	}

	err := readSSEEvents(ctx, r, func(eventName, payload string) (bool, error) {
		if payload == "[DONE]" {
			return true, nil
		}
		var ev responsesSSEEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return false, fmt.Errorf("invalid responses event: %w", err)
		}
		if ev.Type == "" {
			ev.Type = eventName
		}
		i := ev.OutputIndex
		switch ev.Type {
		case "response.output_text.delta":
			if ev.Delta != "" {
				textSeen[i] = true
				emit(StreamEvent{Kind: EventTextDelta, Text: ev.Delta})
			}
		case "response.output_text.done":
			if !textSeen[i] && ev.Text != "" {
				textSeen[i] = true
				emit(StreamEvent{Kind: EventTextDelta, Text: ev.Text})
			}
		case "response.output_item.added", "response.output_item.done":
			if ev.Item != nil {
				record(i, *ev.Item)
			}
		case "response.function_call_arguments.delta", "function_call_arguments.delta":
			result.call(i).fragments.WriteString(ev.Delta)
		case "response.function_call_arguments.done", "function_call_arguments.done":
			call := result.call(i)
			call.fragments.Reset()
			call.Function.Arguments = ev.Arguments
		case "response.completed":
			resp := ev.Response
			if resp == nil || (resp.Status != "" && resp.Status != "completed") {
				return false, errors.New("invalid response completion")
			}
			if resp.Output != nil {
				result.calls = nil
				for index, item := range resp.Output {
					record(index, item)
				}
			}
			if u := resp.Usage; u != nil {
				result.hasUsage = true
				result.usage = Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens}
				if u.InputTokensDetails != nil {
					result.usage.CachedTokens = u.InputTokensDetails.CachedTokens
				}
			}
			result.complete = true
			return true, nil
		case "response.incomplete", "response.failed", "error":
			if resp := ev.Response; resp != nil {
				if resp.Error != nil && resp.Error.Message != "" {
					return false, errors.New(resp.Error.Message)
				}
				if resp.IncompleteDetails != nil {
					return false, fmt.Errorf("response incomplete: %s", resp.IncompleteDetails.Reason)
				}
			}
			if ev.Error != nil && ev.Error.Message != "" {
				return false, errors.New(ev.Error.Message)
			}
			if ev.Message != "" {
				return false, errors.New(ev.Message)
			}
			return false, errors.New(ev.Type)
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	return result.finish(req.Tools, model, estimateCost, emit)
}
