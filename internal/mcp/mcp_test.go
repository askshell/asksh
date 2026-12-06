package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestHelperMCPServer runs as an in-process stdio MCP server when GO_WANT_MCP_HELPER=1.
func TestHelperMCPServer(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER") != "1" {
		return
	}

	mode := os.Getenv("MCP_HELPER_MODE")
	motto := os.Getenv("GREENDALE_MOTTO")
	if motto == "" {
		motto = "default-motto"
	}

	type helperReq struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}

	writeLine := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			os.Exit(2)
		}
		_, _ = fmt.Fprintln(os.Stdout, string(b))
	}

	initialized := false
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var req helperReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}

		if len(req.ID) == 0 || string(req.ID) == "null" {
			if req.Method == "notifications/initialized" {
				initialized = true
			}
			continue
		}

		switch req.Method {
		case "initialize":
			if mode == "fail_init" {
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error": map[string]any{
						"code":    -32600,
						"message": "dean denied initialization",
					},
				})
				continue
			}
			writeLine(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo": map[string]any{
						"name":    "greendale-study-server",
						"version": "1.0.0",
					},
				},
			})

		case "tools/list":
			if mode == "crash_after_init" {
				_, _ = fmt.Fprintln(os.Stderr, "Britta crashed the server")
				os.Exit(3)
			}
			if !initialized {
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32002, "message": "not initialized"},
				})
				continue
			}

			var params struct {
				Cursor string `json:"cursor"`
			}
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params, &params)
			}

			if params.Cursor == "" {
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "enroll_course",
								"description": "Enroll a Greendale student in a class",
								"inputSchema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"student": map[string]any{"type": "string"},
										"course":  map[string]any{"type": "string"},
									},
								},
							},
							{
								"name":        "study_room_status",
								"description": "Check study room F availability",
								"inputSchema": map[string]any{"type": "object"},
							},
						},
						"nextCursor": "page-2",
					},
				})
				continue
			}

			if params.Cursor == "page-2" {
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "dean_announcement",
								"description": "Broadcast motto: " + motto,
								"inputSchema": map[string]any{"type": "object"},
							},
						},
					},
				})
				continue
			}

		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &params)

			// Emit a server-initiated notification prior to the response to verify filtering.
			writeLine(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/progress",
				"params":  map[string]any{"progress": 1, "total": 1},
			})

			switch params.Name {
			case "enroll_course":
				student, _ := params.Arguments["student"].(string)
				course, _ := params.Arguments["course"].(string)
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": fmt.Sprintf("Enrolled %s in %s (%s)", student, course, motto)},
						},
						"isError": false,
					},
				})
			case "failing_tool":
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": "study room F occupied by Senor Chang"},
						},
						"isError": true,
					},
				})
			case "multi_block":
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": "Abed's storyboard"},
							{"type": "resource", "resource": map[string]any{"uri": "file:///greendale/script.txt", "text": "Cool. Cool cool cool."}},
							{"type": "image", "mimeType": "image/png"},
						},
					},
				})
			case "slow_tool":
				time.Sleep(500 * time.Millisecond)
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "done"}},
					},
				})
			default:
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error": map[string]any{
						"code":    -32601,
						"message": fmt.Sprintf("unknown tool %q", params.Name),
					},
				})
			}

		default:
			writeLine(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error": map[string]any{
					"code":    -32601,
					"message": "method not found",
				},
			})
		}
	}

	os.Exit(0)
}

func helperStdioConfig(name, mode string, extraEnv map[string]string) ServerConfig {
	env := map[string]string{
		"GO_WANT_MCP_HELPER": "1",
		"MCP_HELPER_MODE":    mode,
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	return ServerConfig{
		Name:      name,
		Transport: "stdio",
		Command:   os.Args[0],
		Args:      []string{"-test.run=^TestHelperMCPServer$"},
		Env:       env,
	}
}

func TestStdioClientHandshakeListCallAndClose(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := helperStdioConfig("greendale-stdio", "ok", map[string]string{
		"GREENDALE_MOTTO": "Six Seasons and a Movie",
	})
	client, err := Connect(ctx, cfg)
	r.NoError(err)
	defer func() {
		r.NoError(client.Close())
	}()

	tools, err := client.ListTools(ctx)
	r.NoError(err)
	r.Len(tools, 3)
	r.Equal("greendale-stdio", tools[0].Server)
	r.Equal("enroll_course", tools[0].Name)
	r.Equal("study_room_status", tools[1].Name)
	r.Equal("dean_announcement", tools[2].Name)
	r.Contains(tools[2].Description, "Six Seasons and a Movie")

	out, isErr, err := client.CallTool(ctx, "enroll_course", map[string]any{
		"student": "Troy Barnes",
		"course":  "Spanish 101",
	})
	r.NoError(err)
	r.False(isErr)
	r.Equal("Enrolled Troy Barnes in Spanish 101 (Six Seasons and a Movie)", out)

	out, isErr, err = client.CallTool(ctx, "failing_tool", nil)
	r.NoError(err)
	r.True(isErr)
	r.Equal("study room F occupied by Senor Chang", out)

	out, isErr, err = client.CallTool(ctx, "multi_block", nil)
	r.NoError(err)
	r.False(isErr)
	r.Equal("Abed's storyboard\nCool. Cool cool cool.\n[image: image/png]", out)

	_, _, err = client.CallTool(ctx, "paintball_cannon", nil)
	r.Error(err)
	r.Contains(err.Error(), "unknown tool")

	// Verify concurrent CallTool invocations are race-free.
	var wg sync.WaitGroup
	errs := make([]error, 5)
	results := make([]string, 5)
	toolErrs := make([]bool, 5)
	for i := range 5 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], toolErrs[idx], errs[idx] = client.CallTool(ctx, "enroll_course", map[string]any{
				"student": fmt.Sprintf("Student-%d", idx),
				"course":  "Anthropology",
			})
		}(i)
	}
	wg.Wait()
	for i := range 5 {
		r.NoError(errs[i])
		r.False(toolErrs[i])
		r.Contains(results[i], fmt.Sprintf("Student-%d", i))
	}

	r.NoError(client.Close())
	// Close must be idempotent and reject subsequent calls.
	r.NoError(client.Close())
	_, _, err = client.CallTool(ctx, "enroll_course", nil)
	r.Error(err)
}

func TestStdioClientErrors(t *testing.T) {
	t.Run("missing_command", func(t *testing.T) {
		r := require.New(t)
		_, err := Connect(context.Background(), ServerConfig{
			Name:      "empty",
			Transport: "stdio",
		})
		r.Error(err)
	})

	t.Run("unsupported_transport", func(t *testing.T) {
		r := require.New(t)
		_, err := Connect(context.Background(), ServerConfig{
			Name:      "bad",
			Transport: "gopher",
		})
		r.Error(err)
	})

	t.Run("initialize_rpc_error", func(t *testing.T) {
		r := require.New(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := Connect(ctx, helperStdioConfig("fail-init", "fail_init", nil))
		r.Error(err)
		r.Contains(err.Error(), "dean denied initialization")
	})

	t.Run("crash_captures_stderr", func(t *testing.T) {
		r := require.New(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, err := Connect(ctx, helperStdioConfig("crash-after", "crash_after_init", nil))
		r.NoError(err)
		defer func() { _ = client.Close() }()

		_, err = client.ListTools(ctx)
		r.Error(err)
		r.Contains(err.Error(), "Britta crashed the server")
	})

	t.Run("context_cancellation", func(t *testing.T) {
		r := require.New(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, err := Connect(ctx, helperStdioConfig("slow", "ok", nil))
		r.NoError(err)
		defer func() { _ = client.Close() }()

		callCtx, callCancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer callCancel()
		_, _, err = client.CallTool(callCtx, "slow_tool", nil)
		r.ErrorIs(err, context.DeadlineExceeded)
	})
}

func TestHTTPClientJSONAndSSE(t *testing.T) {
	tests := map[string]struct {
		useSSE bool
	}{
		"application_json":  {useSSE: false},
		"text_event_stream": {useSSE: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var sawInitialized atomic.Bool
			var sawSessionID atomic.Bool

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPost {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				if req.Header.Get("Authorization") != "Bearer greendale-token" ||
					req.Header.Get("X-Greendale-Dean") != "Dean Pelton" {
					http.Error(w, "missing auth headers", http.StatusUnauthorized)
					return
				}

				body, readErr := io.ReadAll(req.Body)
				if readErr != nil {
					http.Error(w, readErr.Error(), http.StatusBadRequest)
					return
				}

				var rpc struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					} `json:"params"`
				}
				if err := json.Unmarshal(body, &rpc); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}

				if len(rpc.ID) == 0 || string(rpc.ID) == "null" {
					if rpc.Method == "notifications/initialized" {
						sawInitialized.Store(true)
						if req.Header.Get("Mcp-Session-Id") == "sess-community-42" {
							sawSessionID.Store(true)
						}
					}
					w.WriteHeader(http.StatusAccepted)
					return
				}

				var respPayload map[string]any
				switch rpc.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "sess-community-42")
					respPayload = map[string]any{
						"jsonrpc": "2.0",
						"id":      rpc.ID,
						"result": map[string]any{
							"protocolVersion": "2025-03-26",
							"serverInfo":      map[string]any{"name": "greendale-http"},
						},
					}
				case "tools/list":
					if req.Header.Get("Mcp-Session-Id") != "sess-community-42" {
						http.Error(w, "missing session id", http.StatusBadRequest)
						return
					}
					respPayload = map[string]any{
						"jsonrpc": "2.0",
						"id":      rpc.ID,
						"result": map[string]any{
							"tools": []map[string]any{
								{
									"name":        "reserve_study_room",
									"description": "Reserve a Greendale library study room",
									"inputSchema": map[string]any{"type": "object"},
								},
							},
						},
					}
				case "tools/call":
					if req.Header.Get("Mcp-Session-Id") != "sess-community-42" {
						http.Error(w, "missing session id", http.StatusBadRequest)
						return
					}
					room, _ := rpc.Params.Arguments["room"].(string)
					respPayload = map[string]any{
						"jsonrpc": "2.0",
						"id":      rpc.ID,
						"result": map[string]any{
							"content": []map[string]any{
								{"type": "text", "text": "Reserved study room " + room + " for Annie Edison"},
							},
							"isError": false,
						},
					}
				default:
					respPayload = map[string]any{
						"jsonrpc": "2.0",
						"id":      rpc.ID,
						"error":   map[string]any{"code": -32601, "message": "unknown method"},
					}
				}

				if !tc.useSSE {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					_ = json.NewEncoder(w).Encode(respPayload)
					return
				}

				prettyResp, err := json.MarshalIndent(respPayload, "", "  ")
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}

				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, ": keepalive comment\n\n")
				_, _ = fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"step\":1}}\n\n")
				_, _ = fmt.Fprint(w, "event: message\r\n")
				for _, line := range strings.Split(string(prettyResp), "\n") {
					_, _ = fmt.Fprintf(w, "data: %s\r\n", line)
				}
				_, _ = fmt.Fprint(w, "\r\n")
			}))
			defer srv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			cfg := ServerConfig{
				Name:      "greendale-http",
				Transport: "http",
				URL:       srv.URL,
				Headers: map[string]string{
					"Authorization":    "Bearer greendale-token",
					"X-Greendale-Dean": "Dean Pelton",
				},
			}
			client, err := Connect(ctx, cfg)
			r.NoError(err)
			defer func() { r.NoError(client.Close()) }()

			r.True(sawInitialized.Load())
			r.True(sawSessionID.Load())

			tools, err := client.ListTools(ctx)
			r.NoError(err)
			r.Len(tools, 1)
			r.Equal("greendale-http", tools[0].Server)
			r.Equal("reserve_study_room", tools[0].Name)

			out, isErr, err := client.CallTool(ctx, "reserve_study_room", map[string]any{"room": "F"})
			r.NoError(err)
			r.False(isErr)
			r.Equal("Reserved study room F for Annie Edison", out)
		})
	}
}

func TestHTTPClientErrorCases(t *testing.T) {
	t.Run("invalid_url", func(t *testing.T) {
		r := require.New(t)
		_, err := Connect(context.Background(), ServerConfig{
			Name:      "bad-url",
			Transport: "http",
			URL:       "ftp://greendale.edu",
		})
		r.Error(err)
	})

	t.Run("http_status_error", func(t *testing.T) {
		r := require.New(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "dean office closed", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		_, err := Connect(context.Background(), ServerConfig{
			Name:      "unavailable",
			Transport: "http",
			URL:       srv.URL,
		})
		r.Error(err)
		r.Contains(err.Error(), "503")
		r.Contains(err.Error(), "dean office closed")
	})

	t.Run("sse_eof_without_matching_id", func(t *testing.T) {
		r := require.New(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/ping\"}\n\n")
		}))
		defer srv.Close()

		_, err := Connect(context.Background(), ServerConfig{
			Name:      "eof-sse",
			Transport: "http",
			URL:       srv.URL,
		})
		r.Error(err)
		r.Contains(err.Error(), "ended without response")
	})

	t.Run("sse_error_event", func(t *testing.T) {
		r := require.New(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: error\ndata: AC repair annex offline\n\n")
		}))
		defer srv.Close()

		_, err := Connect(context.Background(), ServerConfig{
			Name:      "err-sse",
			Transport: "http",
			URL:       srv.URL,
		})
		r.Error(err)
		r.Contains(err.Error(), "AC repair annex offline")
	})
}

func TestManagerPartialFailuresAndDispatch(t *testing.T) {
	r := require.New(t)
	var failList atomic.Bool

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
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
	}))
	defer httpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mgr := NewManager()
	defer func() { r.NoError(mgr.Close()) }()

	errs := mgr.ConnectAll(ctx, []ServerConfig{
		helperStdioConfig("greendale-stdio", "ok", nil),
		{
			Name:      "greendale-http",
			Transport: "http",
			URL:       httpSrv.URL,
		},
		helperStdioConfig("citycollege-broken", "fail_init", nil),
		{
			Name:      "",
			Transport: "http",
			URL:       httpSrv.URL,
		},
	})

	r.Len(errs, 2)
	r.Len(mgr.Errors(), 2)
	r.Equal("citycollege-broken", errs[0].Server)
	r.Equal("", errs[1].Server)
	r.Equal([]string{"greendale-stdio", "greendale-http"}, mgr.Servers())

	tools, listErrs := mgr.ListTools(ctx)
	r.Empty(listErrs)
	r.Len(tools, 4)

	out, isErr, err := mgr.CallTool(ctx, "greendale-http", "cafeteria_menu", nil)
	r.NoError(err)
	r.False(isErr)
	r.Equal("Taco Tuesday in the Greendale cafeteria", out)

	out, isErr, err = mgr.CallTool(ctx, "greendale-stdio", "enroll_course", map[string]any{
		"student": "Jeff Winger",
		"course":  "Ladders",
	})
	r.NoError(err)
	r.False(isErr)
	r.Contains(out, "Jeff Winger")

	_, _, err = mgr.CallTool(ctx, "air-conditioning-school", "fix_thermostat", nil)
	r.Error(err)
	r.Contains(err.Error(), "not connected")

	// Partial ListTools failure keeps healthy server tools intact.
	failList.Store(true)
	tools, listErrs = mgr.ListTools(ctx)
	r.Len(listErrs, 1)
	r.Equal("greendale-http", listErrs[0].Server)
	r.Len(tools, 3)
}
