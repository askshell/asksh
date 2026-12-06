package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/tools"
)

type mcpToolAdapter struct {
	mgr  *Manager
	spec ToolSpec
}

// ToolName returns the namespaced registry tool name for an MCP server and tool.
func ToolName(server, tool string) string {
	return "mcp__" + server + "__" + tool
}

// NewToolAdapter wraps a Manager and ToolSpec as a tools.Tool.
func NewToolAdapter(mgr *Manager, spec ToolSpec) tools.Tool {
	return &mcpToolAdapter{
		mgr:  mgr,
		spec: spec,
	}
}

func (t *mcpToolAdapter) Name() string {
	return ToolName(t.spec.Server, t.spec.Name)
}

func (t *mcpToolAdapter) Schema() llm.ToolDefinition {
	params := t.spec.InputSchema
	if params == nil {
		params = map[string]any{"type": "object"}
	}
	return llm.ToolDefinition{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        t.Name(),
			Description: t.spec.Description,
			Parameters:  params,
		},
	}
}

func (t *mcpToolAdapter) ReadOnly() bool {
	return false
}

func (t *mcpToolAdapter) Enabled(_ config.Capabilities, _, _ bool) bool {
	return true
}

func (t *mcpToolAdapter) Permission(_, _ string) (permissions.Request, permissions.Rule, string) {
	scope := t.spec.Server + "/" + t.spec.Name
	return permissions.Request{
			Kind:      permissions.ToolMCP,
			MCPServer: t.spec.Server,
			MCPTool:   t.spec.Name,
		},
		permissions.Rule{
			Tool:     string(permissions.ToolMCP),
			Scope:    scope,
			HasScope: t.spec.Server != "" && t.spec.Name != "",
		},
		fmt.Sprintf("call MCP tool %s", scope)
}

func (t *mcpToolAdapter) Execute(ctx context.Context, argsJSON string, _ tools.ExecEnv) tools.Outcome {
	if t.mgr == nil {
		return tools.Outcome{Content: "MCP manager is not configured", IsError: true}
	}

	args := map[string]any{}
	if trimmed := strings.TrimSpace(argsJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return tools.Outcome{Content: fmt.Sprintf("Invalid arguments: %v", err), IsError: true}
		}
		if args == nil {
			args = map[string]any{}
		}
	}

	out, isToolErr, err := t.mgr.CallTool(ctx, t.spec.Server, t.spec.Name, args)
	if err != nil {
		return tools.Outcome{Content: fmt.Sprintf("MCP tool error: %v", err), IsError: true}
	}
	if isToolErr {
		if out == "" {
			out = "MCP tool returned an error."
		}
		return tools.Outcome{Content: out, IsError: true}
	}
	return tools.Outcome{Content: out}
}

// RegisterTools discovers tools from all connected servers in mgr and registers them into reg.
func RegisterTools(reg *tools.Registry, mgr *Manager, ctx context.Context) error {
	if mgr == nil {
		return nil
	}
	if reg == nil {
		return errors.New("tool registry is nil")
	}

	specs, listErrs := mgr.ListTools(ctx)
	for _, spec := range specs {
		reg.Register(NewToolAdapter(mgr, spec))
	}

	if len(listErrs) == 0 {
		return nil
	}
	errs := make([]error, len(listErrs))
	for i, se := range listErrs {
		errs[i] = se
	}
	return errors.Join(errs...)
}
