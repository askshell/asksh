// Package config loads and resolves asksh configuration from TOML and environment variables.
package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/rselbach/asksh/internal/paths"
)

const (
	defaultSessionContinue = "1h"

	// AutoApproveRiskNone disables LLM-risk auto-approval so only explicit rules and safe read-only defaults apply.
	AutoApproveRiskNone = "none"
	// AutoApproveRiskLow auto-approves unconfigured local shell calls rated low risk by both the model and AST preflight.
	AutoApproveRiskLow = "low"
)

// CommandSpec describes a subprocess command that outputs a secret on stdout.
type CommandSpec struct {
	Run  string   `toml:"run"`
	Args []string `toml:"args"`
}

// SecretSource represents an API key sourced from a literal string, an environment variable, or a command.
type SecretSource struct {
	Literal string
	Env     string
	Cmd     *CommandSpec
}

// UnmarshalTOML decodes a string literal, { env = "VAR" }, or { cmd = { run = "...", args = [...] } }.
func (s *SecretSource) UnmarshalTOML(v any) error {
	switch val := v.(type) {
	case string:
		s.Literal = val
		s.Env = ""
		s.Cmd = nil
		return nil
	case map[string]any:
		if envName, ok := val["env"].(string); ok && envName != "" {
			s.Env = envName
			s.Literal = ""
			s.Cmd = nil
			return nil
		}
		if rawCmd, ok := val["cmd"].(map[string]any); ok {
			run, _ := rawCmd["run"].(string)
			if run == "" {
				return errors.New("api_key cmd requires non-empty 'run'")
			}
			var args []string
			if rawArgs, ok := rawCmd["args"].([]any); ok {
				for _, a := range rawArgs {
					str, ok := a.(string)
					if !ok {
						return errors.New("api_key cmd args must be strings")
					}
					args = append(args, str)
				}
			}
			s.Cmd = &CommandSpec{Run: run, Args: args}
			s.Literal = ""
			s.Env = ""
			return nil
		}
		return errors.New("api_key table must specify 'env' or 'cmd'")
	default:
		return fmt.Errorf("invalid api_key type %T", v)
	}
}

// IsSet reports whether any secret source is configured.
func (s SecretSource) IsSet() bool {
	return s.Literal != "" || s.Env != "" || s.Cmd != nil
}

// Resolve retrieves the secret string, executing a command with a 10s timeout if configured.
func (s SecretSource) Resolve(ctx context.Context) (string, error) {
	if s.Literal != "" {
		return s.Literal, nil
	}
	if s.Env != "" {
		return strings.TrimSpace(os.Getenv(s.Env)), nil
	}
	if s.Cmd != nil {
		cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cmdCtx, s.Cmd.Run, s.Cmd.Args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			errMsg := strings.TrimSpace(stderr.String())
			if errMsg != "" {
				return "", fmt.Errorf("running api_key command %q: %w (%s)", s.Cmd.Run, err, errMsg)
			}
			return "", fmt.Errorf("running api_key command %q: %w", s.Cmd.Run, err)
		}
		return strings.TrimRight(stdout.String(), "\r\n"), nil
	}
	return "", nil
}

// ModelEntry defines a named model profile in [[models]].
type ModelEntry struct {
	Alias       string            `toml:"alias"`
	Name        string            `toml:"name"`
	Description string            `toml:"description"`
	Model       string            `toml:"model"`
	Provider    string            `toml:"provider"`
	Tier        string            `toml:"tier"`
	BaseURL     string            `toml:"base_url"`
	APIKey      *SecretSource     `toml:"api_key"`
	Headers     map[string]string `toml:"headers"`
	Body        map[string]any    `toml:"body"`
}

// RoutingConfig configures opt-in fast/strong model tier routing.
type RoutingConfig struct {
	Enabled     bool   `toml:"enabled"`
	FastModel   string `toml:"fast_model"`
	StrongModel string `toml:"strong_model"`
}

// MCPServerConfig describes an external MCP server entry in [[mcp_servers]].
type MCPServerConfig struct {
	Name      string            `toml:"name"`
	Transport string            `toml:"transport"`
	Command   string            `toml:"command"`
	Args      []string          `toml:"args"`
	Env       map[string]string `toml:"env"`
	URL       string            `toml:"url"`
	Headers   map[string]string `toml:"headers"`
}

// Capabilities controls which client-side tools are offered to the LLM.
type Capabilities struct {
	EnableHistorySearch    *bool `toml:"enable_history_search"`
	EnableFileTools        *bool `toml:"enable_file_tools"`
	EnableCommandExecution *bool `toml:"enable_command_execution"`
}

// HistorySearch reports whether shell_history is enabled (defaults to true).
func (c Capabilities) HistorySearch() bool {
	if c.EnableHistorySearch == nil {
		return true
	}
	return *c.EnableHistorySearch
}

// FileTools reports whether read_file, edit_file, and write_file are enabled (defaults to true).
func (c Capabilities) FileTools() bool {
	if c.EnableFileTools == nil {
		return true
	}
	return *c.EnableFileTools
}

// CommandExecution reports whether execute_shell_command is enabled (defaults to true).
func (c Capabilities) CommandExecution() bool {
	if c.EnableCommandExecution == nil {
		return true
	}
	return *c.EnableCommandExecution
}

// Opening controls what initial context is included in the system prompt.
type Opening struct {
	SendCWD         *bool `toml:"send_cwd"`
	SendLastCommand *bool `toml:"send_last_command"`
}

// ShouldSendCWD reports whether CWD is sent in the system prompt (defaults to true).
func (o Opening) ShouldSendCWD() bool {
	if o.SendCWD == nil {
		return true
	}
	return *o.SendCWD
}

// ShouldSendLastCommand reports whether the last shell command is sent (defaults to false).
func (o Opening) ShouldSendLastCommand() bool {
	if o.SendLastCommand == nil {
		return false
	}
	return *o.SendLastCommand
}

// Config holds the full asksh configuration.
type Config struct {
	BaseURL         string            `toml:"base_url"`
	APIKey          SecretSource      `toml:"api_key"`
	Model           string            `toml:"model"`
	Provider        string            `toml:"provider"`
	Tier            string            `toml:"tier"`
	Headers         map[string]string `toml:"headers"`
	Body            map[string]any    `toml:"body"`
	SessionContinue string            `toml:"session_continue"`
	Yolo            bool              `toml:"yolo"`
	AutoApproveRisk string            `toml:"auto_approve_risk"`
	HistoryFile     string            `toml:"history_file"`
	Capabilities    Capabilities      `toml:"capabilities"`
	Opening         Opening           `toml:"opening"`
	Routing         RoutingConfig     `toml:"routing"`
	Models          []ModelEntry      `toml:"models"`
	MCPServers      []MCPServerConfig `toml:"mcp_servers"`
}

// ResolvedEndpoint contains the effective endpoint settings for a chat request.
type ResolvedEndpoint struct {
	Alias    string
	Model    string
	Provider string
	Tier     string
	BaseURL  string
	APIKey   SecretSource
	Headers  map[string]string
	Body     map[string]any
}

// Load reads configuration from path (if it exists) and applies ASKSH_* environment overrides.
func Load(path string) (*Config, error) {
	cfg := &Config{
		SessionContinue: defaultSessionContinue,
	}

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("reading config %s: %w", path, err)
			}
		} else {
			if err := toml.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("parsing config %s: %w", path, err)
			}
		}
	}

	if cfg.SessionContinue == "" {
		cfg.SessionContinue = defaultSessionContinue
	}

	applyEnvOverrides(cfg)
	if raw := strings.ToLower(strings.TrimSpace(cfg.AutoApproveRisk)); raw != "" {
		switch raw {
		case AutoApproveRiskNone, AutoApproveRiskLow:
			cfg.AutoApproveRisk = raw
		default:
			return nil, fmt.Errorf("invalid auto_approve_risk %q: must be %q or %q", cfg.AutoApproveRisk, AutoApproveRiskNone, AutoApproveRiskLow)
		}
	}
	return cfg, nil
}

// EffectiveAutoApproveRisk returns the configured LLM risk auto-approve threshold ("low" by default, "none" to disable).
func (c *Config) EffectiveAutoApproveRisk() string {
	if c == nil {
		return AutoApproveRiskLow
	}
	switch strings.ToLower(strings.TrimSpace(c.AutoApproveRisk)) {
	case "", AutoApproveRiskLow:
		return AutoApproveRiskLow
	default:
		return AutoApproveRiskNone
	}
}

func applyEnvOverrides(cfg *Config) {
	if v := os.Getenv("ASKSH_BASE_URL"); v != "" {
		cfg.BaseURL = v
	}
	if v := os.Getenv("ASKSH_API_KEY"); v != "" {
		cfg.APIKey = SecretSource{Literal: v}
	}
	if v := os.Getenv("ASKSH_MODEL"); v != "" {
		cfg.Model = v
	}
	if v, ok := parseEnvBool("ASKSH_YOLO"); ok {
		cfg.Yolo = v
	}
	if v := os.Getenv("ASKSH_AUTO_APPROVE_RISK"); v != "" {
		cfg.AutoApproveRisk = v
	}
	if v := os.Getenv("ASKSH_SESSION_CONTINUE"); v != "" {
		cfg.SessionContinue = v
	}
	if v := os.Getenv("ASKSH_HISTORY_FILE"); v != "" {
		cfg.HistoryFile = v
	}
	if v, ok := parseEnvBool("ASKSH_ENABLE_HISTORY_SEARCH"); ok {
		cfg.Capabilities.EnableHistorySearch = &v
	}
	if v, ok := parseEnvBool("ASKSH_ENABLE_FILE_TOOLS"); ok {
		cfg.Capabilities.EnableFileTools = &v
	}
	if v, ok := parseEnvBool("ASKSH_ENABLE_COMMAND_EXECUTION"); ok {
		cfg.Capabilities.EnableCommandExecution = &v
	}
	if v, ok := parseEnvBool("ASKSH_SEND_CWD"); ok {
		cfg.Opening.SendCWD = &v
	}
	if v, ok := parseEnvBool("ASKSH_SEND_LAST_COMMAND"); ok {
		cfg.Opening.SendLastCommand = &v
	}
}

func parseEnvBool(name string) (bool, bool) {
	raw, exists := os.LookupEnv(name)
	if !exists || strings.TrimSpace(raw) == "" {
		return false, false
	}
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, false
	}
	return b, true
}

// SessionContinueWindow parses SessionContinue into a duration.
// "0" (or <= 0) returns 0, disabling session resumption.
// Bare numbers are interpreted as minutes (e.g., "60" -> 1h).
func (c *Config) SessionContinueWindow() (time.Duration, error) {
	raw := strings.TrimSpace(c.SessionContinue)
	if raw == "" {
		return time.Hour, nil
	}
	if raw == "0" {
		return 0, nil
	}
	if mins, err := strconv.ParseFloat(raw, 64); err == nil {
		if mins <= 0 {
			return 0, nil
		}
		return time.Duration(mins * float64(time.Minute)), nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid session_continue duration %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, nil
	}
	return d, nil
}

// ResolveModel merges top-level configuration with any matching [[models]] entry.
// Matching checks Alias first, then Model.
func (c *Config) ResolveModel(aliasOrID string) ResolvedEndpoint {
	target := strings.TrimSpace(aliasOrID)
	if target == "" {
		target = strings.TrimSpace(c.Model)
	}

	res := ResolvedEndpoint{
		Model:    target,
		Provider: strings.TrimSpace(c.Provider),
		Tier:     strings.TrimSpace(c.Tier),
		BaseURL:  strings.TrimSpace(c.BaseURL),
		APIKey:   c.APIKey,
		Headers:  maps.Clone(c.Headers),
		Body:     maps.Clone(c.Body),
	}

	var matched *ModelEntry
	for i := range c.Models {
		if c.Models[i].Alias != "" && c.Models[i].Alias == target {
			matched = &c.Models[i]
			break
		}
	}
	if matched == nil && target != "" {
		for i := range c.Models {
			if c.Models[i].Model == target {
				matched = &c.Models[i]
				break
			}
		}
	}
	if matched == nil {
		return res
	}

	if matched.Alias != "" {
		res.Alias = matched.Alias
	}
	if matched.Model != "" {
		res.Model = matched.Model
	}
	if matched.Provider != "" {
		res.Provider = strings.TrimSpace(matched.Provider)
	}
	if matched.Tier != "" {
		res.Tier = strings.TrimSpace(matched.Tier)
	}
	if matched.BaseURL != "" {
		res.BaseURL = strings.TrimSpace(matched.BaseURL)
	}
	if matched.APIKey != nil && matched.APIKey.IsSet() {
		res.APIKey = *matched.APIKey
	}
	if len(matched.Headers) > 0 {
		if res.Headers == nil {
			res.Headers = make(map[string]string, len(matched.Headers))
		}
		maps.Copy(res.Headers, matched.Headers)
	}
	if len(matched.Body) > 0 {
		if res.Body == nil {
			res.Body = make(map[string]any, len(matched.Body))
		}
		maps.Copy(res.Body, matched.Body)
	}
	return res
}

// EffectiveHistoryFile returns the expanded configured history file path, if any.
func (c *Config) EffectiveHistoryFile() string {
	return paths.ExpandPath(strings.TrimSpace(c.HistoryFile))
}

// SaveModel updates or inserts top-level `model = "..."` in config.toml while preserving comments.
func SaveModel(path, model string) error {
	if path == "" {
		return errors.New("config path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	quoted := strconv.Quote(model)
	newLine := "model = " + quoted

	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		return writeFileAtomic(path, []byte(newLine+"\n"))
	}

	lines := strings.Split(string(data), "\n")
	inTopLevel := true
	replaced := false
	firstSectionIdx := -1

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, "#") {
			if firstSectionIdx == -1 {
				firstSectionIdx = i
			}
			inTopLevel = false
			continue
		}
		if !inTopLevel || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if isModelKeyLine(trimmed) {
			lines[i] = newLine
			replaced = true
			break
		}
	}

	if !replaced {
		if firstSectionIdx >= 0 {
			updated := make([]string, 0, len(lines)+2)
			updated = append(updated, lines[:firstSectionIdx]...)
			updated = append(updated, newLine, "")
			updated = append(updated, lines[firstSectionIdx:]...)
			lines = updated
		} else {
			if len(lines) > 0 && lines[len(lines)-1] == "" {
				lines[len(lines)-1] = newLine
				lines = append(lines, "")
			} else {
				lines = append(lines, newLine)
			}
		}
	}

	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return writeFileAtomic(path, []byte(out))
}

func isModelKeyLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "model") {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "model"))
	return strings.HasPrefix(rest, "=")
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
