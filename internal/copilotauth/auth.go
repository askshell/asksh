// Package copilotauth manages GitHub Copilot OAuth Device Flow credentials,
// short-lived Copilot session token exchange, model discovery, and disk caching.
package copilotauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rselbach/asksh/internal/paths"
)

const (
	// DefaultClientID is the public OAuth App client ID used for GitHub Copilot device flow.
	DefaultClientID = "Iv1.b507a08c87ecfe98"
	// DefaultGitHubHost is the default GitHub host for OAuth and token exchange.
	DefaultGitHubHost = "github.com"
	// DefaultAPIBaseURL is the fallback GitHub Copilot inference base URL.
	DefaultAPIBaseURL = "https://api.githubcopilot.com"

	// CopilotIntegrationID identifies the integration mode expected by Copilot endpoints.
	CopilotIntegrationID = "vscode-chat"
	// EditorVersion identifies the host editor header sent to Copilot endpoints.
	EditorVersion = "vscode/1.103.2"
	// EditorPluginVersion identifies the plugin version header sent to Copilot endpoints.
	EditorPluginVersion = "copilot-chat/0.26.7"
	// OpenAIIntent identifies the chat conversation intent header sent to Copilot endpoints.
	OpenAIIntent = "conversation-panel"
	// GitHubAPIVersion specifies the GitHub API version header sent to Copilot endpoints.
	GitHubAPIVersion = "2025-04-01"
	// UserAgent is the User-Agent string sent to GitHub Copilot endpoints.
	UserAgent = "GitHubCopilotChat/0.26.7"

	// EndpointChatCompletions represents the /chat/completions API path.
	EndpointChatCompletions = "/chat/completions"
	// EndpointResponses represents the /responses API path.
	EndpointResponses = "/responses"

	tokenRefreshMarginSeconds = 60
	defaultTokenTTLSeconds    = 1500
	defaultPollInterval       = 5 * time.Second
)

var proxyEndpointRE = regexp.MustCompile(`(?:^|;)proxy-ep=([^;]+)`)

// AuthState is the JSON representation persisted in copilot_auth.json.
type AuthState struct {
	GitHubHost     string            `json:"github_host"`
	OAuthToken     string            `json:"oauth_token"`
	CopilotToken   string            `json:"copilot_token,omitempty"`
	APIBaseURL     string            `json:"api_base_url,omitempty"`
	ExpiresAt      int64             `json:"expires_at,omitempty"`
	ModelEndpoints map[string]string `json:"model_endpoints,omitempty"`
}

// DeviceCode holds the pending OAuth Device Flow challenge returned by GitHub.
type DeviceCode struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	ExpiresIn       int
	Interval        int
}

// SessionToken represents an exchanged Copilot bearer token and target API base URL.
type SessionToken struct {
	Token       string
	APIBaseURL  string
	ExpiresAt   int64
	DirectOAuth bool
}

// Model describes an available chat model returned by Copilot /models.
type Model struct {
	ID                 string
	Name               string
	SupportedEndpoints []string
}

// Store manages persisted GitHub Copilot credentials and short-lived session token caching.
type Store struct {
	path         string
	clientID     string
	httpClient   *http.Client
	now          func() time.Time
	sleep        func(context.Context, time.Duration) error
	oauthBaseURL string
	tokenBaseURL string

	mu             sync.Mutex
	memCache       map[string]SessionToken
	modelEndpoints map[string]string
}

// NewDefaultStore returns a Store backed by paths.CopilotAuthFile().
func NewDefaultStore() *Store {
	return NewStore(paths.CopilotAuthFile())
}

// NewStore returns a Store backed by path.
func NewStore(path string) *Store {
	return &Store{
		path:           strings.TrimSpace(path),
		httpClient:     defaultHTTPClient(),
		now:            time.Now,
		sleep:          sleepWithContext,
		memCache:       make(map[string]SessionToken),
		modelEndpoints: make(map[string]string),
	}
}

// WithHTTPClient overrides the HTTP client used for OAuth, token exchange, and model discovery.
func (s *Store) WithHTTPClient(client *http.Client) *Store {
	if client != nil {
		s.httpClient = client
	}
	return s
}

// WithBaseURLs overrides OAuth and token exchange base URLs (intended for tests).
func (s *Store) WithBaseURLs(oauthBaseURL, tokenBaseURL string) *Store {
	s.oauthBaseURL = strings.TrimRight(strings.TrimSpace(oauthBaseURL), "/")
	s.tokenBaseURL = strings.TrimRight(strings.TrimSpace(tokenBaseURL), "/")
	return s
}

func defaultHTTPClient() *http.Client {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Headers builds the standard HTTP headers required by GitHub Copilot endpoints.
func Headers(bearerToken, initiator string) map[string]string {
	h := map[string]string{
		"Copilot-Integration-Id": CopilotIntegrationID,
		"Editor-Version":         EditorVersion,
		"Editor-Plugin-Version":  EditorPluginVersion,
		"Openai-Intent":          OpenAIIntent,
		"X-GitHub-Api-Version":   GitHubAPIVersion,
		"User-Agent":             UserAgent,
	}
	if bearerToken != "" {
		h["Authorization"] = "Bearer " + bearerToken
	}
	if initiator != "" {
		h["X-Initiator"] = initiator
	}
	return h
}

// ApplyHeaders sets the standard GitHub Copilot headers on h.
func ApplyHeaders(h http.Header, bearerToken, initiator string) {
	if h == nil {
		return
	}
	for k, v := range Headers(bearerToken, initiator) {
		h.Set(k, v)
	}
}

// NormalizeHost cleans a GitHub host input by trimming scheme/path and defaulting empty to github.com.
func NormalizeHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultGitHubHost
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			s = u.Hostname()
		} else {
			_, after, _ := strings.Cut(s, "://")
			s = after
		}
	}
	if before, _, ok := strings.Cut(s, "/"); ok {
		s = before
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return DefaultGitHubHost
	}
	return s
}

func (s *Store) effectiveClientID() string {
	if strings.TrimSpace(s.clientID) != "" {
		return strings.TrimSpace(s.clientID)
	}
	if env := strings.TrimSpace(os.Getenv("ASKSH_COPILOT_CLIENT_ID")); env != "" {
		return env
	}
	return DefaultClientID
}

func (s *Store) client() *http.Client {
	if s.httpClient != nil {
		return s.httpClient
	}
	return defaultHTTPClient()
}

func (s *Store) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Store) wait(ctx context.Context, d time.Duration) error {
	if s.sleep != nil {
		return s.sleep(ctx, d)
	}
	return sleepWithContext(ctx, d)
}

func (s *Store) oauthEndpoint(host, suffix string) string {
	if s.oauthBaseURL != "" {
		return s.oauthBaseURL + suffix
	}
	return "https://" + NormalizeHost(host) + suffix
}

func (s *Store) tokenExchangeEndpoint(host string) string {
	if s.tokenBaseURL != "" {
		return s.tokenBaseURL + "/copilot_internal/v2/token"
	}
	norm := NormalizeHost(host)
	if norm == DefaultGitHubHost {
		return "https://api.github.com/copilot_internal/v2/token"
	}
	return "https://" + norm + "/api/v3/copilot_internal/v2/token"
}

// Load reads AuthState from the store path on disk.
func (s *Store) Load() (AuthState, error) {
	if s.path == "" {
		return AuthState{}, errors.New("copilot auth store path is empty")
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return AuthState{}, err
	}
	var state AuthState
	if err := json.Unmarshal(data, &state); err != nil {
		return AuthState{}, fmt.Errorf("parsing %s: %w", s.path, err)
	}
	return state, nil
}

// Save writes state atomically to disk with 0600 permissions.
func (s *Store) Save(state AuthState) error {
	if s.path == "" {
		return errors.New("copilot auth store path is empty")
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating auth directory: %w", err)
	}
	if state.GitHubHost != "" {
		state.GitHubHost = NormalizeHost(state.GitHubHost)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding copilot auth state: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".copilot-auth-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp auth file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temp auth file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting auth file permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp auth file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("saving auth file: %w", err)
	}
	return nil
}

// Delete removes the persisted auth file if it exists.
func (s *Store) Delete() error {
	if s.path == "" {
		return errors.New("copilot auth store path is empty")
	}
	err := os.Remove(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RequestDeviceCode initiates the GitHub OAuth Device Authorization flow.
func (s *Store) RequestDeviceCode(ctx context.Context, host string) (DeviceCode, error) {
	endpoint := s.oauthEndpoint(host, "/login/device/code")
	body, err := json.Marshal(map[string]string{
		"client_id": s.effectiveClientID(),
		"scope":     "read:user",
	})
	if err != nil {
		return DeviceCode{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return DeviceCode{}, fmt.Errorf("creating device code request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)

	resp, err := s.client().Do(req)
	if err != nil {
		return DeviceCode{}, fmt.Errorf("requesting GitHub device code: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return DeviceCode{}, fmt.Errorf("reading device code response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return DeviceCode{}, fmt.Errorf("device code request failed (HTTP %d): %s", resp.StatusCode, extractJSONError(raw))
	}

	var decoded struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
		ErrorDesc       string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return DeviceCode{}, fmt.Errorf("decoding device code response: %w", err)
	}
	if decoded.Error != "" {
		msg := decoded.ErrorDesc
		if msg == "" {
			msg = decoded.Error
		}
		return DeviceCode{}, fmt.Errorf("GitHub device authorization failed: %s", msg)
	}
	if decoded.DeviceCode == "" || decoded.UserCode == "" {
		return DeviceCode{}, errors.New("GitHub returned an incomplete device code response")
	}

	uri := strings.TrimSpace(decoded.VerificationURI)
	if uri == "" {
		uri = s.oauthEndpoint(host, "/login/device")
	}
	interval := decoded.Interval
	if interval <= 0 {
		interval = int(defaultPollInterval / time.Second)
	}

	return DeviceCode{
		DeviceCode:      decoded.DeviceCode,
		UserCode:        decoded.UserCode,
		VerificationURI: uri,
		ExpiresIn:       decoded.ExpiresIn,
		Interval:        interval,
	}, nil
}

// PollAccessToken polls GitHub until the user completes device authorization and returns the OAuth token.
func (s *Store) PollAccessToken(ctx context.Context, host string, dc DeviceCode) (string, error) {
	if strings.TrimSpace(dc.DeviceCode) == "" {
		return "", errors.New("device code cannot be empty")
	}

	pollCtx := ctx
	var cancel context.CancelFunc
	if dc.ExpiresIn > 0 {
		pollCtx, cancel = context.WithTimeout(ctx, time.Duration(dc.ExpiresIn)*time.Second)
		defer cancel()
	}

	interval := defaultPollInterval
	if dc.Interval > 0 {
		interval = time.Duration(dc.Interval) * time.Second
	}

	endpoint := s.oauthEndpoint(host, "/login/oauth/access_token")
	payload, err := json.Marshal(map[string]string{
		"client_id":   s.effectiveClientID(),
		"device_code": dc.DeviceCode,
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
	})
	if err != nil {
		return "", err
	}

	for {
		if err := s.wait(pollCtx, interval); err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return "", errors.New("GitHub device code expired; retry login")
			}
			return "", err
		}

		req, err := http.NewRequestWithContext(pollCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return "", fmt.Errorf("creating access token request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", UserAgent)

		resp, err := s.client().Do(req)
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return "", errors.New("GitHub device code expired; retry login")
			}
			return "", fmt.Errorf("polling GitHub access token: %w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return "", fmt.Errorf("reading access token response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("GitHub token polling failed (HTTP %d): %s", resp.StatusCode, extractJSONError(raw))
		}

		var decoded struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			ErrorDesc   string `json:"error_description"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return "", fmt.Errorf("decoding access token response: %w", err)
		}

		switch decoded.Error {
		case "":
			if decoded.AccessToken == "" {
				return "", errors.New("GitHub returned an empty OAuth token")
			}
			return decoded.AccessToken, nil
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			continue
		case "expired_token":
			return "", errors.New("GitHub device code expired; retry login")
		case "access_denied":
			return "", errors.New("GitHub authorization was denied")
		default:
			msg := decoded.ErrorDesc
			if msg == "" {
				msg = decoded.Error
			}
			return "", fmt.Errorf("GitHub device authorization failed: %s", msg)
		}
	}
}

// ExchangeToken exchanges a GitHub OAuth token for a short-lived Copilot session token and API base URL.
func (s *Store) ExchangeToken(ctx context.Context, host, oauthToken string) (SessionToken, error) {
	if strings.TrimSpace(oauthToken) == "" {
		return SessionToken{}, errors.New("GitHub OAuth token is empty")
	}
	normHost := NormalizeHost(host)
	if strings.HasSuffix(normHost, ".ghe.com") {
		return SessionToken{
			Token:       oauthToken,
			APIBaseURL:  "https://copilot-api." + normHost,
			DirectOAuth: true,
		}, nil
	}

	endpoint := s.tokenExchangeEndpoint(normHost)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return SessionToken{}, fmt.Errorf("creating token exchange request: %w", err)
	}
	ApplyHeaders(req.Header, "", "")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "token "+oauthToken)

	resp, err := s.client().Do(req)
	if err != nil {
		return SessionToken{}, fmt.Errorf("exchanging GitHub token for Copilot token: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return SessionToken{}, fmt.Errorf("reading Copilot token response: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		msg := extractJSONError(raw)
		return SessionToken{}, fmt.Errorf("GitHub Copilot token exchange unauthorized (HTTP 401): re-run 'asksh auth copilot'%s", suffixError(msg))
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		msg := extractJSONError(raw)
		return SessionToken{}, fmt.Errorf("GitHub Copilot token exchange failed (HTTP %d): ensure an active Copilot subscription%s", resp.StatusCode, suffixError(msg))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SessionToken{}, fmt.Errorf("GitHub Copilot token exchange failed (HTTP %d): %s", resp.StatusCode, extractJSONError(raw))
	}

	var decoded struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
		RefreshIn int64  `json:"refresh_in"`
		Endpoints struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return SessionToken{}, fmt.Errorf("decoding Copilot token response: %w", err)
	}
	if strings.TrimSpace(decoded.Token) == "" {
		return SessionToken{}, errors.New("empty token returned by Copilot token exchange")
	}

	apiBase := deriveAPIBaseURL(decoded.Endpoints.API, decoded.Token)
	exp := decoded.ExpiresAt
	if exp <= 0 {
		ttl := decoded.RefreshIn
		if ttl <= 0 {
			ttl = defaultTokenTTLSeconds
		}
		exp = s.currentTime().Unix() + ttl
	}

	return SessionToken{
		Token:      decoded.Token,
		APIBaseURL: apiBase,
		ExpiresAt:  exp,
	}, nil
}

// Resolve returns a valid Copilot bearer token and inference base URL, refreshing when expired or forced.
func (s *Store) Resolve(ctx context.Context, explicitToken, explicitBaseURL string, forceRefresh bool) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	explicitToken = strings.TrimSpace(explicitToken)
	if explicitToken != "" {
		return s.resolveExplicitLocked(ctx, explicitToken, explicitBaseURL, forceRefresh)
	}

	state, err := s.Load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", errors.New("GitHub Copilot is not authenticated; run 'asksh auth copilot' or 'asksh setup'")
		}
		return "", "", err
	}
	if strings.TrimSpace(state.OAuthToken) == "" {
		return "", "", errors.New("GitHub Copilot is not authenticated; run 'asksh auth copilot' or 'asksh setup'")
	}

	host := NormalizeHost(state.GitHubHost)
	now := s.currentTime().Unix()
	isGHE := strings.HasSuffix(host, ".ghe.com")
	if !forceRefresh && state.CopilotToken != "" && (isGHE || state.ExpiresAt == 0 || now < state.ExpiresAt-tokenRefreshMarginSeconds) {
		return state.CopilotToken, effectiveBaseURL(state.APIBaseURL, explicitBaseURL), nil
	}

	st, err := s.ExchangeToken(ctx, host, state.OAuthToken)
	if err != nil {
		return "", "", err
	}
	state.GitHubHost = host
	state.CopilotToken = st.Token
	state.APIBaseURL = st.APIBaseURL
	state.ExpiresAt = st.ExpiresAt
	_ = s.Save(state)

	return st.Token, effectiveBaseURL(st.APIBaseURL, explicitBaseURL), nil
}

func (s *Store) resolveExplicitLocked(ctx context.Context, explicitToken, explicitBaseURL string, forceRefresh bool) (string, string, error) {
	if isSessionToken(explicitToken) {
		return explicitToken, effectiveBaseURL("", explicitBaseURL), nil
	}

	now := s.currentTime().Unix()
	if !forceRefresh {
		if cached, ok := s.memCache[explicitToken]; ok {
			if cached.DirectOAuth || cached.ExpiresAt == 0 || now < cached.ExpiresAt-tokenRefreshMarginSeconds {
				return cached.Token, effectiveBaseURL(cached.APIBaseURL, explicitBaseURL), nil
			}
		}
	}

	host := inferHostFromBaseURL(explicitBaseURL)
	st, err := s.ExchangeToken(ctx, host, explicitToken)
	if err != nil {
		return "", "", err
	}
	if s.memCache == nil {
		s.memCache = make(map[string]SessionToken)
	}
	s.memCache[explicitToken] = st
	return st.Token, effectiveBaseURL(st.APIBaseURL, explicitBaseURL), nil
}

// PreferredEndpoint returns any recorded preferred endpoint path ("/chat/completions" or "/responses") for model.
func (s *Store) PreferredEndpoint(model string) string {
	key := normalizeModelKey(model)
	if key == "" {
		return ""
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if ep := s.modelEndpoints[key]; ep != "" {
		return ep
	}
	if s.path == "" {
		return ""
	}
	state, err := s.Load()
	if err != nil || state.ModelEndpoints == nil {
		return ""
	}
	return state.ModelEndpoints[key]
}

// RecordEndpoint caches the working endpoint path ("/chat/completions" or "/responses") for model.
func (s *Store) RecordEndpoint(model, endpoint string) {
	key := normalizeModelKey(model)
	ep := normalizeEndpointPath(endpoint)
	if key == "" || ep == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.modelEndpoints == nil {
		s.modelEndpoints = make(map[string]string)
	}
	s.modelEndpoints[key] = ep

	if s.path == "" {
		return
	}
	state, err := s.Load()
	if err != nil {
		return
	}
	if state.ModelEndpoints == nil {
		state.ModelEndpoints = make(map[string]string)
	}
	if state.ModelEndpoints[key] == ep {
		return
	}
	state.ModelEndpoints[key] = ep
	_ = s.Save(state)
}

// FetchModels queries GET <apiBaseURL>/models and returns chat models compatible with /chat/completions or /responses.
func (s *Store) FetchModels(ctx context.Context, bearerToken, apiBaseURL string) ([]Model, error) {
	base := effectiveBaseURL(apiBaseURL, "")
	endpoint := base + "/models"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("creating Copilot /models request: %w", err)
	}
	ApplyHeaders(req.Header, bearerToken, "")
	req.Header.Set("Accept", "application/json")

	resp, err := s.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching Copilot models: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("reading Copilot models response: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("authentication failed (HTTP %d)%s", resp.StatusCode, suffixError(extractJSONError(raw)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d%s", resp.StatusCode, suffixError(extractJSONError(raw)))
	}

	var decoded struct {
		Data []struct {
			ID                 string   `json:"id"`
			Name               string   `json:"name"`
			Type               string   `json:"type"`
			ModelPickerEnabled *bool    `json:"model_picker_enabled"`
			SupportedEndpoints []string `json:"supported_endpoints"`
			Capabilities       struct {
				Type string `json:"type"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("decoding Copilot /models response: %w", err)
	}

	seen := make(map[string]struct{}, len(decoded.Data))
	models := make([]Model, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if item.ModelPickerEnabled != nil && !*item.ModelPickerEnabled {
			continue
		}
		capType := strings.ToLower(strings.TrimSpace(item.Capabilities.Type))
		if capType != "" && capType != "chat" {
			continue
		}
		itemType := strings.ToLower(strings.TrimSpace(item.Type))
		if itemType != "" && itemType != "chat" {
			continue
		}
		if len(item.SupportedEndpoints) > 0 && PreferredEndpointFromSupported(item.SupportedEndpoints) == "" {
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
		models = append(models, Model{
			ID:                 id,
			Name:               name,
			SupportedEndpoints: append([]string(nil), item.SupportedEndpoints...),
		})
	}

	sort.Slice(models, func(i, j int) bool {
		return models[i].ID < models[j].ID
	})
	return models, nil
}

// PreferredEndpointFromSupported picks the asksh-supported inference path from a model's supported_endpoints list.
// It returns "/responses" only when Responses is supported and Chat Completions is absent, keeping dual-endpoint
// models on "/chat/completions" and returning "" when neither protocol is supported.
func PreferredEndpointFromSupported(endpoints []string) string {
	var hasChat, hasResponses bool
	for _, raw := range endpoints {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "/chat/completions", "/v1/chat/completions":
			hasChat = true
		case "/responses", "/v1/responses":
			hasResponses = true
		}
	}
	if hasResponses && !hasChat {
		return EndpointResponses
	}
	if hasChat {
		return EndpointChatCompletions
	}
	return ""
}

func isSessionToken(tok string) bool {
	return strings.Contains(tok, "tid=") || strings.HasPrefix(tok, "tid_")
}

func inferHostFromBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultGitHubHost
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return DefaultGitHubHost
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".ghe.com") {
		return DefaultGitHubHost
	}
	host = strings.TrimPrefix(host, "copilot-api.")
	host = strings.TrimPrefix(host, "api.")
	if host == "" {
		return DefaultGitHubHost
	}
	return host
}

func deriveAPIBaseURL(explicitEndpoint, sessionToken string) string {
	if clean := strings.TrimRight(strings.TrimSpace(explicitEndpoint), "/"); clean != "" {
		return clean
	}
	if m := proxyEndpointRE.FindStringSubmatch(sessionToken); len(m) == 2 {
		ep := strings.TrimSpace(m[1])
		ep = strings.TrimPrefix(ep, "https://")
		ep = strings.TrimPrefix(ep, "http://")
		ep = strings.TrimRight(ep, "/")
		if strings.HasPrefix(ep, "proxy.") {
			ep = "api." + strings.TrimPrefix(ep, "proxy.")
		}
		if ep != "" {
			return "https://" + ep
		}
	}
	return DefaultAPIBaseURL
}

func effectiveBaseURL(derived, override string) string {
	if clean := strings.TrimRight(strings.TrimSpace(override), "/"); clean != "" {
		return clean
	}
	if clean := strings.TrimRight(strings.TrimSpace(derived), "/"); clean != "" {
		return clean
	}
	return DefaultAPIBaseURL
}

func normalizeModelKey(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

func normalizeEndpointPath(endpoint string) string {
	switch strings.ToLower(strings.TrimSpace(endpoint)) {
	case EndpointResponses, "/v1/responses":
		return EndpointResponses
	case EndpointChatCompletions, "/v1/chat/completions":
		return EndpointChatCompletions
	default:
		return ""
	}
}

func extractJSONError(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message          string `json:"message"`
		ErrorDescription string `json:"error_description"`
		ErrorCode        string `json:"error_code"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		if parsed.Error.Message != "" {
			return parsed.Error.Message
		}
		if parsed.Message != "" {
			return parsed.Message
		}
		if parsed.ErrorDescription != "" {
			return parsed.ErrorDescription
		}
		if parsed.ErrorCode != "" {
			return parsed.ErrorCode
		}
	}
	return strings.TrimSpace(string(body))
}

func suffixError(msg string) string {
	if msg == "" {
		return ""
	}
	return ": " + msg
}
