package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	defaultClientTimeout = 5 * time.Second
	promptStatusTimeout  = 50 * time.Millisecond
	unixBaseURL          = "http://askshd.local"
)

// Client calls askshd HTTP endpoints over a Unix domain socket.
type Client struct {
	socketPath string
	transport  *http.Transport
	httpClient *http.Client
}

// NewClient constructs a Client targeting the askshd Unix socket at socketPath.
func NewClient(socketPath string) *Client {
	return newClient(socketPath, defaultClientTimeout, false)
}

func newClient(socketPath string, timeout time.Duration, disableKeepAlives bool) *Client {
	dialer := &net.Dialer{Timeout: timeout}
	tr := &http.Transport{
		DisableKeepAlives: disableKeepAlives,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if strings.TrimSpace(socketPath) == "" {
				return nil, errors.New("socket path is required")
			}
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		socketPath: socketPath,
		transport:  tr,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   timeout,
		},
	}
}

// Close closes any idle socket connections held by the client.
func (c *Client) Close() {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// Health queries GET /v1/health.
func (c *Client) Health(ctx context.Context) (HealthResponse, error) {
	var resp HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/health", nil, &resp); err != nil {
		return HealthResponse{}, err
	}
	return resp, nil
}

// SendTelemetry posts a shell command telemetry event to POST /v1/telemetry.
func (c *Client) SendTelemetry(ctx context.Context, payload TelemetryPayload) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/telemetry", payload, nil)
}

// ListJobs fetches all jobs via GET /v1/jobs.
func (c *Client) ListJobs(ctx context.Context) ([]Job, error) {
	var jobs []Job
	if err := c.doJSON(ctx, http.MethodGet, "/v1/jobs", nil, &jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

// CreateJob creates and starts a background or watch job via POST /v1/jobs.
func (c *Client) CreateJob(ctx context.Context, spec JobSpec) (Job, error) {
	var job Job
	if err := c.doJSON(ctx, http.MethodPost, "/v1/jobs", spec, &job); err != nil {
		return Job{}, err
	}
	return job, nil
}

// GetJob retrieves a single job by ID via GET /v1/jobs/{id}.
func (c *Client) GetJob(ctx context.Context, id string) (Job, error) {
	var job Job
	path := "/v1/jobs/" + url.PathEscape(id)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &job); err != nil {
		return Job{}, err
	}
	return job, nil
}

// CancelJob cancels a job by ID via DELETE /v1/jobs/{id}.
func (c *Client) CancelJob(ctx context.Context, id string) (Job, error) {
	var job Job
	path := "/v1/jobs/" + url.PathEscape(id)
	if err := c.doJSON(ctx, http.MethodDelete, path, nil, &job); err != nil {
		return Job{}, err
	}
	return job, nil
}

// Prompt retrieves formatted daemon status for shell prompt integration via GET /v1/prompt.
func (c *Client) Prompt(ctx context.Context) (PromptInfo, error) {
	var info PromptInfo
	if err := c.doJSON(ctx, http.MethodGet, "/v1/prompt", nil, &info); err != nil {
		return PromptInfo{}, err
	}
	return info, nil
}

// PromptStatus returns the formatted daemon prompt badge or "" when the socket
// is absent, unreachable, or fails to respond within 50ms.
func PromptStatus(sockPath string) string {
	sockPath = strings.TrimSpace(sockPath)
	if sockPath == "" {
		return ""
	}
	if _, err := os.Stat(sockPath); err != nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), promptStatusTimeout)
	defer cancel()

	client := newClient(sockPath, promptStatusTimeout, true)
	defer client.Close()

	info, err := client.Prompt(ctx)
	if err != nil {
		return ""
	}
	return info.Formatted
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	if ctx == nil {
		ctx = context.Background()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshaling request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, unixBaseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRequestBodyBytes))
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return parseHTTPError(resp.StatusCode, data)
	}
	if respBody == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, respBody); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}
	return nil
}

func parseHTTPError(status int, body []byte) error {
	var errPayload struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	if err := json.Unmarshal(body, &errPayload); err == nil && errPayload.Error != "" {
		msg = errPayload.Error
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	if status == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrJobNotFound, msg)
	}
	return fmt.Errorf("daemon HTTP %d: %s", status, msg)
}
