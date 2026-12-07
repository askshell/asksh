package llm

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/copilotauth"
)

func (c *Client) streamCopilot(
	ctx context.Context,
	ep config.ResolvedEndpoint,
	apiKey string,
	req ChatRequest,
	emit func(StreamEvent),
) error {
	if strings.TrimSpace(ep.Model) == "" {
		return errors.New("model is not configured")
	}

	explicitKey := strings.TrimSpace(apiKey)
	token := explicitKey
	baseURL := strings.TrimSpace(ep.BaseURL)
	if c.copilotAuth != nil {
		var err error
		token, baseURL, err = c.copilotAuth.Resolve(ctx, explicitKey, baseURL, false)
		if err != nil {
			return err
		}
	} else {
		if token == "" {
			return errors.New("GitHub Copilot is not authenticated; run 'asksh auth copilot' or set api_key in config.toml")
		}
		if baseURL == "" {
			baseURL = copilotauth.DefaultAPIBaseURL
		}
	}

	endpointKind := ""
	if c.copilotAuth != nil {
		endpointKind = c.copilotAuth.PreferredEndpoint(ep.Model)
	}
	if endpointKind == "" {
		if isCopilotResponsesModel(ep.Model) {
			endpointKind = copilotauth.EndpointResponses
		} else {
			endpointKind = copilotauth.EndpointChatCompletions
		}
	}

	initiator := copilotInitiator(req.Messages)
	attempt := func(tok, base, epKind string) error {
		resolved := ep
		resolved.BaseURL = base
		headers := copilotauth.Headers(tok, initiator)
		if epKind == copilotauth.EndpointResponses {
			return streamResponsesWithOptions(ctx, c.http, resolved, tok, headers, req, false, emit)
		}
		return streamChatCompletions(ctx, c.http, resolved, tok, headers, req, false, emit)
	}

	refreshedAuth := false
	flippedEndpoint := false
	for {
		err := attempt(token, baseURL, endpointKind)
		if err == nil {
			return nil
		}

		var statusErr *apiStatusError
		if !refreshedAuth && c.copilotAuth != nil && errors.As(err, &statusErr) && statusErr.statusCode == http.StatusUnauthorized {
			refreshedAuth = true
			newToken, newBase, rErr := c.copilotAuth.Resolve(ctx, explicitKey, ep.BaseURL, true)
			if rErr != nil {
				return rErr
			}
			token, baseURL = newToken, newBase
			continue
		}

		if !flippedEndpoint && isUnsupportedEndpointError(err) {
			flippedEndpoint = true
			if endpointKind == copilotauth.EndpointResponses {
				endpointKind = copilotauth.EndpointChatCompletions
			} else {
				endpointKind = copilotauth.EndpointResponses
			}
			if c.copilotAuth != nil {
				c.copilotAuth.RecordEndpoint(ep.Model, endpointKind)
			}
			continue
		}

		return err
	}
}

func copilotInitiator(messages []Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "system" {
			continue
		}
		if messages[i].Role == "user" {
			return "user"
		}
		return "agent"
	}
	return "user"
}

func isCopilotResponsesModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "codex")
}

func isUnsupportedEndpointError(err error) bool {
	var statusErr *apiStatusError
	if !errors.As(err, &statusErr) || statusErr.statusCode != http.StatusBadRequest {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(statusErr.code), "unsupported_api_for_model") {
		return true
	}
	lowerMsg := strings.ToLower(statusErr.message)
	return strings.Contains(lowerMsg, "unsupported_api_for_model") ||
		strings.Contains(lowerMsg, "not accessible via the /chat/completions") ||
		strings.Contains(lowerMsg, "not accessible via the /responses") ||
		strings.Contains(lowerMsg, "does not support")
}
