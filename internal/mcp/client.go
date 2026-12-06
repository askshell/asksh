package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

const mcpProtocolVersion = "2025-03-26"

// ServerConfig describes how to connect to an MCP server over stdio or HTTP.
type ServerConfig struct {
	Name      string            `json:"name" toml:"name"`
	Transport string            `json:"transport" toml:"transport"`
	Command   string            `json:"command" toml:"command"`
	Args      []string          `json:"args" toml:"args"`
	Env       map[string]string `json:"env" toml:"env"`
	URL       string            `json:"url" toml:"url"`
	Headers   map[string]string `json:"headers" toml:"headers"`
}

// ToolSpec describes a tool exposed by a connected MCP server.
type ToolSpec struct {
	Server      string         `json:"server"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Client communicates with a single MCP server over JSON-RPC 2.0.
type Client struct {
	config    ServerConfig
	transport transport
	nextID    atomic.Int64

	closeMu sync.Mutex
	closed  bool
}

// Connect opens a transport for cfg and completes the MCP initialize handshake.
func Connect(ctx context.Context, cfg ServerConfig) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var (
		tr  transport
		err error
	)
	switch strings.ToLower(strings.TrimSpace(cfg.Transport)) {
	case "stdio":
		tr, err = newStdioTransport(cfg)
	case "http":
		tr, err = newHTTPTransport(cfg)
	default:
		return nil, fmt.Errorf("unsupported mcp transport %q", cfg.Transport)
	}
	if err != nil {
		return nil, err
	}

	c := &Client{
		config:    cfg,
		transport: tr,
	}

	initParams := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "asksh",
			"version": "1.0.0",
		},
	}
	if _, err := c.call(ctx, "initialize", initParams); err != nil {
		_ = tr.close()
		return nil, fmt.Errorf("mcp initialize %q: %w", cfg.Name, err)
	}

	notif := rpcNotification{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}
	if err := tr.notify(ctx, notif); err != nil {
		_ = tr.close()
		return nil, fmt.Errorf("mcp notifications/initialized %q: %w", cfg.Name, err)
	}

	return c, nil
}

// Name returns the configured server name for this client.
func (c *Client) Name() string {
	if c == nil {
		return ""
	}
	return c.config.Name
}

// ListTools queries tools/list (following nextCursor pagination) and returns discovered ToolSpecs.
func (c *Client) ListTools(ctx context.Context) ([]ToolSpec, error) {
	if c == nil || c.transport == nil {
		return nil, errors.New("mcp client is closed")
	}

	var (
		all    []ToolSpec
		cursor string
	)
	seenCursors := make(map[string]struct{})

	for {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}

		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("mcp tools/list %q: %w", c.config.Name, err)
		}

		var page listToolsResult
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &page); err != nil {
				return nil, fmt.Errorf("decoding mcp tools/list %q: %w", c.config.Name, err)
			}
		}

		for _, t := range page.Tools {
			all = append(all, ToolSpec{
				Server:      c.config.Name,
				Name:        t.Name,
				Description: t.Description,
				InputSchema: t.InputSchema,
			})
		}

		if page.NextCursor == "" {
			break
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			break
		}
		seenCursors[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}

	return all, nil
}

// CallTool invokes a named MCP tool with args and returns its text output, tool-error flag, and any protocol error.
func (c *Client) CallTool(ctx context.Context, toolName string, args map[string]any) (string, bool, error) {
	if c == nil || c.transport == nil {
		return "", false, errors.New("mcp client is closed")
	}
	if strings.TrimSpace(toolName) == "" {
		return "", false, errors.New("mcp tool name cannot be empty")
	}
	if args == nil {
		args = map[string]any{}
	}

	params := map[string]any{
		"name":      toolName,
		"arguments": args,
	}
	raw, err := c.call(ctx, "tools/call", params)
	if err != nil {
		return "", false, fmt.Errorf("mcp tools/call %q/%q: %w", c.config.Name, toolName, err)
	}

	var res callToolResult
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &res); err != nil {
			return "", false, fmt.Errorf("decoding mcp tools/call %q/%q: %w", c.config.Name, toolName, err)
		}
	}

	return formatContentBlocks(res.Content), res.IsError, nil
}

// Close shuts down the underlying transport and any managed subprocess.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return nil
	}
	c.closed = true
	tr := c.transport
	c.closeMu.Unlock()

	if tr == nil {
		return nil
	}
	return tr.close()
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.closeMu.Lock()
	closed := c.closed
	tr := c.transport
	c.closeMu.Unlock()
	if closed || tr == nil {
		return nil, errors.New("mcp client is closed")
	}

	id := c.nextID.Add(1)
	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	resp, err := tr.roundTrip(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

type listToolsResult struct {
	Tools []struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		InputSchema map[string]any `json:"inputSchema"`
	} `json:"tools"`
	NextCursor string `json:"nextCursor"`
}

type callToolResult struct {
	Content []contentBlock `json:"content"`
	IsError bool           `json:"isError"`
}

type contentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Resource *struct {
		URI  string `json:"uri"`
		Text string `json:"text,omitempty"`
	} `json:"resource,omitempty"`
}

func formatContentBlocks(blocks []contentBlock) string {
	if len(blocks) == 0 {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		case "resource":
			if b.Resource == nil {
				continue
			}
			if b.Resource.Text != "" {
				parts = append(parts, b.Resource.Text)
				continue
			}
			if b.Resource.URI != "" {
				parts = append(parts, fmt.Sprintf("[resource: %s]", b.Resource.URI))
			}
		case "image", "audio":
			if b.MimeType != "" {
				parts = append(parts, fmt.Sprintf("[%s: %s]", b.Type, b.MimeType))
				continue
			}
			parts = append(parts, fmt.Sprintf("[%s]", b.Type))
		default:
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// ServerError records a failure connecting to or querying an MCP server.
type ServerError struct {
	Server string
	Err    error
}

// Error implements the error interface.
func (e ServerError) Error() string {
	if e.Server == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("mcp server %q: %v", e.Server, e.Err)
}

// Unwrap returns the underlying error.
func (e ServerError) Unwrap() error {
	return e.Err
}

// Manager coordinates multiple MCP server connections, tolerating per-server failures.
type Manager struct {
	mu          sync.RWMutex
	clients     map[string]*Client
	order       []string
	connectErrs []ServerError
}

// NewManager creates an empty MCP server manager.
func NewManager() *Manager {
	return &Manager{
		clients: make(map[string]*Client),
	}
}

// ConnectAll connects every server in configs concurrently and returns any per-server errors without aborting healthy servers.
func (m *Manager) ConnectAll(ctx context.Context, configs []ServerConfig) []ServerError {
	type outcome struct {
		cfg    ServerConfig
		client *Client
		err    error
	}

	results := make([]outcome, len(configs))
	seenNames := make(map[string]struct{}, len(configs))
	var wg sync.WaitGroup

	for i, cfg := range configs {
		name := strings.TrimSpace(cfg.Name)
		if name == "" {
			results[i] = outcome{cfg: cfg, err: errors.New("mcp server config requires non-empty name")}
			continue
		}
		if _, dup := seenNames[name]; dup {
			results[i] = outcome{cfg: cfg, err: fmt.Errorf("duplicate mcp server name %q", name)}
			continue
		}
		seenNames[name] = struct{}{}

		cfg.Name = name
		wg.Add(1)
		go func(idx int, sc ServerConfig) {
			defer wg.Done()
			client, err := Connect(ctx, sc)
			results[idx] = outcome{cfg: sc, client: client, err: err}
		}(i, cfg)
	}
	wg.Wait()

	var replaced []*Client
	var errs []ServerError

	m.mu.Lock()
	for _, res := range results {
		if res.err != nil {
			errs = append(errs, ServerError{Server: res.cfg.Name, Err: res.err})
			continue
		}
		if prev, exists := m.clients[res.cfg.Name]; exists {
			replaced = append(replaced, prev)
		}
		if _, exists := m.clients[res.cfg.Name]; !exists {
			m.order = append(m.order, res.cfg.Name)
		}
		m.clients[res.cfg.Name] = res.client
	}
	m.connectErrs = append([]ServerError(nil), errs...)
	m.mu.Unlock()

	for _, prev := range replaced {
		_ = prev.Close()
	}
	return errs
}

// Errors returns a copy of the connection errors from the most recent ConnectAll call.
func (m *Manager) Errors() []ServerError {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerError, len(m.connectErrs))
	copy(out, m.connectErrs)
	return out
}

// Servers returns the names of currently connected MCP servers in connection order.
func (m *Manager) Servers() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, len(m.order))
	copy(out, m.order)
	return out
}

// ListTools queries every connected server concurrently, returning all discovered tools and any per-server errors.
func (m *Manager) ListTools(ctx context.Context) ([]ToolSpec, []ServerError) {
	m.mu.RLock()
	snapshot := make([]*Client, 0, len(m.order))
	for _, name := range m.order {
		if c, ok := m.clients[name]; ok {
			snapshot = append(snapshot, c)
		}
	}
	m.mu.RUnlock()

	type listOutcome struct {
		server string
		tools  []ToolSpec
		err    error
	}

	results := make([]listOutcome, len(snapshot))
	var wg sync.WaitGroup
	for i, client := range snapshot {
		wg.Add(1)
		go func(idx int, c *Client) {
			defer wg.Done()
			tools, err := c.ListTools(ctx)
			results[idx] = listOutcome{server: c.Name(), tools: tools, err: err}
		}(i, client)
	}
	wg.Wait()

	var allTools []ToolSpec
	var errs []ServerError
	for _, res := range results {
		if res.err != nil {
			errs = append(errs, ServerError{Server: res.server, Err: res.err})
			continue
		}
		allTools = append(allTools, res.tools...)
	}
	return allTools, errs
}

// CallTool dispatches a tool invocation to the named connected server.
func (m *Manager) CallTool(ctx context.Context, server, toolName string, args map[string]any) (string, bool, error) {
	m.mu.RLock()
	client, ok := m.clients[server]
	m.mu.RUnlock()
	if !ok {
		return "", false, fmt.Errorf("mcp server %q is not connected", server)
	}
	return client.CallTool(ctx, toolName, args)
}

// Close shuts down all connected MCP servers and clears the manager.
func (m *Manager) Close() error {
	m.mu.Lock()
	toClose := make([]*Client, 0, len(m.clients))
	for _, name := range m.order {
		if c, ok := m.clients[name]; ok {
			toClose = append(toClose, c)
		}
	}
	m.clients = make(map[string]*Client)
	m.order = nil
	m.mu.Unlock()

	var errs []error
	for _, c := range toClose {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
