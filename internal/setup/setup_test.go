package setup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/copilotauth"
	"github.com/stretchr/testify/require"
)

func keyRune(ch rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: ch, Text: string(ch)}
}

func keySpecial(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code}
}

func TestParseCommandLine(t *testing.T) {
	tests := map[string]struct {
		raw     string
		wantRun string
		wantArg []string
		wantErr bool
	}{
		"simple": {
			raw:     "op read op://Greendale/DeepSeek/key",
			wantRun: "op",
			wantArg: []string{"read", "op://Greendale/DeepSeek/key"},
		},
		"double_quoted": {
			raw:     `op read "op://Study Room/API Key/password"`,
			wantRun: "op",
			wantArg: []string{"read", "op://Study Room/API Key/password"},
		},
		"single_quoted": {
			raw:     `sh -c 'echo troy-and-abed'`,
			wantRun: "sh",
			wantArg: []string{"-c", "echo troy-and-abed"},
		},
		"empty": {
			raw:     "   ",
			wantErr: true,
		},
		"unclosed": {
			raw:     `op read "unclosed`,
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := ParseCommandLine(tc.raw)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.wantRun, got.Run)
			r.Equal(tc.wantArg, got.Args)
		})
	}
}

func TestWriteConfigRoundTrip(t *testing.T) {
	tests := map[string]struct {
		res     Result
		wantKey string
	}{
		"env": {
			res: Result{
				BaseURL: "https://api.deepseek.com/v1",
				Model:   "deepseek-chat",
				KeyMode: KeyModeEnv,
				KeyEnv:  "TEST_ASKSH_DS_KEY",
				Models: []config.ModelEntry{
					{Alias: "chat", Name: "DeepSeek Chat", Model: "deepseek-chat"},
					{Alias: "reasoner", Name: "DeepSeek Reasoner", Model: "deepseek-reasoner"},
				},
			},
			wantKey: "troy-key",
		},
		"cmd": {
			res: Result{
				BaseURL: "https://openrouter.ai/api/v1",
				Model:   "anthropic/claude-sonnet-4",
				KeyMode: KeyModeCmd,
				KeyCmd:  &config.CommandSpec{Run: "printf", Args: []string{"abed-key\n"}},
			},
			wantKey: "abed-key",
		},
		"literal": {
			res: Result{
				BaseURL:    "https://api.openai.com/v1",
				Model:      "gpt-4.1-mini",
				KeyMode:    KeyModeLiteral,
				KeyLiteral: "sk-greendale-literal",
			},
			wantKey: "sk-greendale-literal",
		},
		"none": {
			res: Result{
				BaseURL: "http://localhost:11434/v1",
				Model:   "qwen2.5-coder:7b",
				KeyMode: KeyModeNone,
			},
			wantKey: "",
		},
		"copilot": {
			res: Result{
				Provider: "copilot",
				Model:    "claude-sonnet-4",
				KeyMode:  KeyModeNone,
			},
			wantKey: "",
		},
	}

	t.Setenv("TEST_ASKSH_DS_KEY", "troy-key")

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			path := filepath.Join(t.TempDir(), "asksh", "config.toml")
			r.NoError(WriteConfig(path, tc.res))

			info, err := os.Stat(path)
			r.NoError(err)
			r.Equal(os.FileMode(0o600), info.Mode().Perm())

			cfg, err := config.Load(path)
			r.NoError(err)
			r.Equal(tc.res.Provider, cfg.Provider)
			r.Equal(tc.res.BaseURL, cfg.BaseURL)
			r.Equal(tc.res.Model, cfg.Model)
			r.Equal(len(tc.res.Models), len(cfg.Models))

			gotKey, err := cfg.APIKey.Resolve(context.Background())
			r.NoError(err)
			r.Equal(tc.wantKey, gotKey)
		})
	}
}

func TestFetchModels(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.Equal("/v1/models", req.URL.Path)
		r.Equal("Bearer token-123", req.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[
			{"id":"z-model","name":"Zeta"},
			{"id":"a-model","name":"a-model"},
			{"id":"claude-sonnet-4-6","name":"Claude Sonnet 4.6","type":"chat","owned_by":"opencode"},
			{"id":"mimo-free","name":"Free Model","type":"chat","owned_by":"opencode"},
			{"id":"text-embedding-3-small","name":"Embedding","type":"embedding","owned_by":"opencode"},
			{"id":"jev-1.14","name":"Decision","type":"decision","owned_by":"opencode"},
			{"id":"z-model","name":"Duplicate"},
			{"id":" ","name":"Blank"}
		]}`)
	}))
	defer srv.Close()

	got, err := FetchModels(context.Background(), srv.URL+"/v1", "token-123")
	r.NoError(err)
	r.Equal([]ModelInfo{
		{ID: "a-model", Name: ""},
		{ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6"},
		{ID: "z-model", Name: "Zeta"},
	}, got)
}

func TestConnectionCheck(t *testing.T) {
	tests := map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"models_ok": {
			handler: func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/v1/models" && req.Header.Get("Authorization") == "Bearer valid-key" {
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprint(w, `{"data":[{"id":"deepseek-chat"}]}`)
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
			},
		},
		"auth_failed": {
			handler: func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"message":"Invalid key"}}`)
			},
			wantErr: "authentication failed (HTTP 401): Invalid key",
		},
		"fallback_chat_completions": {
			handler: func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/v1/models" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if req.URL.Path == "/v1/chat/completions" {
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprint(w, `{"id":"ok"}`)
					return
				}
				w.WriteHeader(http.StatusBadRequest)
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			err := TestConnection(context.Background(), srv.URL+"/v1", "valid-key", "deepseek-chat")
			if tc.wantErr != "" {
				r.Error(err)
				r.Contains(err.Error(), tc.wantErr)
				return
			}
			r.NoError(err)
		})
	}
}

func TestWizardOpenCodeGoOrderProviderModelKeyReview(t *testing.T) {
	r := require.New(t)
	t.Setenv("OPENCODE_API_KEY", "troy-go-key")

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m := NewModel(cfgPath)

	var seenKey string
	m.fetchModels = func(_ context.Context, baseURL, apiKey string) ([]ModelInfo, error) {
		r.Equal("https://opencode.ai/inference/go/openai/v1", baseURL)
		seenKey = apiKey
		return []ModelInfo{
			{ID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash"},
			{ID: "glm-5.4", Name: "GLM-5.4"},
		}, nil
	}

	// Step 1: Select OpenCode Go (second preset) -> enters Step 2 (Model) and fetches models.
	m.Update(keySpecial(tea.KeyDown))
	_, fetchCmd := m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepModel, m.step)
	r.True(m.modelsLoading)
	r.NotNil(fetchCmd)

	m.Update(fetchCmd())
	r.False(m.modelsLoading)
	r.Equal("troy-go-key", seenKey)
	r.Len(m.filteredModels, 2)

	// Type filter "glm" and select glm-5.4 -> Step 3 (API Key Mode).
	for _, ch := range "glm" {
		m.Update(keyRune(ch))
	}
	r.Len(m.filteredModels, 1)
	r.Equal("glm-5.4", m.filteredModels[0].ID)
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepKeyMode, m.step)

	// Step 3: Select Environment variable -> accept default OPENCODE_API_KEY -> Step 4 (Review).
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepKeyValue, m.step)
	r.Equal("OPENCODE_API_KEY", m.keyField.String())
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepReview, m.step)
	r.Contains(m.View().Content, "https://opencode.ai/inference/go/openai/v1")
	r.Contains(m.View().Content, "glm-5.4")

	// Save on Enter.
	_, quitCmd := m.Update(keySpecial(tea.KeyEnter))
	r.NotNil(quitCmd)
	r.True(m.Result().Saved)

	cfg, err := config.Load(cfgPath)
	r.NoError(err)
	r.Equal("https://opencode.ai/inference/go/openai/v1", cfg.BaseURL)
	r.Equal("glm-5.4", cfg.Model)
	r.Equal("OPENCODE_API_KEY", cfg.APIKey.Env)
}

func TestWizardModelAuthFallbackAndTabDetour(t *testing.T) {
	r := require.New(t)

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m := NewModel(cfgPath)
	m.fetchModels = func(_ context.Context, _ string, apiKey string) ([]ModelInfo, error) {
		if apiKey == "" {
			return nil, errors.New("authentication failed (HTTP 401)")
		}
		return []ModelInfo{{ID: "greendale-chat", Name: "Greendale Chat"}}, nil
	}

	// Select Custom URL (index 5) without a key -> auth failure -> stepCustomModel with [Tab] hint.
	for range 5 {
		m.Update(keySpecial(tea.KeyDown))
	}
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepCustomURL, m.step)
	for _, ch := range "https://api.greendale.edu/v1" {
		m.Update(keyRune(ch))
	}
	_, fetchCmd := m.Update(keySpecial(tea.KeyEnter))
	m.Update(fetchCmd())

	r.Equal(stepCustomModel, m.step)
	r.True(m.modelNeedsAuth)
	r.Contains(m.View().Content, "requires an API key to list models")
	r.Contains(m.View().Content, "[Tab]")

	// Press Tab to configure literal API key first, then auto-fetch live models.
	m.Update(keySpecial(tea.KeyTab))
	r.Equal(stepKeyMode, m.step)
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepKeyValue, m.step)

	for _, ch := range "sk-live-token" {
		m.Update(keyRune(ch))
	}
	_, fetchWithKeyCmd := m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepModel, m.step)
	r.NotNil(fetchWithKeyCmd)
	m.Update(fetchWithKeyCmd())
	r.False(m.modelsLoading)
	r.Len(m.filteredModels, 1)

	// Choosing a model skips Key step (already configured) and goes straight to Review.
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepReview, m.step)

	_, quitCmd := m.Update(keySpecial(tea.KeyEnter))
	r.NotNil(quitCmd)
	r.True(m.Result().Saved)

	cfg, err := config.Load(cfgPath)
	r.NoError(err)
	r.Equal("greendale-chat", cfg.Model)
	r.Equal("sk-live-token", cfg.APIKey.Literal)
}

func TestWizardCustomLiteralMaskedAndBackCancel(t *testing.T) {
	r := require.New(t)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m := NewModel(cfgPath)
	m.fetchModels = func(context.Context, string, string) ([]ModelInfo, error) {
		return nil, errors.New("not supported")
	}

	// Navigate to Custom URL (last preset, index 5).
	for range 5 {
		m.Update(keySpecial(tea.KeyDown))
	}
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepCustomURL, m.step)

	for _, ch := range "https://llm.greendale.edu/v1" {
		m.Update(keyRune(ch))
	}
	_, fetchCmd := m.Update(keySpecial(tea.KeyEnter))
	m.Update(fetchCmd())
	r.Equal(stepCustomModel, m.step)

	for _, ch := range "dean-model" {
		m.Update(keyRune(ch))
	}
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepKeyMode, m.step)

	// Select Direct input (index 2).
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepKeyValue, m.step)

	secret := "sk-super-secret"
	for _, ch := range secret {
		m.Update(keyRune(ch))
	}
	// Secret must be masked in View().
	view := m.View().Content
	r.NotContains(view, secret)
	r.Contains(view, "••••")

	// Esc walks back cleanly all the way to stepProvider and cancels without creating config.toml.
	m.Update(keySpecial(tea.KeyEsc))
	r.Equal(stepKeyMode, m.step)
	m.Update(keySpecial(tea.KeyEsc))
	r.Equal(stepCustomModel, m.step)
	m.Update(keySpecial(tea.KeyEsc))
	r.Equal(stepCustomURL, m.step)
	m.Update(keySpecial(tea.KeyEsc))
	r.Equal(stepProvider, m.step)

	_, quitCmd := m.Update(keySpecial(tea.KeyEsc))
	r.NotNil(quitCmd)
	r.False(m.Result().Saved)
	_, statErr := os.Stat(cfgPath)
	r.ErrorIs(statErr, os.ErrNotExist)
}

func TestWizardProviderColumnAlignment(t *testing.T) {
	r := require.New(t)
	m := NewModel(filepath.Join(t.TempDir(), "config.toml"))

	urlCol := func(view, needle string) int {
		for _, line := range strings.Split(ansi.Strip(view), "\n") {
			if idx := strings.Index(line, needle); idx >= 0 {
				return len([]rune(line[:idx]))
			}
		}
		return -1
	}

	view0 := m.View().Content
	orCol0 := urlCol(view0, "https://openrouter.ai/api/v1")
	goCol0 := urlCol(view0, "https://opencode.ai/inference/go/openai/v1")
	r.Greater(orCol0, 0)
	r.Equal(orCol0, goCol0)

	// Move selection to OpenCode Go; column alignment must remain identical.
	m.Update(keySpecial(tea.KeyDown))
	view1 := m.View().Content
	orCol1 := urlCol(view1, "https://openrouter.ai/api/v1")
	goCol1 := urlCol(view1, "https://opencode.ai/inference/go/openai/v1")
	r.Equal(orCol0, orCol1)
	r.Equal(goCol0, goCol1)
}

func TestWizardDeepSeekStaticModels(t *testing.T) {
	r := require.New(t)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	m := NewModel(cfgPath)

	fetchCalled := false
	m.fetchModels = func(context.Context, string, string) ([]ModelInfo, error) {
		fetchCalled = true
		return nil, errors.New("should not fetch")
	}

	// DeepSeek is at index 3.
	for range 3 {
		m.Update(keySpecial(tea.KeyDown))
	}
	_, cmd := m.Update(keySpecial(tea.KeyEnter))
	r.Nil(cmd)
	r.False(fetchCalled)
	r.Equal(stepModel, m.step)
	r.False(m.modelsLoading)
	r.Contains(m.View().Content, "deepseek-flash")
	r.Contains(m.View().Content, "deepseek-4-pro")

	// Select deepseek-4-pro -> Key mode -> Env (DEEPSEEK_API_KEY) -> Save.
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepKeyMode, m.step)

	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepKeyValue, m.step)
	r.Equal("DEEPSEEK_API_KEY", m.keyField.String())

	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepReview, m.step)

	_, quitCmd := m.Update(keySpecial(tea.KeyEnter))
	r.NotNil(quitCmd)
	r.True(m.Result().Saved)

	cfg, err := config.Load(cfgPath)
	r.NoError(err)
	r.Equal("https://api.deepseek.com/v1", cfg.BaseURL)
	r.Equal("deepseek-4-pro", cfg.Model)
	r.Equal("DEEPSEEK_API_KEY", cfg.APIKey.Env)
}

func TestWizardCopilotAuthAndModelFetch(t *testing.T) {
	r := require.New(t)
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/login/device/code":
			_, _ = fmt.Fprint(w, `{"device_code":"dc-study","user_code":"TROY-2026","verification_uri":"https://github.com/login/device","expires_in":60,"interval":1}`)
		case "/login/oauth/access_token":
			_, _ = fmt.Fprint(w, `{"access_token":"gho_study_room"}`)
		case "/copilot_internal/v2/token":
			_, _ = fmt.Fprintf(w, `{"token":"tid=wizard_session","expires_at":%d,"endpoints":{"api":%q}}`, time.Now().Add(time.Hour).Unix(), srvURL)
		case "/models":
			r.Equal("Bearer tid=wizard_session", req.Header.Get("Authorization"))
			_, _ = fmt.Fprint(w, `{"data":[
				{"id":"claude-sonnet-4","name":"Claude Sonnet 4","model_picker_enabled":true,"capabilities":{"type":"chat"},"supported_endpoints":["/chat/completions"]},
				{"id":"gpt-5.3-codex","name":"GPT-5.3 Codex","model_picker_enabled":true,"capabilities":{"type":"chat"},"supported_endpoints":["/responses"]}
			]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	authPath := filepath.Join(tmp, "copilot_auth.json")
	store := copilotauth.NewStore(authPath).WithBaseURLs(srv.URL, srv.URL)

	m := NewModel(cfgPath)
	m.copilotStore = store

	// GitHub Copilot is at index 4.
	for range 4 {
		m.Update(keySpecial(tea.KeyDown))
	}
	_, checkCmd := m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepCopilotAuth, m.step)
	r.True(m.copilotChecking)
	r.NotNil(checkCmd)

	// Not signed in -> request device code.
	_, dcCmd := m.Update(checkCmd())
	r.True(m.copilotRequesting)
	r.NotNil(dcCmd)

	_, pollCmd := m.Update(dcCmd())
	r.True(m.copilotPolling)
	r.Contains(m.View().Content, "https://github.com/login/device")
	r.Contains(m.View().Content, "TROY-2026")
	r.NotNil(pollCmd)

	// Poll completes -> fetches Copilot models directly.
	_, fetchCmd := m.Update(pollCmd())
	r.Equal(stepModel, m.step)
	r.True(m.modelsLoading)
	r.Contains(m.View().Content, "GitHub Copilot")
	r.NotNil(fetchCmd)

	m.Update(fetchCmd())
	r.False(m.modelsLoading)
	r.Len(m.filteredModels, 2)
	r.Equal(copilotauth.EndpointResponses, store.PreferredEndpoint("gpt-5.3-codex"))

	// Select gpt-5.3-codex -> goes directly to Review (skips API key step).
	m.Update(keySpecial(tea.KeyDown))
	m.Update(keySpecial(tea.KeyEnter))
	r.Equal(stepReview, m.step)
	view := m.View().Content
	r.Contains(view, "GitHub Copilot")
	r.Contains(view, "gpt-5.3-codex")
	r.Contains(view, "GitHub OAuth")
	r.NotContains(view, "Base URL")

	// [t] tests Copilot connection cleanly.
	_, testCmd := m.Update(keyRune('t'))
	r.True(m.testingConn)
	r.NotNil(testCmd)
	m.Update(testCmd())
	r.False(m.testingConn)
	r.True(m.testDone)
	r.NoError(m.testErr)

	// Save writes provider = "copilot" without base_url or api_key.
	_, quitCmd := m.Update(keySpecial(tea.KeyEnter))
	r.NotNil(quitCmd)
	r.True(m.Result().Saved)

	cfg, err := config.Load(cfgPath)
	r.NoError(err)
	r.Equal("copilot", cfg.Provider)
	r.Empty(cfg.BaseURL)
	r.Equal("gpt-5.3-codex", cfg.Model)
	r.False(cfg.APIKey.IsSet())
}

func TestWizardCopilotAuthCancel(t *testing.T) {
	r := require.New(t)
	var canceled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/login/device/code":
			_, _ = fmt.Fprint(w, `{"device_code":"dc-cancel","user_code":"ABED-0000","verification_uri":"https://github.com/login/device","expires_in":60,"interval":1}`)
		case "/login/oauth/access_token":
			_, _ = fmt.Fprint(w, `{"error":"authorization_pending"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	store := copilotauth.NewStore(filepath.Join(tmp, "copilot_auth.json")).WithBaseURLs(srv.URL, srv.URL)
	m := NewModel(filepath.Join(tmp, "config.toml"))
	m.copilotStore = store

	for range 4 {
		m.Update(keySpecial(tea.KeyDown))
	}
	_, checkCmd := m.Update(keySpecial(tea.KeyEnter))
	_, dcCmd := m.Update(checkCmd())
	_, pollCmd := m.Update(dcCmd())
	r.Equal(stepCopilotAuth, m.step)
	r.NotNil(m.copilotCtx)

	done := make(chan tea.Msg, 1)
	go func() {
		done <- pollCmd()
		canceled.Store(true)
	}()

	// Pressing Esc cancels active polling context and returns to stepProvider.
	m.Update(keySpecial(tea.KeyEsc))
	r.Equal(stepProvider, m.step)

	select {
	case msg := <-done:
		authMsg, ok := msg.(copilotAuthDoneMsg)
		r.True(ok)
		r.Error(authMsg.err)
	case <-time.After(2 * time.Second):
		t.Fatal("polling goroutine did not exit after Esc cancellation")
	}
	r.Eventually(canceled.Load, time.Second, 10*time.Millisecond)
}
