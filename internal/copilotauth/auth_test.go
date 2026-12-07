package copilotauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNormalizeHost(t *testing.T) {
	tests := map[string]struct {
		raw  string
		want string
	}{
		"empty defaults to github.com": {raw: "", want: "github.com"},
		"whitespace defaults":          {raw: "   ", want: "github.com"},
		"strips scheme and path":       {raw: "https://Greendale.ghe.com/login", want: "greendale.ghe.com"},
		"plain host":                   {raw: "company.ghe.com/", want: "company.ghe.com"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, NormalizeHost(tc.raw))
		})
	}
}

func TestDeviceFlowSuccessAndErrors(t *testing.T) {
	tests := map[string]struct {
		responses []string
		wantToken string
		wantErr   string
	}{
		"pending then slow_down then success": {
			responses: []string{
				`{"error":"authorization_pending"}`,
				`{"error":"slow_down"}`,
				`{"access_token":"gho_troy_barnes_token"}`,
			},
			wantToken: "gho_troy_barnes_token",
		},
		"access denied": {
			responses: []string{`{"error":"access_denied"}`},
			wantErr:   "denied",
		},
		"expired token": {
			responses: []string{`{"error":"expired_token"}`},
			wantErr:   "expired",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var pollCount atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case "/login/device/code":
					var body map[string]string
					r.NoError(json.NewDecoder(req.Body).Decode(&body))
					r.Equal(DefaultClientID, body["client_id"])
					r.Equal("read:user", body["scope"])
					_, _ = fmt.Fprint(w, `{"device_code":"dc-123","user_code":"TROY-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`)
				case "/login/oauth/access_token":
					idx := int(pollCount.Add(1)) - 1
					if idx >= len(tc.responses) {
						idx = len(tc.responses) - 1
					}
					_, _ = fmt.Fprint(w, tc.responses[idx])
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			var slept []time.Duration
			store := NewStore(filepath.Join(t.TempDir(), "copilot_auth.json")).WithBaseURLs(srv.URL, srv.URL)
			store.sleep = func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			}

			dc, err := store.RequestDeviceCode(context.Background(), "")
			r.NoError(err)
			r.Equal("dc-123", dc.DeviceCode)
			r.Equal("TROY-1234", dc.UserCode)
			r.Equal("https://github.com/login/device", dc.VerificationURI)

			tok, err := store.PollAccessToken(context.Background(), "", dc)
			if tc.wantErr != "" {
				r.Error(err)
				r.Contains(err.Error(), tc.wantErr)
				return
			}
			r.NoError(err)
			r.Equal(tc.wantToken, tok)
			r.Equal([]time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second}, slept)
		})
	}
}

func TestExchangeTokenAndResolveCaching(t *testing.T) {
	r := require.New(t)
	now := time.Unix(1_700_000_000, 0)
	var exchangeCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.Equal("/copilot_internal/v2/token", req.URL.Path)
		r.Equal("token gho_abed_oauth", req.Header.Get("Authorization"))
		r.Equal(CopilotIntegrationID, req.Header.Get("Copilot-Integration-Id"))
		r.Equal(EditorVersion, req.Header.Get("Editor-Version"))
		r.Equal(EditorPluginVersion, req.Header.Get("Editor-Plugin-Version"))
		r.Equal(UserAgent, req.Header.Get("User-Agent"))

		n := exchangeCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = fmt.Fprintf(w, `{"token":"tid=first;proxy-ep=proxy.business.githubcopilot.com","expires_at":%d}`, now.Add(30*time.Minute).Unix())
			return
		}
		_, _ = fmt.Fprintf(w, `{"token":"tid=refreshed","expires_at":%d,"endpoints":{"api":"https://api.enterprise.githubcopilot.com"}}`, now.Add(60*time.Minute).Unix())
	}))
	defer srv.Close()

	authPath := filepath.Join(t.TempDir(), "asksh", "copilot_auth.json")
	store := NewStore(authPath).WithBaseURLs(srv.URL, srv.URL)
	store.now = func() time.Time { return now }

	// Missing auth returns actionable prompt.
	_, _, err := store.Resolve(context.Background(), "", "", false)
	r.Error(err)
	r.Contains(err.Error(), "asksh auth copilot")

	// Save initial OAuth token and verify 0600 permissions.
	r.NoError(store.Save(AuthState{
		GitHubHost: "github.com",
		OAuthToken: "gho_abed_oauth",
	}))
	info, err := os.Stat(authPath)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), info.Mode().Perm())

	// First Resolve exchanges token and derives API base from proxy-ep.
	tok, base, err := store.Resolve(context.Background(), "", "", false)
	r.NoError(err)
	r.Equal("tid=first;proxy-ep=proxy.business.githubcopilot.com", tok)
	r.Equal("https://api.business.githubcopilot.com", base)
	r.Equal(int32(1), exchangeCalls.Load())

	// Second Resolve 20 minutes later uses cached token with zero network calls.
	now = now.Add(20 * time.Minute)
	tok, base, err = store.Resolve(context.Background(), "", "", false)
	r.NoError(err)
	r.Equal("tid=first;proxy-ep=proxy.business.githubcopilot.com", tok)
	r.Equal("https://api.business.githubcopilot.com", base)
	r.Equal(int32(1), exchangeCalls.Load())

	// Within 60s of expiry, Resolve refreshes automatically and prefers endpoints.api.
	now = now.Add(9*time.Minute + 15*time.Second)
	tok, base, err = store.Resolve(context.Background(), "", "", false)
	r.NoError(err)
	r.Equal("tid=refreshed", tok)
	r.Equal("https://api.enterprise.githubcopilot.com", base)
	r.Equal(int32(2), exchangeCalls.Load())

	// forceRefresh refreshes even when not near expiry.
	tok, base, err = store.Resolve(context.Background(), "", "", true)
	r.NoError(err)
	r.Equal("tid=refreshed", tok)
	r.Equal(int32(3), exchangeCalls.Load())

	// Delete removes file idempotently.
	r.NoError(store.Delete())
	r.NoError(store.Delete())
}

func TestResolveGHEAndExplicitOverrides(t *testing.T) {
	r := require.New(t)
	var exchangeCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		exchangeCalls.Add(1)
		r.Equal("token gho_explicit", req.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"token":"tid=from-explicit","expires_at":%d,"endpoints":{"api":"https://api.githubcopilot.com"}}`, time.Now().Add(time.Hour).Unix())
	}))
	defer srv.Close()

	authPath := filepath.Join(t.TempDir(), "copilot_auth.json")
	store := NewStore(authPath).WithBaseURLs(srv.URL, srv.URL)

	// Explicit tid= token bypasses exchange and disk completely.
	tok, base, err := store.Resolve(context.Background(), "tid=direct_session", "", false)
	r.NoError(err)
	r.Equal("tid=direct_session", tok)
	r.Equal(DefaultAPIBaseURL, base)
	r.Equal(int32(0), exchangeCalls.Load())

	// Explicit gho_ token exchanges via memCache without writing disk.
	tok, base, err = store.Resolve(context.Background(), "gho_explicit", "", false)
	r.NoError(err)
	r.Equal("tid=from-explicit", tok)
	r.Equal("https://api.githubcopilot.com", base)
	r.Equal(int32(1), exchangeCalls.Load())
	_, statErr := os.Stat(authPath)
	r.ErrorIs(statErr, os.ErrNotExist)

	// Cached in memCache on second call.
	tok, _, err = store.Resolve(context.Background(), "gho_explicit", "https://custom.copilot.local", false)
	r.NoError(err)
	r.Equal("tid=from-explicit", tok)
	r.Equal(int32(1), exchangeCalls.Load())

	// *.ghe.com uses direct OAuth token without hitting /copilot_internal/v2/token.
	st, err := store.ExchangeToken(context.Background(), "greendale.ghe.com", "gho_enterprise")
	r.NoError(err)
	r.True(st.DirectOAuth)
	r.Equal("gho_enterprise", st.Token)
	r.Equal("https://copilot-api.greendale.ghe.com", st.APIBaseURL)
	r.Equal(int32(1), exchangeCalls.Load())
}

func TestFetchModelsAndPreferredEndpoints(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.Equal("/models", req.URL.Path)
		r.Equal("Bearer tid=abc", req.Header.Get("Authorization"))
		r.Equal(CopilotIntegrationID, req.Header.Get("Copilot-Integration-Id"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[
			{"id":"gpt-5.3-codex","name":"GPT-5.3 Codex","model_picker_enabled":true,"capabilities":{"type":"chat"},"supported_endpoints":["/responses"]},
			{"id":"claude-sonnet-4","name":"Claude Sonnet 4","model_picker_enabled":true,"capabilities":{"type":"chat"},"supported_endpoints":["/chat/completions","/messages"]},
			{"id":"gpt-4o","name":"gpt-4o","model_picker_enabled":true,"capabilities":{"type":"chat"},"supported_endpoints":["/chat/completions","/responses"]},
			{"id":"hidden-model","name":"Hidden","model_picker_enabled":false,"capabilities":{"type":"chat"},"supported_endpoints":["/chat/completions"]},
			{"id":"text-embedding-3-small","name":"Embed","model_picker_enabled":true,"capabilities":{"type":"embeddings"},"supported_endpoints":["/embeddings"]},
			{"id":"legacy-completion","name":"Completions","model_picker_enabled":true,"capabilities":{"type":"chat"},"supported_endpoints":["/completions"]}
		]}`)
	}))
	defer srv.Close()

	authPath := filepath.Join(t.TempDir(), "copilot_auth.json")
	store := NewStore(authPath)
	r.NoError(store.Save(AuthState{GitHubHost: "github.com", OAuthToken: "gho_123"}))

	models, err := store.FetchModels(context.Background(), "tid=abc", srv.URL)
	r.NoError(err)
	r.Len(models, 3)
	r.Equal("claude-sonnet-4", models[0].ID)
	r.Equal(EndpointChatCompletions, PreferredEndpointFromSupported(models[0].SupportedEndpoints))
	r.Equal("gpt-4o", models[1].ID)
	r.Equal("", models[1].Name)
	r.Equal(EndpointChatCompletions, PreferredEndpointFromSupported(models[1].SupportedEndpoints))
	r.Equal("gpt-5.3-codex", models[2].ID)
	r.Equal(EndpointResponses, PreferredEndpointFromSupported(models[2].SupportedEndpoints))

	// RecordEndpoint persists across reloads.
	store.RecordEndpoint("gpt-5.3-codex", EndpointResponses)
	reloaded := NewStore(authPath)
	r.Equal(EndpointResponses, reloaded.PreferredEndpoint("GPT-5.3-Codex"))
}
