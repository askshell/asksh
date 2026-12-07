package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sort"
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

	return parseResponsesSSE(ctx, resp.Body, ep.Model, estimateCost, emit)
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
	OutputIndex *int                 `json:"output_index"`
	ItemID      string               `json:"item_id"`
	CallID      string               `json:"call_id"`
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

func parseResponsesSSE(ctx context.Context, r io.Reader, model string, estimateCost bool, emit func(StreamEvent)) error {
	type respCall struct {
		callID      string
		name        string
		initialArgs string
		doneArgs    string
		partialArgs strings.Builder
	}

	accum := make(map[int]*respCall)
	itemIDToIdx := make(map[string]int)
	callIDToIdx := make(map[string]int)
	textEmitted := make(map[string]bool)
	anyTextDelta := false
	var usage Usage
	var hasUsage bool

	ensureCall := func(idx int) *respCall {
		rc, ok := accum[idx]
		if !ok {
			rc = &respCall{}
			accum[idx] = rc
		}
		return rc
	}

	resolveIndex := func(outputIdx *int, itemID, callID string) int {
		if outputIdx != nil {
			idx := *outputIdx
			if itemID != "" {
				itemIDToIdx[itemID] = idx
			}
			if callID != "" {
				callIDToIdx[callID] = idx
			}
			return idx
		}
		if itemID != "" {
			if idx, ok := itemIDToIdx[itemID]; ok {
				if callID != "" {
					callIDToIdx[callID] = idx
				}
				return idx
			}
		}
		if callID != "" {
			if idx, ok := callIDToIdx[callID]; ok {
				if itemID != "" {
					itemIDToIdx[itemID] = idx
				}
				return idx
			}
		}
		idx := 0
		for {
			if _, used := accum[idx]; !used {
				break
			}
			idx++
		}
		if itemID != "" {
			itemIDToIdx[itemID] = idx
		}
		if callID != "" {
			callIDToIdx[callID] = idx
		}
		return idx
	}

	emitFallbackText := func(itemID, text string) {
		if text == "" {
			return
		}
		if itemID != "" {
			if textEmitted[itemID] {
				return
			}
			textEmitted[itemID] = true
		} else if anyTextDelta {
			return
		}
		anyTextDelta = true
		emit(StreamEvent{Kind: EventTextDelta, Text: text})
	}

	err := readSSEEvents(ctx, r, func(eventName, payload string) (bool, error) {
		if payload == "[DONE]" {
			return true, nil
		}

		var ev responsesSSEEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return false, nil
		}
		kind := ev.Type
		if kind == "" {
			kind = eventName
		}

		switch kind {
		case "response.output_text.delta":
			if ev.Delta != "" {
				anyTextDelta = true
				if ev.ItemID != "" {
					textEmitted[ev.ItemID] = true
				}
				emit(StreamEvent{Kind: EventTextDelta, Text: ev.Delta})
			}

		case "response.output_text.done":
			emitFallbackText(ev.ItemID, ev.Text)

		case "response.output_item.added":
			if ev.Item == nil || ev.Item.Type != "function_call" {
				return false, nil
			}
			idx := resolveIndex(ev.OutputIndex, ev.Item.ID, ev.Item.CallID)
			rc := ensureCall(idx)
			if ev.Item.CallID != "" {
				rc.callID = ev.Item.CallID
			} else if rc.callID == "" && ev.Item.ID != "" {
				rc.callID = ev.Item.ID
			}
			if ev.Item.Name != "" {
				rc.name = ev.Item.Name
			}
			if ev.Item.Arguments != "" && rc.partialArgs.Len() == 0 {
				rc.initialArgs = ev.Item.Arguments
			}

		case "response.function_call_arguments.delta", "function_call_arguments.delta":
			idx := resolveIndex(ev.OutputIndex, ev.ItemID, ev.CallID)
			rc := ensureCall(idx)
			if ev.CallID != "" && rc.callID == "" {
				rc.callID = ev.CallID
			}
			rc.partialArgs.WriteString(ev.Delta)

		case "response.function_call_arguments.done", "function_call_arguments.done":
			idx := resolveIndex(ev.OutputIndex, ev.ItemID, ev.CallID)
			rc := ensureCall(idx)
			if ev.CallID != "" && rc.callID == "" {
				rc.callID = ev.CallID
			}
			if ev.Arguments != "" {
				rc.doneArgs = ev.Arguments
			}

		case "response.output_item.done":
			if ev.Item == nil {
				return false, nil
			}
			switch ev.Item.Type {
			case "function_call":
				idx := resolveIndex(ev.OutputIndex, ev.Item.ID, ev.Item.CallID)
				rc := ensureCall(idx)
				if ev.Item.CallID != "" {
					rc.callID = ev.Item.CallID
				} else if rc.callID == "" && ev.Item.ID != "" {
					rc.callID = ev.Item.ID
				}
				if ev.Item.Name != "" {
					rc.name = ev.Item.Name
				}
				if ev.Item.Arguments != "" {
					rc.doneArgs = ev.Item.Arguments
				}
			case "message":
				if !anyTextDelta && (ev.Item.ID == "" || !textEmitted[ev.Item.ID]) {
					for _, part := range ev.Item.Content {
						if part.Text != "" {
							emit(StreamEvent{Kind: EventTextDelta, Text: part.Text})
							anyTextDelta = true
							if ev.Item.ID != "" {
								textEmitted[ev.Item.ID] = true
							}
						}
					}
				}
			}

		case "response.completed", "response.incomplete":
			if ev.Response != nil {
				if ev.Response.Usage != nil {
					usage.PromptTokens = ev.Response.Usage.InputTokens
					usage.CompletionTokens = ev.Response.Usage.OutputTokens
					if ev.Response.Usage.InputTokensDetails != nil {
						usage.CachedTokens = ev.Response.Usage.InputTokensDetails.CachedTokens
					}
					hasUsage = true
				}
				if len(accum) == 0 {
					for i, item := range ev.Response.Output {
						if item.Type != "function_call" {
							continue
						}
						rc := ensureCall(i)
						if item.CallID != "" {
							rc.callID = item.CallID
						} else {
							rc.callID = item.ID
						}
						rc.name = item.Name
						rc.doneArgs = item.Arguments
					}
				}
			}
			return true, nil

		case "response.failed":
			if ev.Response != nil {
				if ev.Response.Error != nil && ev.Response.Error.Message != "" {
					return false, errors.New(ev.Response.Error.Message)
				}
				if ev.Response.IncompleteDetails != nil && ev.Response.IncompleteDetails.Reason != "" {
					return false, errors.New(ev.Response.IncompleteDetails.Reason)
				}
			}
			if ev.Error != nil && ev.Error.Message != "" {
				return false, errors.New(ev.Error.Message)
			}
			return false, errors.New("responses stream failed")

		case "error":
			if ev.Error != nil && ev.Error.Message != "" {
				return false, errors.New(ev.Error.Message)
			}
			if ev.Message != "" {
				return false, errors.New(ev.Message)
			}
			return false, errors.New("responses stream error")
		}
		return false, nil
	})
	if err != nil {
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
			rc := accum[idx]
			id := rc.callID
			if id == "" {
				id = fmt.Sprintf("call_%d", i)
			}
			args := rc.doneArgs
			if args == "" {
				args = rc.partialArgs.String()
			}
			if args == "" {
				args = rc.initialArgs
			}
			if args == "" {
				args = "{}"
			}
			calls = append(calls, ToolCall{
				ID:   id,
				Type: "function",
				Function: ToolCallFunction{
					Name:      rc.name,
					Arguments: args,
				},
			})
		}
		emit(StreamEvent{
			Kind:      EventToolCallsReady,
			ToolCalls: calls,
		})
	}

	if hasUsage {
		if estimateCost {
			usage.EstimatedCostUSD = EstimateCostUSD(model, usage)
		}
		emit(StreamEvent{
			Kind:  EventUsage,
			Usage: &usage,
		})
	}

	emit(StreamEvent{Kind: EventDone})
	return nil
}
