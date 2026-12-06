package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	maxRequestBodyBytes    = 1 << 20
	socketProbeTimeout     = 200 * time.Millisecond
	gracefulShutdownWindow = 2 * time.Second
)

// TelemetryPayload represents a shell command event posted by shell hooks.
type TelemetryPayload struct {
	Shell       string    `json:"shell"`
	CWD         string    `json:"cwd"`
	VCSRoot     string    `json:"vcs_root"`
	Command     string    `json:"command"`
	StderrTail  string    `json:"stderr_tail,omitempty"`
	ContextJSON string    `json:"context_json,omitempty"`
	ExitCode    int       `json:"exit_code"`
	DurationMS  int64     `json:"duration_ms"`
	TS          time.Time `json:"ts"`
}

// PromptInfo summarizes active and failed daemon jobs for prompt integration.
type PromptInfo struct {
	RunningJobs  int    `json:"running_jobs"`
	WatchingJobs int    `json:"watching_jobs"`
	FailedJobs   int    `json:"failed_jobs"`
	Formatted    string `json:"formatted"`
}

// HealthResponse describes the health status returned by GET /v1/health.
type HealthResponse struct {
	Status string `json:"status"`
	PID    int    `json:"pid"`
}

// Options configures a daemon Server instance.
type Options struct {
	SocketPath           string
	JobsDir              string
	OnTelemetry          func(TelemetryPayload) error
	RunBG                func(context.Context, Job) (string, error)
	DiagnoseWatch        func(context.Context, Job, string, string, int) (string, error)
	DiagnoseFirstFailure bool
}

// Server exposes askshd HTTP endpoints over a Unix domain socket.
type Server struct {
	socketPath  string
	onTelemetry func(TelemetryPayload) error
	store       *JobStore
	runner      *JobRunner
	ln          net.Listener
	httpSrv     *http.Server

	jobCtx    context.Context
	jobCancel context.CancelFunc

	closeOnce sync.Once
	closeErr  error
	closedCh  chan struct{}
}

// NewServer binds the Unix domain socket and prepares the askshd HTTP server.
func NewServer(opts Options) (*Server, error) {
	sockPath := strings.TrimSpace(opts.SocketPath)
	if sockPath == "" {
		return nil, errors.New("socket path is required")
	}

	store, err := NewJobStore(opts.JobsDir)
	if err != nil {
		return nil, err
	}

	runner := NewJobRunner(store, opts.RunBG, opts.DiagnoseWatch)
	runner.DiagnoseFirstFailure = opts.DiagnoseFirstFailure

	ln, err := bindUnixSocket(sockPath)
	if err != nil {
		return nil, err
	}

	jobCtx, jobCancel := context.WithCancel(context.Background())
	srv := &Server{
		socketPath:  sockPath,
		onTelemetry: opts.OnTelemetry,
		store:       store,
		runner:      runner,
		ln:          ln,
		jobCtx:      jobCtx,
		jobCancel:   jobCancel,
		closedCh:    make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", srv.handleHealth)
	mux.HandleFunc("POST /v1/telemetry", srv.handleTelemetry)
	mux.HandleFunc("GET /v1/jobs", srv.handleListJobs)
	mux.HandleFunc("POST /v1/jobs", srv.handleCreateJob)
	mux.HandleFunc("GET /v1/jobs/{id}", srv.handleGetJob)
	mux.HandleFunc("DELETE /v1/jobs/{id}", srv.handleDeleteJob)
	mux.HandleFunc("GET /v1/prompt", srv.handlePrompt)

	srv.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return srv, nil
}

// Serve runs the HTTP server until ctx is cancelled or Close is called.
func (s *Server) Serve(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	stopWatch := make(chan struct{})
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-stopWatch:
		}
	}()

	err := s.httpSrv.Serve(s.ln)
	close(stopWatch)
	watchWG.Wait()

	if errors.Is(err, http.ErrServerClosed) {
		<-s.closedCh
		return nil
	}
	_ = s.Close()
	return err
}

// Close gracefully shuts down HTTP handling, waits for running jobs, and removes the socket.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		defer close(s.closedCh)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), gracefulShutdownWindow)
		defer cancel()

		var errs []error
		if s.httpSrv != nil {
			if err := s.httpSrv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, err)
			}
		}
		if s.ln != nil {
			if err := s.ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				errs = append(errs, err)
			}
		}

		s.jobCancel()
		if s.runner != nil {
			s.runner.Shutdown()
		}

		if s.socketPath != "" {
			if err := os.Remove(s.socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// SocketPath returns the bound Unix domain socket path.
func (s *Server) SocketPath() string {
	return s.socketPath
}

func bindUnixSocket(sockPath string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating socket parent dir: %w", err)
	}

	info, err := os.Lstat(sockPath)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("path %s exists and is not a Unix socket", sockPath)
		}
		conn, dialErr := net.DialTimeout("unix", sockPath, socketProbeTimeout)
		if dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("daemon socket %s is already active", sockPath)
		}
		if rmErr := os.Remove(sockPath); rmErr != nil {
			return nil, fmt.Errorf("removing stale socket %s: %w", sockPath, rmErr)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("checking socket %s: %w", sockPath, err)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listening on %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("setting socket permissions on %s: %w", sockPath, err)
	}
	return ln, nil
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, HealthResponse{
		Status: "ok",
		PID:    os.Getpid(),
	})
}

func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	var payload TelemetryPayload
	if err := decodeJSONBody(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if payload.TS.IsZero() {
		payload.TS = time.Now().UTC()
	}
	if s.onTelemetry != nil {
		if err := s.onTelemetry(payload); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleListJobs(w http.ResponseWriter, _ *http.Request) {
	jobs := s.store.List()
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var spec JobSpec
	if err := decodeJSONBody(r, &spec); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	job, err := s.runner.Start(s.jobCtx, spec)
	if err != nil {
		if errors.Is(err, ErrInvalidJobSpec) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, ok := s.store.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, ErrJobNotFound.Error())
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, err := s.runner.Cancel(id)
	if err != nil {
		if errors.Is(err, ErrJobNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if errors.Is(err, ErrInvalidJobSpec) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handlePrompt(w http.ResponseWriter, _ *http.Request) {
	info := computePromptInfo(s.store.List())
	writeJSON(w, http.StatusOK, info)
}

func computePromptInfo(jobs []Job) PromptInfo {
	var info PromptInfo
	for _, job := range jobs {
		switch job.Status {
		case JobPending, JobRunning:
			info.RunningJobs++
		case JobWatching:
			info.WatchingJobs++
			if job.LastExitCode != nil && *job.LastExitCode != 0 {
				info.FailedJobs++
			}
		case JobFailed:
			info.FailedJobs++
		}
	}

	var parts []string
	if info.RunningJobs > 0 {
		parts = append(parts, fmt.Sprintf("%d bg", info.RunningJobs))
	}
	if info.WatchingJobs > 0 {
		parts = append(parts, fmt.Sprintf("%d watch", info.WatchingJobs))
	}
	switch {
	case info.FailedJobs == 1:
		parts = append(parts, "1 alert")
	case info.FailedJobs > 1:
		parts = append(parts, fmt.Sprintf("%d alerts", info.FailedJobs))
	}
	if len(parts) > 0 {
		info.Formatted = "[asksh: " + strings.Join(parts, ", ") + "]"
	}
	return info
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer func() {
		_ = r.Body.Close()
	}()
	limited := io.LimitReader(r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON payload: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
