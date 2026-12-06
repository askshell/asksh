package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadDefaultsWhenMissing(t *testing.T) {
	r := require.New(t)
	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.toml"))
	r.NoError(err)
	r.Equal("1h", cfg.SessionContinue)
	r.True(cfg.Capabilities.HistorySearch())
	r.True(cfg.Capabilities.FileTools())
	r.True(cfg.Capabilities.CommandExecution())
	r.True(cfg.Opening.ShouldSendCWD())
	r.False(cfg.Opening.ShouldSendLastCommand())
	r.Equal(AutoApproveRiskLow, cfg.EffectiveAutoApproveRisk())
}

func TestSecretSourceResolve(t *testing.T) {
	t.Setenv("GREENDALE_API_KEY", "troy-and-abed-secret")

	tests := map[string]struct {
		toml string
		want string
	}{
		"literal": {
			toml: `api_key = "literal-key"`,
			want: "literal-key",
		},
		"env": {
			toml: `api_key = { env = "GREENDALE_API_KEY" }`,
			want: "troy-and-abed-secret",
		},
		"cmd": {
			toml: `api_key = { cmd = { run = "printf", args = ["dean-pelton-key\n"] } }`,
			want: "dean-pelton-key",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			p := filepath.Join(t.TempDir(), "config.toml")
			r.NoError(os.WriteFile(p, []byte(tc.toml), 0o600))

			cfg, err := Load(p)
			r.NoError(err)

			got, err := cfg.APIKey.Resolve(context.Background())
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

func TestEnvOverrides(t *testing.T) {
	r := require.New(t)
	p := filepath.Join(t.TempDir(), "config.toml")
	r.NoError(os.WriteFile(p, []byte(`
base_url = "https://example.invalid/v1"
model = "old-model"
yolo = false
`), 0o600))

	t.Setenv("ASKSH_BASE_URL", "https://openrouter.ai/api/v1")
	t.Setenv("ASKSH_API_KEY", "env-override-key")
	t.Setenv("ASKSH_MODEL", "deepseek-chat")
	t.Setenv("ASKSH_YOLO", "true")
	t.Setenv("ASKSH_ENABLE_FILE_TOOLS", "false")
	t.Setenv("ASKSH_SEND_LAST_COMMAND", "true")

	cfg, err := Load(p)
	r.NoError(err)
	r.Equal("https://openrouter.ai/api/v1", cfg.BaseURL)
	r.Equal("deepseek-chat", cfg.Model)
	r.True(cfg.Yolo)
	r.False(cfg.Capabilities.FileTools())
	r.True(cfg.Opening.ShouldSendLastCommand())

	key, err := cfg.APIKey.Resolve(context.Background())
	r.NoError(err)
	r.Equal("env-override-key", key)
}

func TestResolveModelOverrides(t *testing.T) {
	r := require.New(t)
	p := filepath.Join(t.TempDir(), "config.toml")
	r.NoError(os.WriteFile(p, []byte(`
base_url = "https://openrouter.ai/api/v1"
api_key = "or-key"
model = "fast"

[headers]
X-App = "asksh"

[body]
temperature = 0.3

[[models]]
alias = "fast"
model = "anthropic/claude-haiku"

[[models]]
alias = "ds"
model = "deepseek-chat"
base_url = "https://api.deepseek.com/v1"
api_key = "ds-key"

[models.headers]
X-Custom = "greendale"
`), 0o600))

	cfg, err := Load(p)
	r.NoError(err)

	ep1 := cfg.ResolveModel("")
	r.Equal("fast", ep1.Alias)
	r.Equal("anthropic/claude-haiku", ep1.Model)
	r.Equal("https://openrouter.ai/api/v1", ep1.BaseURL)
	r.Equal("or-key", ep1.APIKey.Literal)
	r.Equal("asksh", ep1.Headers["X-App"])

	ep2 := cfg.ResolveModel("ds")
	r.Equal("deepseek-chat", ep2.Model)
	r.Equal("https://api.deepseek.com/v1", ep2.BaseURL)
	r.Equal("ds-key", ep2.APIKey.Literal)
	r.Equal("asksh", ep2.Headers["X-App"])
	r.Equal("greendale", ep2.Headers["X-Custom"])
}

func TestSessionContinueWindow(t *testing.T) {
	tests := map[string]struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		"default":   {raw: "", want: time.Hour},
		"zero":      {raw: "0", want: 0},
		"minutes":   {raw: "15", want: 15 * time.Minute},
		"duration":  {raw: "2h30m", want: 150 * time.Minute},
		"bad_value": {raw: "abc", wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			cfg := &Config{SessionContinue: tc.raw}
			got, err := cfg.SessionContinueWindow()
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

func TestSaveModel(t *testing.T) {
	tests := map[string]struct {
		initial string
		model   string
		wantSub []string
	}{
		"new_file": {
			initial: "",
			model:   "deepseek-chat",
			wantSub: []string{`model = "deepseek-chat"`},
		},
		"replace_existing": {
			initial: "# comment\nbase_url = \"https://api.openai.com/v1\"\nmodel = \"old\"\n",
			model:   "gpt-4o",
			wantSub: []string{"# comment", `model = "gpt-4o"`},
		},
		"insert_before_section": {
			initial: "base_url = \"https://api.openai.com/v1\"\n\n[capabilities]\nenable_file_tools = true\n",
			model:   "sonnet",
			wantSub: []string{`model = "sonnet"`, "[capabilities]"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			p := filepath.Join(t.TempDir(), "sub", "config.toml")
			if tc.initial != "" {
				r.NoError(os.MkdirAll(filepath.Dir(p), 0o755))
				r.NoError(os.WriteFile(p, []byte(tc.initial), 0o600))
			}

			r.NoError(SaveModel(p, tc.model))

			got, err := os.ReadFile(p)
			r.NoError(err)
			for _, sub := range tc.wantSub {
				r.Contains(string(got), sub)
			}

			cfg, err := Load(p)
			r.NoError(err)
			r.Equal(tc.model, cfg.Model)
		})
	}
}

func TestRoutingMCPServersAndProviderTierPropagation(t *testing.T) {
	r := require.New(t)
	p := filepath.Join(t.TempDir(), "config.toml")
	r.NoError(os.WriteFile(p, []byte(`
base_url = "https://api.openai.com/v1"
api_key = "top-key"
model = "fast-haiku"
provider = "openai"
tier = "fast"

[routing]
enabled = true
fast_model = "fast-haiku"
strong_model = "strong-sonnet"

[[models]]
alias = "fast-haiku"
model = "claude-3-5-haiku-latest"
provider = "anthropic"
tier = "fast"
base_url = "https://api.anthropic.com/v1"

[[models]]
alias = "strong-sonnet"
model = "gemini-2.5-pro"
provider = "gemini"
tier = "strong"
base_url = "https://generativelanguage.googleapis.com/v1beta"

[[mcp_servers]]
name = "greendale"
transport = "stdio"
command = "study-room-mcp"
args = ["--room", "f"]
[mcp_servers.env]
DEAN_KEY = "pelton"

[[mcp_servers]]
name = "cafeteria"
transport = "http"
url = "http://localhost:8080/mcp"
[mcp_servers.headers]
Authorization = "Bearer taco-tuesday"
`), 0o600))

	cfg, err := Load(p)
	r.NoError(err)

	r.True(cfg.Routing.Enabled)
	r.Equal("fast-haiku", cfg.Routing.FastModel)
	r.Equal("strong-sonnet", cfg.Routing.StrongModel)

	epFast := cfg.ResolveModel("")
	r.Equal("anthropic", epFast.Provider)
	r.Equal("fast", epFast.Tier)
	r.Equal("claude-3-5-haiku-latest", epFast.Model)

	epStrong := cfg.ResolveModel("strong-sonnet")
	r.Equal("gemini", epStrong.Provider)
	r.Equal("strong", epStrong.Tier)
	r.Equal("gemini-2.5-pro", epStrong.Model)

	epUnknown := cfg.ResolveModel("unlisted-model")
	r.Equal("openai", epUnknown.Provider)
	r.Equal("fast", epUnknown.Tier)

	r.Len(cfg.MCPServers, 2)
	r.Equal("greendale", cfg.MCPServers[0].Name)
	r.Equal("stdio", cfg.MCPServers[0].Transport)
	r.Equal("study-room-mcp", cfg.MCPServers[0].Command)
	r.Equal([]string{"--room", "f"}, cfg.MCPServers[0].Args)
	r.Equal("pelton", cfg.MCPServers[0].Env["DEAN_KEY"])
	r.Equal("cafeteria", cfg.MCPServers[1].Name)
	r.Equal("http", cfg.MCPServers[1].Transport)
	r.Equal("http://localhost:8080/mcp", cfg.MCPServers[1].URL)
	r.Equal("Bearer taco-tuesday", cfg.MCPServers[1].Headers["Authorization"])
}

func TestAutoApproveRiskConfigAndEnv(t *testing.T) {
	tests := map[string]struct {
		toml    string
		env     string
		want    string
		wantErr bool
	}{
		"default low when unset": {
			toml: "",
			want: AutoApproveRiskLow,
		},
		"explicit none": {
			toml: `auto_approve_risk = "none"`,
			want: AutoApproveRiskNone,
		},
		"explicit low uppercase normalized": {
			toml: `auto_approve_risk = "LOW"`,
			want: AutoApproveRiskLow,
		},
		"env override none": {
			toml: `auto_approve_risk = "low"`,
			env:  "none",
			want: AutoApproveRiskNone,
		},
		"invalid value fails load": {
			toml:    `auto_approve_risk = "medium"`,
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			if tc.env != "" {
				t.Setenv("ASKSH_AUTO_APPROVE_RISK", tc.env)
			}
			p := filepath.Join(t.TempDir(), "config.toml")
			r.NoError(os.WriteFile(p, []byte(tc.toml), 0o600))

			cfg, err := Load(p)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, cfg.EffectiveAutoApproveRisk())
		})
	}
}
