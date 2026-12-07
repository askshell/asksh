// Package llm implements an OpenAI-compatible Chat Completions SSE streaming client.
package llm

import (
	"fmt"
	"strings"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/skills"
)

// Message represents a chat message in OpenAI Chat Completions format.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall represents a model-requested function invocation.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction carries the function name and JSON-encoded arguments.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolDefinition describes a tool offered to the LLM.
type ToolDefinition struct {
	Type     string         `json:"type"`
	Function FunctionSchema `json:"function"`
}

// FunctionSchema defines an OpenAI function tool schema.
type FunctionSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Usage tracks token consumption and best-effort estimated cost for an LLM response.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	EstimatedCostUSD float64
}

// Provider identifies an upstream LLM API protocol.
type Provider string

const (
	ProviderOpenAI          Provider = "openai"
	ProviderOpenAIResponses Provider = "openai-responses"
	ProviderAnthropic       Provider = "anthropic"
	ProviderGemini          Provider = "gemini"
	ProviderCopilot         Provider = "copilot"
)

// ParseProvider normalizes a provider string into a known Provider, defaulting to ProviderOpenAI when empty.
func ParseProvider(s string) (Provider, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(ProviderOpenAI), "openai-compatible":
		return ProviderOpenAI, nil
	case string(ProviderOpenAIResponses), "responses":
		return ProviderOpenAIResponses, nil
	case string(ProviderAnthropic), "claude":
		return ProviderAnthropic, nil
	case string(ProviderGemini), "google":
		return ProviderGemini, nil
	case string(ProviderCopilot), "github-copilot", "github_copilot":
		return ProviderCopilot, nil
	default:
		return "", fmt.Errorf("unknown provider %q", s)
	}
}

// InferProvider guesses the Provider from model name and base URL when no explicit provider is configured.
func InferProvider(model, baseURL string) Provider {
	lowerURL := strings.ToLower(strings.TrimSpace(baseURL))
	switch {
	case strings.Contains(lowerURL, "anthropic.com"):
		return ProviderAnthropic
	case strings.Contains(lowerURL, "generativelanguage.googleapis.com"):
		return ProviderGemini
	case strings.Contains(lowerURL, "githubcopilot.com"):
		return ProviderCopilot
	}

	lowerModel := strings.ToLower(strings.TrimSpace(model))
	lowerModel = strings.TrimPrefix(lowerModel, "models/")
	if _, after, ok := strings.Cut(lowerModel, "/"); ok {
		// Preserve explicit OpenRouter-style vendor routing as OpenAI-compatible unless baseURL says otherwise.
		if strings.HasPrefix(lowerModel, "anthropic/") || strings.HasPrefix(lowerModel, "google/") {
			return ProviderOpenAI
		}
		lowerModel = after
	}

	switch {
	case strings.HasPrefix(lowerModel, "claude-"):
		return ProviderAnthropic
	case strings.HasPrefix(lowerModel, "gemini-"):
		return ProviderGemini
	default:
		return ProviderOpenAI
	}
}

// Tier identifies a model capability and latency tier for heuristic routing.
type Tier string

const (
	TierFast   Tier = "fast"
	TierStrong Tier = "strong"
)

// ChatRequest is the input to Client.StreamChat.
type ChatRequest struct {
	Messages  []Message
	Tools     []ToolDefinition
	SessionID string
}

// StreamEventKind identifies a streamed event from the LLM.
type StreamEventKind int

const (
	EventTextDelta StreamEventKind = iota
	EventToolCallsReady
	EventDone
	EventError
	EventUsage
)

// StreamEvent is emitted as SSE chunks arrive from the LLM endpoint.
type StreamEvent struct {
	Kind      StreamEventKind
	Text      string
	ToolCalls []ToolCall
	Usage     *Usage
	Err       error
}

// SystemContext holds host and environment metadata used to build the system prompt.
type SystemContext struct {
	Date           string
	OS             string
	Shell          string
	CWD            string
	LastCommand    string
	RecentCommands string
	LastFailure    string
	AmbientContext string
	Memory         string
	CurrentBuffer  string
	Target         string
	Skills         []skills.SkillSummary
	SkillsOverflow []string
}

// BuildSystemPrompt builds the system prompt for command generation and local tool assistance.
func BuildSystemPrompt(ctx SystemContext) string {
	var b strings.Builder
	b.WriteString("You are asksh, a concise terminal-first shell assistant.\n")
	b.WriteString("Your primary job is to design accurate shell commands for the user's OS and shell.\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- When recommending a shell command to run, ALWAYS call the `suggest_command` tool instead of only putting the command in markdown.\n")
	b.WriteString("- Keep explanatory text brief (1-3 sentences).\n")
	b.WriteString("- Assess `danger` accurately on `suggest_command` and `execute_shell_command`: `low` ONLY for read-only/non-mutating inspection commands, `medium` for mutating/overwriting/state-changing/network-sending commands, `high` for destructive/irreversible/privileged commands (e.g., `rm -rf`, `git reset --hard`, `dd`, `DROP TABLE`). Include `danger_notes` for medium/high.\n")
	b.WriteString("- Use local inspection tools (shell_history, read_file, edit_file, write_file, execute_shell_command, load_skill) only when needed to inspect files, check prior commands, or verify context.\n")

	b.WriteString("\nEnvironment:\n")
	if ctx.Date != "" {
		fmt.Fprintf(&b, "- Date: %s\n", ctx.Date)
	}
	if ctx.OS != "" {
		fmt.Fprintf(&b, "- OS: %s\n", ctx.OS)
	}
	if ctx.Shell != "" {
		fmt.Fprintf(&b, "- Shell: %s\n", ctx.Shell)
	}
	if ctx.CWD != "" {
		fmt.Fprintf(&b, "- Working directory: %s\n", ctx.CWD)
	}
	if ctx.Target != "" && ctx.Target != "local" {
		fmt.Fprintf(&b, "- Target: %s\n", ctx.Target)
	}
	if ctx.LastCommand != "" {
		fmt.Fprintf(&b, "- Last command: %s\n", ctx.LastCommand)
	}
	if ctx.RecentCommands != "" {
		fmt.Fprintf(&b, "\nRecent commands:\n%s\n", strings.TrimRight(ctx.RecentCommands, "\r\n"))
	}
	if ctx.LastFailure != "" {
		fmt.Fprintf(&b, "\nLast failure:\n%s\n", strings.TrimRight(ctx.LastFailure, "\r\n"))
	}
	if ctx.AmbientContext != "" {
		fmt.Fprintf(&b, "\nAmbient context:\n%s\n", strings.TrimRight(ctx.AmbientContext, "\r\n"))
	}
	if trimmedMem := strings.TrimSpace(ctx.Memory); trimmedMem != "" {
		if strings.HasPrefix(trimmedMem, "Procedural memory:") {
			fmt.Fprintf(&b, "\n%s\n", strings.TrimRight(ctx.Memory, "\r\n"))
		} else {
			fmt.Fprintf(&b, "\nProcedural memory:\n%s\n", strings.TrimRight(ctx.Memory, "\r\n"))
		}
	}
	if ctx.CurrentBuffer != "" {
		b.WriteString("\nMid-buffer mode:\n")
		fmt.Fprintf(&b, "- Current shell buffer: %s\n", ctx.CurrentBuffer)
		b.WriteString("- Complete or refine this partial command rather than starting from scratch unless asked.\n")
	}

	if len(ctx.Skills) > 0 {
		b.WriteString("\nAvailable skills (call `load_skill` if relevant):\n")
		for _, s := range ctx.Skills {
			fmt.Fprintf(&b, "- %s: %s\n", s.Name, s.Description)
		}
		if len(ctx.SkillsOverflow) > 0 {
			fmt.Fprintf(&b, "- (Additional skills omitted due to budget: %s)\n", strings.Join(ctx.SkillsOverflow, ", "))
		}
	}

	return b.String()
}

// ToolDefinitions returns the OpenAI tool schemas enabled by caps, history, and skills availability.
func ToolDefinitions(caps config.Capabilities, hasHistory, hasSkills bool) []ToolDefinition {
	tools := []ToolDefinition{
		{
			Type: "function",
			Function: FunctionSchema{
				Name:        "suggest_command",
				Description: "Suggest a shell command for the user to execute or insert onto their prompt.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{
							"type":        "string",
							"description": "The exact shell command to suggest.",
						},
						"description": map[string]any{
							"type":        "string",
							"description": "Short description of what the command does.",
						},
						"danger": map[string]any{
							"type":        "string",
							"enum":        []string{"low", "medium", "high"},
							"description": "Risk level of running the command.",
						},
						"danger_notes": map[string]any{
							"type":        "string",
							"description": "Explanation of risks when danger is medium or high.",
						},
						"confidence": map[string]any{
							"type":        "string",
							"enum":        []string{"low", "medium", "high"},
							"description": "Confidence that this command solves the user's request.",
						},
						"confidence_notes": map[string]any{
							"type":        "string",
							"description": "Caveats or assumptions when confidence is low or medium.",
						},
					},
					"required": []string{"command", "danger", "confidence"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionSchema{
				Name:        "propose_plan",
				Description: "Propose an interactive multi-step executable shell plan for the user to review and run step by step.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"goal": map[string]any{
							"type":        "string",
							"description": "Concise summary of the goal achieved by this plan.",
						},
						"steps": map[string]any{
							"type":        "array",
							"description": "Ordered list of shell steps in the plan.",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"id": map[string]any{
										"type":        "string",
										"description": "Short step identifier (e.g. step-1).",
									},
									"title": map[string]any{
										"type":        "string",
										"description": "Short step title.",
									},
									"command": map[string]any{
										"type":        "string",
										"description": "Shell command to execute for this step.",
									},
									"description": map[string]any{
										"type":        "string",
										"description": "Brief explanation of what this step does.",
									},
									"verify_command": map[string]any{
										"type":        "string",
										"description": "Optional verification command run after this step.",
									},
									"rollback_command": map[string]any{
										"type":        "string",
										"description": "Optional rollback command if this step fails.",
									},
								},
								"required": []string{"command"},
							},
						},
					},
					"required": []string{"goal", "steps"},
				},
			},
		},
	}

	if hasHistory && caps.HistorySearch() {
		tools = append(tools, ToolDefinition{
			Type: "function",
			Function: FunctionSchema{
				Name:        "shell_history",
				Description: "Search the user's native shell command history (newest first, smart-case substring then fuzzy).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{
							"type":        "string",
							"description": "Search terms (space-separated). Empty string returns most recent commands.",
						},
						"limit": map[string]any{
							"type":        "integer",
							"description": "Maximum number of results to return (1-50, default 10).",
						},
					},
					"required": []string{"query"},
				},
			},
		})
	}

	if caps.FileTools() {
		tools = append(tools,
			ToolDefinition{
				Type: "function",
				Function: FunctionSchema{
					Name:        "read_file",
					Description: "Read a file slice (with line numbers) or list a directory.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"file_path": map[string]any{"type": "string", "description": "Path to file or directory."},
							"offset":    map[string]any{"type": "integer", "description": "0-based line offset (default 0)."},
							"limit":     map[string]any{"type": "integer", "description": "Max lines to read (default 100, max 1000)."},
						},
						"required": []string{"file_path"},
					},
				},
			},
			ToolDefinition{
				Type: "function",
				Function: FunctionSchema{
					Name:        "edit_file",
					Description: "Replace exact text in an existing file that has already been read.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"file_path":   map[string]any{"type": "string", "description": "Path to file to edit."},
							"old_string":  map[string]any{"type": "string", "description": "Exact existing text to replace."},
							"new_string":  map[string]any{"type": "string", "description": "Replacement text."},
							"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences (default false)."},
						},
						"required": []string{"file_path", "old_string", "new_string"},
					},
				},
			},
			ToolDefinition{
				Type: "function",
				Function: FunctionSchema{
					Name:        "write_file",
					Description: "Create a new file or overwrite an existing file (requires overwrite=true and prior read).",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"file_path": map[string]any{"type": "string", "description": "Path to file to write."},
							"content":   map[string]any{"type": "string", "description": "Full file content."},
							"overwrite": map[string]any{"type": "boolean", "description": "Allow overwriting an existing file."},
						},
						"required": []string{"file_path", "content"},
					},
				},
			},
		)
	}

	if caps.CommandExecution() {
		tools = append(tools, ToolDefinition{
			Type: "function",
			Function: FunctionSchema{
				Name:        "execute_shell_command",
				Description: "Execute a shell command locally and capture stdout, stderr, and exit code.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command":     map[string]any{"type": "string", "description": "Shell command to execute."},
						"dir":         map[string]any{"type": "string", "description": "Optional working directory."},
						"shell":       map[string]any{"type": "string", "description": "Shell executable (default sh/user shell)."},
						"timeout":     map[string]any{"type": "integer", "description": "Timeout in seconds (1-600, default 30)."},
						"description": map[string]any{"type": "string", "description": "Short explanation of why the command is run."},
						"danger": map[string]any{
							"type":        "string",
							"enum":        []string{"low", "medium", "high"},
							"description": "Risk level of executing the command: 'low' for read-only/non-mutating inspection, 'medium' for local mutations/writes/network requests, 'high' for destructive/irreversible/privileged actions.",
						},
						"danger_notes": map[string]any{
							"type":        "string",
							"description": "Brief explanation of risks when danger is medium or high.",
						},
					},
					"required": []string{"command", "danger"},
				},
			},
		})
	}

	if hasSkills {
		tools = append(tools, ToolDefinition{
			Type: "function",
			Function: FunctionSchema{
				Name:        "load_skill",
				Description: "Load the full instructions of an available skill by name.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string", "description": "Exact name of the skill to load."},
					},
					"required": []string{"name"},
				},
			},
		})
	}

	return tools
}
