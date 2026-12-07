// Package setup implements the interactive `asksh setup` onboarding wizard.
package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/copilotauth"
	"github.com/rselbach/asksh/internal/llm"
)

// KeyMode specifies how asksh loads the provider API key.
type KeyMode int

const (
	KeyModeEnv KeyMode = iota
	KeyModeCmd
	KeyModeLiteral
	KeyModeNone
)

// Preset describes a preconfigured LLM provider option.
type Preset struct {
	ID               string
	Name             string
	Description      string
	Provider         string
	BaseURL          string
	DefaultEnv       string
	SkipKeyByDefault bool
	UsesCopilotOAuth bool
	StaticModels     []ModelInfo
}

// ModelInfo describes a model returned by GET /models.
type ModelInfo struct {
	ID   string
	Name string
}

// Presets returns the built-in provider presets shown in `asksh setup`.
func Presets() []Preset {
	return []Preset{
		{
			ID:          "openrouter",
			Name:        "OpenRouter",
			Description: "https://openrouter.ai/api/v1",
			BaseURL:     "https://openrouter.ai/api/v1",
			DefaultEnv:  "OPENROUTER_API_KEY",
		},
		{
			ID:          "opencode-go",
			Name:        "OpenCode Go",
			Description: "https://opencode.ai/inference/go/openai/v1",
			BaseURL:     "https://opencode.ai/inference/go/openai/v1",
			DefaultEnv:  "OPENCODE_API_KEY",
		},
		{
			ID:          "opencode-zen",
			Name:        "OpenCode Zen",
			Description: "https://opencode.ai/inference/openai/v1",
			BaseURL:     "https://opencode.ai/inference/openai/v1",
			DefaultEnv:  "OPENCODE_API_KEY",
		},
		{
			ID:          "deepseek",
			Name:        "DeepSeek",
			Description: "https://api.deepseek.com/v1",
			BaseURL:     "https://api.deepseek.com/v1",
			DefaultEnv:  "DEEPSEEK_API_KEY",
			StaticModels: []ModelInfo{
				{ID: "deepseek-flash", Name: "Latest DeepSeek Flash"},
				{ID: "deepseek-4-pro", Name: "Latest DeepSeek 4 Pro"},
			},
		},
		{
			ID:               "copilot",
			Name:             "GitHub Copilot",
			Description:      "Sign in with GitHub OAuth",
			Provider:         string(llm.ProviderCopilot),
			SkipKeyByDefault: true,
			UsesCopilotOAuth: true,
		},
		{
			ID:          "custom",
			Name:        "Custom URL",
			Description: "Any OpenAI-compatible endpoint",
		},
	}
}

// Result captures the user's selections and whether config.toml was saved.
type Result struct {
	Saved        bool
	ConfigPath   string
	Provider     string
	ProviderName string
	BaseURL      string
	Model        string
	KeyMode      KeyMode
	KeyEnv       string
	KeyCmd       *config.CommandSpec
	KeyLiteral   string
	Models       []config.ModelEntry
}

// SecretSource builds a config.SecretSource from the Result's API key settings.
func (r Result) SecretSource() config.SecretSource {
	switch r.KeyMode {
	case KeyModeEnv:
		return config.SecretSource{Env: r.KeyEnv}
	case KeyModeCmd:
		return config.SecretSource{Cmd: r.KeyCmd}
	case KeyModeLiteral:
		return config.SecretSource{Literal: r.KeyLiteral}
	default:
		return config.SecretSource{}
	}
}

// ParseCommandLine splits a command string into executable + args, respecting quotes and backslash escapes.
func ParseCommandLine(raw string) (*config.CommandSpec, error) {
	var parts []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	hasToken := false

	runes := []rune(strings.TrimSpace(raw))
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
				continue
			}
			cur.WriteRune(ch)
			hasToken = true

		case inDouble:
			if ch == '"' {
				inDouble = false
				continue
			}
			if ch == '\\' && i+1 < len(runes) {
				i++
				cur.WriteRune(runes[i])
				hasToken = true
				continue
			}
			cur.WriteRune(ch)
			hasToken = true

		case ch == '\'':
			inSingle = true
			hasToken = true

		case ch == '"':
			inDouble = true
			hasToken = true

		case ch == '\\' && i+1 < len(runes):
			i++
			cur.WriteRune(runes[i])
			hasToken = true

		case unicode.IsSpace(ch):
			if hasToken {
				parts = append(parts, cur.String())
				cur.Reset()
				hasToken = false
			}

		default:
			cur.WriteRune(ch)
			hasToken = true
		}
	}

	if inSingle || inDouble {
		return nil, errors.New("unclosed quote in command")
	}
	if hasToken {
		parts = append(parts, cur.String())
	}
	if len(parts) == 0 {
		return nil, errors.New("command cannot be empty")
	}

	return &config.CommandSpec{
		Run:  parts[0],
		Args: parts[1:],
	}, nil
}

// RenderConfigTOML formats res as a clean config.toml file.
func RenderConfigTOML(res Result) string {
	var b strings.Builder
	if prov := strings.TrimSpace(res.Provider); prov != "" && prov != string(llm.ProviderOpenAI) {
		fmt.Fprintf(&b, "provider = %s\n", strconv.Quote(prov))
	}
	if base := strings.TrimSpace(res.BaseURL); base != "" {
		fmt.Fprintf(&b, "base_url = %s\n", strconv.Quote(base))
	}

	switch res.KeyMode {
	case KeyModeEnv:
		fmt.Fprintf(&b, "api_key = { env = %s }\n", strconv.Quote(strings.TrimSpace(res.KeyEnv)))
	case KeyModeCmd:
		if res.KeyCmd != nil {
			quotedArgs := make([]string, len(res.KeyCmd.Args))
			for i, a := range res.KeyCmd.Args {
				quotedArgs[i] = strconv.Quote(a)
			}
			fmt.Fprintf(
				&b,
				"api_key = { cmd = { run = %s, args = [%s] } }\n",
				strconv.Quote(res.KeyCmd.Run),
				strings.Join(quotedArgs, ", "),
			)
		}
	case KeyModeLiteral:
		fmt.Fprintf(&b, "api_key = %s\n", strconv.Quote(res.KeyLiteral))
	case KeyModeNone:
		// Omit api_key for unauthenticated local endpoints.
	}

	fmt.Fprintf(&b, "model = %s\n", strconv.Quote(strings.TrimSpace(res.Model)))
	b.WriteString("session_continue = \"1h\"\n\n")

	b.WriteString("[capabilities]\n")
	b.WriteString("enable_history_search = true\n")
	b.WriteString("enable_file_tools = true\n")
	b.WriteString("enable_command_execution = true\n\n")

	b.WriteString("[opening]\n")
	b.WriteString("send_cwd = true\n")
	b.WriteString("send_last_command = false\n")

	for _, m := range res.Models {
		b.WriteString("\n[[models]]\n")
		if m.Alias != "" {
			fmt.Fprintf(&b, "alias = %s\n", strconv.Quote(m.Alias))
		}
		if m.Name != "" {
			fmt.Fprintf(&b, "name = %s\n", strconv.Quote(m.Name))
		}
		if m.Description != "" {
			fmt.Fprintf(&b, "description = %s\n", strconv.Quote(m.Description))
		}
		fmt.Fprintf(&b, "model = %s\n", strconv.Quote(m.Model))
	}

	return b.String()
}

// WriteConfig writes res to path atomically with 0600 permissions.
func WriteConfig(path string, res Result) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("config path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp config file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.WriteString(RenderConfigTOML(res)); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temp config file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting config file permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp config file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("saving config file: %w", err)
	}
	return nil
}

// FetchModels queries GET <baseURL>/models and returns sorted unique models.
func FetchModels(ctx context.Context, baseURL, apiKey string) ([]ModelInfo, error) {
	u, parsed, err := joinBaseURL(baseURL, "/models")
	if err != nil {
		return nil, err
	}

	timeout := 8 * time.Second
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || host == "127.0.0.1" {
		timeout = 2 * time.Second
	}
	reqCtx, cancel := ensureTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", llm.UserAgent)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, formatHTTPError(resp.StatusCode, raw)
	}

	var decoded struct {
		Data []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Type    string `json:"type"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decoding /models response: %w", err)
	}

	isOpenCode := llm.IsOpenCodeHost(parsed.Hostname())
	seen := make(map[string]struct{}, len(decoded.Data))
	models := make([]ModelInfo, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		if item.Type != "" && item.Type != "chat" {
			continue
		}
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if (isOpenCode || item.OwnedBy == "opencode") && strings.HasSuffix(id, "-free") {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		name := strings.TrimSpace(item.Name)
		if name == id {
			name = ""
		}
		models = append(models, ModelInfo{
			ID:   id,
			Name: name,
		})
	}
	sort.Slice(models, func(i, j int) bool {
		return models[i].ID < models[j].ID
	})
	return models, nil
}

// FetchCopilotModels resolves the active Copilot session token and fetches picker-eligible models,
// caching per-model endpoint hints in store.
func FetchCopilotModels(ctx context.Context, store *copilotauth.Store) ([]ModelInfo, error) {
	if store == nil {
		store = copilotauth.NewDefaultStore()
	}
	reqCtx, cancel := ensureTimeout(ctx, 10*time.Second)
	defer cancel()

	token, apiBase, err := store.Resolve(reqCtx, "", "", false)
	if err != nil {
		return nil, err
	}
	rawModels, err := store.FetchModels(reqCtx, token, apiBase)
	if err != nil {
		return nil, err
	}
	models := make([]ModelInfo, 0, len(rawModels))
	for _, item := range rawModels {
		if ep := copilotauth.PreferredEndpointFromSupported(item.SupportedEndpoints); ep != "" {
			store.RecordEndpoint(item.ID, ep)
		}
		models = append(models, ModelInfo{
			ID:   item.ID,
			Name: item.Name,
		})
	}
	return models, nil
}

// TestCopilotConnection verifies GitHub Copilot authentication and model discovery reachability.
func TestCopilotConnection(ctx context.Context, store *copilotauth.Store) error {
	_, err := FetchCopilotModels(ctx, store)
	return err
}

// TestConnection verifies endpoint reachability and authentication via GET /models, falling back to POST /chat/completions.
func TestConnection(ctx context.Context, baseURL, apiKey, model string) error {
	modelsURL, _, err := joinBaseURL(baseURL, "/models")
	if err != nil {
		return err
	}

	reqCtx, cancel := ensureTimeout(ctx, 10*time.Second)
	defer cancel()

	client := &http.Client{}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", llm.UserAgent)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return formatHTTPError(resp.StatusCode, body)
	}
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
		return formatHTTPError(resp.StatusCode, body)
	}

	chatURL, parsedChat, err := joinBaseURL(baseURL, "/chat/completions")
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		"max_tokens": 1,
	})
	if err != nil {
		return err
	}

	chatReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, chatURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.Header.Set("User-Agent", llm.UserAgent)
	if llm.IsOpenCodeHost(parsedChat.Hostname()) {
		chatReq.Header.Set("x-opencode-session", "ses_asksh_setup_test")
	}
	if apiKey != "" {
		chatReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	chatResp, err := client.Do(chatReq)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	chatBody, _ := io.ReadAll(io.LimitReader(chatResp.Body, 4096))
	_ = chatResp.Body.Close()

	if chatResp.StatusCode >= 200 && chatResp.StatusCode < 300 {
		return nil
	}
	return formatHTTPError(chatResp.StatusCode, chatBody)
}

func joinBaseURL(baseURL, suffix string) (string, *url.URL, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", nil, errors.New("base_url cannot be empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", nil, fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", nil, fmt.Errorf("URL %q must start with http:// or https://", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/") + suffix
	return u.String(), u, nil
}

func ensureTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func formatHTTPError(status int, body []byte) error {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(body, &parsed) == nil {
		msg = parsed.Error.Message
		if msg == "" {
			msg = parsed.Message
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		if msg != "" {
			return fmt.Errorf("authentication failed (HTTP %d): %s", status, msg)
		}
		return fmt.Errorf("authentication failed (HTTP %d)", status)
	}
	if msg != "" {
		return fmt.Errorf("HTTP %d: %s", status, msg)
	}
	return fmt.Errorf("HTTP %d", status)
}
