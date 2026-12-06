package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/tools"
	"github.com/stretchr/testify/require"
)

func newAdapterTestHTTPHandler(failList *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &rpc)
		if len(rpc.ID) == 0 || string(rpc.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch rpc.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result":  map[string]any{"protocolVersion": "2025-03-26"},
			})
		case "tools/list":
			if failList.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"error":   map[string]any{"code": -32000, "message": "temporary outage"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "cafeteria_menu", "description": "Get Greendale cafeteria specials"},
					},
				},
			})
		case "tools/call":
			var callParams struct {
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(body, &struct {
				Params any `json:"params"`
			}{Params: &callParams})
			if failVal, _ := callParams.Arguments["fail"].(bool); failVal {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"result": map[string]any{
						"isError": true,
						"content": []map[string]any{
							{"type": "text", "text": "study room F occupied by Senor Chang"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": "Taco Tuesday in the Greendale cafeteria"},
					},
				},
			})
		}
	})
}

func TestAdapterPropertiesAndRegistryExecution(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var failList atomic.Bool
	httpSrv := httptest.NewServer(newAdapterTestHTTPHandler(&failList))
	defer httpSrv.Close()

	mgr := NewManager()
	defer func() {
		_ = mgr.Close()
	}()

	errs := mgr.ConnectAll(ctx, []ServerConfig{
		helperStdioConfig("greendale-stdio", "ok", nil),
		{
			Name:      "greendale-http",
			Transport: "http",
			URL:       httpSrv.URL,
		},
	})
	r.Empty(errs)

	reg := tools.NewRegistry()
	r.NoError(RegisterTools(reg, mgr, ctx))

	// Verify tool naming, ReadOnly, Enabled, Permission Request and Rule.
	toolName := ToolName("greendale-stdio", "enroll_course")
	r.Equal("mcp__greendale-stdio__enroll_course", toolName)

	tool, ok := reg.Get(toolName)
	r.True(ok)
	r.False(tool.ReadOnly())
	r.True(tool.Enabled(config.Capabilities{}, false, false))
	r.Equal(toolName, tool.Schema().Function.Name)

	req, rule, summary, ok := reg.PermissionFor(toolName, `{}`, "")
	r.True(ok)
	r.False(reg.IsReadOnly(toolName))
	r.Equal(permissions.ToolMCP, req.Kind)
	r.Equal("greendale-stdio", req.MCPServer)
	r.Equal("enroll_course", req.MCPTool)
	r.Equal(permissions.Rule{
		Tool:     "MCP",
		Scope:    "greendale-stdio/enroll_course",
		HasScope: true,
	}, rule)
	r.Contains(summary, "greendale-stdio/enroll_course")

	// Permission resolver evaluates MCP rules cleanly.
	permDir := t.TempDir()
	permFile := filepath.Join(permDir, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
	r.NoError(os.WriteFile(permFile, []byte(`
[permissions]
allow = ["MCP(greendale-stdio/enroll_course)"]
`), 0o600))
	resolver, err := permissions.NewResolver(permDir, "")
	r.NoError(err)
	r.Equal(permissions.Allow, resolver.Check(req))

	// Execute adapted MCP tools through tools.Registry.
	out := reg.Execute(ctx, toolName, `{"student":"Troy Barnes","course":"Spanish 101"}`, tools.ExecEnv{})
	r.False(out.IsError)
	r.Contains(out.Content, "Troy Barnes")
	r.Contains(out.Content, "Spanish 101")

	httpOut := reg.Execute(ctx, ToolName("greendale-http", "cafeteria_menu"), "", tools.ExecEnv{})
	r.False(httpOut.IsError)
	r.Equal("Taco Tuesday in the Greendale cafeteria", httpOut.Content)

	// Tool-level isError propagates as Outcome.IsError = true.
	errOut := reg.Execute(ctx, ToolName("greendale-http", "cafeteria_menu"), `{"fail":true}`, tools.ExecEnv{})
	r.True(errOut.IsError)
	r.Contains(errOut.Content, "Senor Chang")

	// Malformed JSON returns an argument error without hitting transport.
	badJSON := reg.Execute(ctx, toolName, `{not-json`, tools.ExecEnv{})
	r.True(badJSON.IsError)
	r.Contains(badJSON.Content, "Invalid arguments")

	// Partial ListTools error registers healthy server tools and returns joined error.
	failList.Store(true)
	partialReg := tools.NewRegistry()
	listErr := RegisterTools(partialReg, mgr, ctx)
	r.Error(listErr)
	r.Contains(listErr.Error(), "greendale-http")
	_, hasStdio := partialReg.Get(toolName)
	r.True(hasStdio)
}
