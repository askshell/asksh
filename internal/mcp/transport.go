// Package mcp provides a minimal JSON-RPC 2.0 client for Model Context Protocol servers.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxHTTPBodyBytes   = 16 * 1024 * 1024
	maxStderrBytes     = 64 * 1024
	stdioCloseWaitTime = 2 * time.Second
)

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("mcp rpc error %d: %s (%s)", e.Code, e.Message, strings.TrimSpace(string(e.Data)))
	}
	return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message)
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type transport interface {
	roundTrip(ctx context.Context, req rpcRequest) (rpcResponse, error)
	notify(ctx context.Context, notif rpcNotification) error
	close() error
}

func parseResponseID(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	if id, err := strconv.ParseInt(string(trimmed), 10, 64); err == nil {
		return id, true
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil {
			return id, true
		}
	}
	return 0, false
}

type stdioTransport struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex

	mu        sync.Mutex
	pending   map[int64]chan rpcResponse
	closed    bool
	killed    bool
	readErr   error
	waitErr   error
	stderrBuf bytes.Buffer

	done      chan struct{}
	closeOnce sync.Once
}

func newStdioTransport(cfg ServerConfig) (*stdioTransport, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, errors.New("mcp stdio transport requires non-empty command")
	}

	cmd := exec.Command(cfg.Command, cfg.Args...)
	if len(cfg.Env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), cfg.Env)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("creating mcp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("creating mcp stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("creating mcp stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting mcp command %q: %w", cfg.Command, err)
	}

	t := &stdioTransport{
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[int64]chan rpcResponse),
		done:    make(chan struct{}),
	}

	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		t.drainStderr(stderr)
	}()

	go t.readLoop(stdout, stderrDone)
	return t, nil
}

func mergeEnv(base []string, overrides map[string]string) []string {
	merged := make(map[string]string, len(base)+len(overrides))
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			merged[k] = v
		}
	}
	for k, v := range overrides {
		merged[k] = v
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func (t *stdioTransport) drainStderr(r io.Reader) {
	var buf [4096]byte
	for {
		n, err := r.Read(buf[:])
		if n > 0 {
			t.mu.Lock()
			if rem := maxStderrBytes - t.stderrBuf.Len(); rem > 0 {
				chunk := buf[:n]
				if len(chunk) > rem {
					chunk = chunk[:rem]
				}
				t.stderrBuf.Write(chunk)
			}
			t.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (t *stdioTransport) readLoop(stdout io.Reader, stderrDone <-chan struct{}) {
	defer close(t.done)

	br := bufio.NewReader(stdout)
	var readErr error
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var resp rpcResponse
			if jsonErr := json.Unmarshal(trimmed, &resp); jsonErr == nil {
				if id, ok := parseResponseID(resp.ID); ok {
					t.deliverResponse(id, resp)
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	<-stderrDone
	waitErr := t.cmd.Wait()

	t.mu.Lock()
	t.readErr = readErr
	t.waitErr = waitErr
	t.closed = true
	for id, ch := range t.pending {
		delete(t.pending, id)
		close(ch)
	}
	t.mu.Unlock()
}

func (t *stdioTransport) deliverResponse(id int64, resp rpcResponse) {
	t.mu.Lock()
	ch, ok := t.pending[id]
	if ok {
		delete(t.pending, id)
	}
	t.mu.Unlock()
	if ok {
		ch <- resp
		close(ch)
	}
}

func (t *stdioTransport) transportErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	stderr := strings.TrimSpace(t.stderrBuf.String())
	switch {
	case t.waitErr != nil && stderr != "":
		return fmt.Errorf("mcp stdio process exited: %w (%s)", t.waitErr, stderr)
	case t.waitErr != nil:
		return fmt.Errorf("mcp stdio process exited: %w", t.waitErr)
	case t.readErr != nil:
		return fmt.Errorf("mcp stdio read error: %w", t.readErr)
	case stderr != "":
		return fmt.Errorf("mcp stdio transport closed (%s)", stderr)
	default:
		return errors.New("mcp stdio transport closed")
	}
}

func (t *stdioTransport) roundTrip(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	if err := ctx.Err(); err != nil {
		return rpcResponse{}, err
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return rpcResponse{}, fmt.Errorf("encoding mcp request: %w", err)
	}
	payload = append(payload, '\n')

	ch := make(chan rpcResponse, 1)
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return rpcResponse{}, t.transportErr()
	}
	t.pending[req.ID] = ch
	t.mu.Unlock()

	t.writeMu.Lock()
	_, writeErr := t.stdin.Write(payload)
	t.writeMu.Unlock()
	if writeErr != nil {
		t.removePending(req.ID)
		return rpcResponse{}, fmt.Errorf("writing mcp stdio request: %w", writeErr)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return rpcResponse{}, t.transportErr()
		}
		return resp, nil
	case <-t.done:
		t.removePending(req.ID)
		return rpcResponse{}, t.transportErr()
	case <-ctx.Done():
		t.removePending(req.ID)
		return rpcResponse{}, ctx.Err()
	}
}

func (t *stdioTransport) removePending(id int64) {
	t.mu.Lock()
	delete(t.pending, id)
	t.mu.Unlock()
}

func (t *stdioTransport) notify(ctx context.Context, notif rpcNotification) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return t.transportErr()
	}

	payload, err := json.Marshal(notif)
	if err != nil {
		return fmt.Errorf("encoding mcp notification: %w", err)
	}
	payload = append(payload, '\n')

	t.writeMu.Lock()
	_, writeErr := t.stdin.Write(payload)
	t.writeMu.Unlock()
	if writeErr != nil {
		return fmt.Errorf("writing mcp stdio notification: %w", writeErr)
	}
	return nil
}

func (t *stdioTransport) close() error {
	var closeErr error
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		for id, ch := range t.pending {
			delete(t.pending, id)
			close(ch)
		}
		t.mu.Unlock()

		t.writeMu.Lock()
		_ = t.stdin.Close()
		t.writeMu.Unlock()

		timer := time.NewTimer(stdioCloseWaitTime)
		defer timer.Stop()

		select {
		case <-t.done:
		case <-timer.C:
			t.mu.Lock()
			t.killed = true
			t.mu.Unlock()
			if t.cmd.Process != nil {
				_ = t.cmd.Process.Kill()
			}
			<-t.done
		}

		t.mu.Lock()
		if !t.killed && t.waitErr != nil {
			closeErr = t.waitErr
		}
		t.mu.Unlock()
	})
	return closeErr
}

type httpTransport struct {
	url     string
	headers map[string]string
	client  *http.Client

	mu        sync.Mutex
	sessionID string
	closed    atomic.Bool
}

func newHTTPTransport(cfg ServerConfig) (*httpTransport, error) {
	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		return nil, errors.New("mcp http transport requires non-empty url")
	}
	u, err := url.ParseRequestURI(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid mcp http url %q", cfg.URL)
	}

	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		headers[k] = v
	}

	return &httpTransport{
		url:     rawURL,
		headers: headers,
		client:  &http.Client{},
	}, nil
}

func (t *httpTransport) doPost(ctx context.Context, payload []byte) (*http.Response, error) {
	if t.closed.Load() {
		return nil, errors.New("mcp http transport closed")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("building mcp http request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}

	t.mu.Lock()
	sid := t.sessionID
	t.mu.Unlock()
	if sid != "" && req.Header.Get("Mcp-Session-Id") == "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sending mcp http request: %w", err)
	}

	if newSID := resp.Header.Get("Mcp-Session-Id"); newSID != "" {
		t.mu.Lock()
		t.sessionID = newSID
		t.mu.Unlock()
	}

	return resp, nil
}

func (t *httpTransport) roundTrip(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return rpcResponse{}, fmt.Errorf("encoding mcp request: %w", err)
	}

	resp, err := t.doPost(ctx, payload)
	if err != nil {
		return rpcResponse{}, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(snippet))
		if msg != "" {
			return rpcResponse{}, fmt.Errorf("mcp http %d: %s", resp.StatusCode, msg)
		}
		return rpcResponse{}, fmt.Errorf("mcp http status %d", resp.StatusCode)
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		return readSSEResponse(resp.Body, req.ID)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes))
	if err != nil {
		return rpcResponse{}, fmt.Errorf("reading mcp http response: %w", err)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return rpcResponse{}, errors.New("empty mcp http json response")
	}

	var rpcResp rpcResponse
	if err := json.Unmarshal(trimmed, &rpcResp); err != nil {
		return rpcResponse{}, fmt.Errorf("decoding mcp http response: %w", err)
	}
	return rpcResp, nil
}

func (t *httpTransport) notify(ctx context.Context, notif rpcNotification) error {
	payload, err := json.Marshal(notif)
	if err != nil {
		return fmt.Errorf("encoding mcp notification: %w", err)
	}

	resp, err := t.doPost(ctx, payload)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHTTPBodyBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(snippet))
		if msg != "" {
			return fmt.Errorf("mcp http notification %d: %s", resp.StatusCode, msg)
		}
		return fmt.Errorf("mcp http notification status %d", resp.StatusCode)
	}
	return nil
}

func (t *httpTransport) close() error {
	t.closed.Store(true)
	t.client.CloseIdleConnections()
	return nil
}

func readSSEResponse(r io.Reader, wantID int64) (rpcResponse, error) {
	br := bufio.NewReader(r)
	var eventType string
	var dataLines []string

	for {
		line, err := br.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")

		if trimmed == "" {
			resp, matched, flushErr := flushSSEEvent(eventType, dataLines, wantID)
			if flushErr != nil {
				return rpcResponse{}, flushErr
			}
			if matched {
				return resp, nil
			}
			eventType = ""
			dataLines = nil
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, ":") {
			field, value, hasColon := strings.Cut(trimmed, ":")
			if !hasColon {
				field = trimmed
				value = ""
			} else if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
			switch field {
			case "event":
				eventType = value
			case "data":
				dataLines = append(dataLines, value)
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				resp, matched, flushErr := flushSSEEvent(eventType, dataLines, wantID)
				if flushErr != nil {
					return rpcResponse{}, flushErr
				}
				if matched {
					return resp, nil
				}
				return rpcResponse{}, fmt.Errorf("mcp sse stream ended without response for id %d", wantID)
			}
			return rpcResponse{}, fmt.Errorf("reading mcp sse stream: %w", err)
		}
	}
}

func flushSSEEvent(eventType string, dataLines []string, wantID int64) (rpcResponse, bool, error) {
	if len(dataLines) == 0 {
		return rpcResponse{}, false, nil
	}
	payload := strings.Join(dataLines, "\n")
	if eventType == "error" {
		return rpcResponse{}, false, fmt.Errorf("mcp sse error: %s", strings.TrimSpace(payload))
	}
	if eventType != "" && eventType != "message" {
		return rpcResponse{}, false, nil
	}

	var resp rpcResponse
	if err := json.Unmarshal([]byte(payload), &resp); err != nil {
		return rpcResponse{}, false, fmt.Errorf("decoding mcp sse response: %w", err)
	}
	id, hasID := parseResponseID(resp.ID)
	if hasID && id == wantID {
		return resp, true, nil
	}
	if !hasID && resp.Error != nil {
		return resp, true, nil
	}
	return rpcResponse{}, false, nil
}
