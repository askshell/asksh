package llm

import (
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

// GeminiStreamURL builds the Gemini :streamGenerateContent?alt=sse URL for baseURL and model.
func GeminiStreamURL(baseURL, model string) (string, error) {
	u, err := parseEndpointURL(baseURL)
	if err != nil {
		return "", err
	}
	m := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if m == "" {
		return "", errors.New("model is not configured")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/models/" + url.PathEscape(m) + ":streamGenerateContent"
	q := u.Query()
	q.Set("alt", "sse")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiTool struct {
	FunctionDeclarations []FunctionSchema `json:"functionDeclarations"`
}

type geminiSSEChunk struct {
	Candidates []struct {
		Content *geminiContent `json:"content"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// StreamGemini translates req into Gemini generateContent format, streams SSE chunks, and emits StreamEvents.
func StreamGemini(
	ctx context.Context,
	httpClient *http.Client,
	ep config.ResolvedEndpoint,
	apiKey string,
	req ChatRequest,
	emit func(StreamEvent),
) error {
	endpoint, err := GeminiStreamURL(ep.BaseURL, ep.Model)
	if err != nil {
		return err
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if emit == nil {
		emit = func(StreamEvent) {}
	}

	payload := make(map[string]any, len(ep.Body)+4)
	for k, v := range ep.Body {
		payload[k] = v
	}

	sysInst, contents := translateGeminiMessages(req.Messages)
	if sysInst != nil {
		payload["systemInstruction"] = sysInst
	}
	payload["contents"] = contents

	if len(req.Tools) > 0 {
		decls := make([]FunctionSchema, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, t.Function)
		}
		payload["tools"] = []geminiTool{{FunctionDeclarations: decls}}
	}

	var headers map[string]string
	if apiKey != "" {
		headers = map[string]string{"x-goog-api-key": apiKey}
	}

	resp, err := postProviderSSE(ctx, httpClient, endpoint, payload, headers, ep.Headers, apiKey)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	return parseGeminiSSE(ctx, resp.Body, ep.Model, emit)
}

func translateGeminiMessages(messages []Message) (*geminiContent, []geminiContent) {
	var systemParts []string
	var contents []geminiContent
	callIDToName := make(map[string]string)

	appendContent := func(role string, parts []geminiPart) {
		if len(parts) == 0 {
			return
		}
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, parts...)
			return
		}
		contents = append(contents, geminiContent{
			Role:  role,
			Parts: parts,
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
				appendContent("user", []geminiPart{{Text: msg.Content}})
			}
		case "assistant":
			var parts []geminiPart
			if msg.Content != "" {
				parts = append(parts, geminiPart{Text: msg.Content})
			}
			for _, tc := range msg.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					callIDToName[tc.ID] = tc.Function.Name
				}
				parts = append(parts, geminiPart{
					FunctionCall: &geminiFunctionCall{
						Name: tc.Function.Name,
						Args: parseJSONObject(tc.Function.Arguments),
					},
				})
			}
			appendContent("model", parts)
		case "tool":
			fnName := callIDToName[msg.ToolCallID]
			if fnName == "" {
				fnName = msg.ToolCallID
			}
			if fnName == "" {
				fnName = "tool"
			}
			appendContent("user", []geminiPart{{
				FunctionResponse: &geminiFunctionResponse{
					Name:     fnName,
					Response: wrapGeminiToolResponse(msg.Content),
				},
			}})
		}
	}

	var sysInst *geminiContent
	if len(systemParts) > 0 {
		sysInst = &geminiContent{
			Parts: []geminiPart{{Text: strings.Join(systemParts, "\n\n")}},
		}
	}
	return sysInst, contents
}

func wrapGeminiToolResponse(content string) map[string]any {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
			return obj
		}
	}
	return map[string]any{"output": content}
}

func parseGeminiSSE(ctx context.Context, r io.Reader, model string, emit func(StreamEvent)) error {
	var calls []ToolCall
	var usage Usage
	var hasUsage bool

	err := readSSEEvents(ctx, r, func(_, payload string) (bool, error) {
		if payload == "[DONE]" {
			return true, nil
		}

		var chunk geminiSSEChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return false, nil
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return false, errors.New(chunk.Error.Message)
		}

		for _, cand := range chunk.Candidates {
			if cand.Content == nil {
				continue
			}
			for _, part := range cand.Content.Parts {
				if part.Text != "" && !part.Thought {
					emit(StreamEvent{
						Kind: EventTextDelta,
						Text: part.Text,
					})
				}
				if part.FunctionCall != nil {
					id := part.FunctionCall.ID
					if id == "" {
						id = fmt.Sprintf("call_%d", len(calls))
					}
					argsBytes, err := json.Marshal(part.FunctionCall.Args)
					if err != nil || string(argsBytes) == "null" {
						argsBytes = []byte("{}")
					}
					calls = append(calls, ToolCall{
						ID:   id,
						Type: "function",
						Function: ToolCallFunction{
							Name:      part.FunctionCall.Name,
							Arguments: string(argsBytes),
						},
					})
				}
			}
		}

		if chunk.UsageMetadata != nil {
			usage.PromptTokens = chunk.UsageMetadata.PromptTokenCount
			usage.CompletionTokens = chunk.UsageMetadata.CandidatesTokenCount
			usage.CachedTokens = chunk.UsageMetadata.CachedContentTokenCount
			hasUsage = true
		}
		return false, nil
	})
	if err != nil {
		return err
	}

	if len(calls) > 0 {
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
