// Package daemon implements the local askshd background daemon, Unix-socket
// HTTP server and client, and persisted background/watch job manager.
package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultWatchIntervalSecs = 5
	maxJobOutputBytes        = 64 * 1024
	commandWaitDelay         = 500 * time.Millisecond
)

var (
	// ErrJobNotFound indicates no job exists with the requested ID.
	ErrJobNotFound = errors.New("job not found")
	// ErrInvalidJobSpec indicates an invalid job creation specification.
	ErrInvalidJobSpec = errors.New("invalid job spec")
)

// JobKind identifies the execution mode of a daemon job.
type JobKind string

const (
	// JobBG runs a one-shot background task via RunBG.
	JobBG JobKind = "bg"
	// JobWatch polls a command periodically and diagnoses failures.
	JobWatch JobKind = "watch"
)

// JobStatus represents the lifecycle state of a job.
type JobStatus string

const (
	// JobPending indicates the job was created and has not started yet.
	JobPending JobStatus = "pending"
	// JobRunning indicates a background job is currently executing.
	JobRunning JobStatus = "running"
	// JobWatching indicates a watch job is actively polling on its interval.
	JobWatching JobStatus = "watching"
	// JobDone indicates a background job completed without error.
	JobDone JobStatus = "done"
	// JobFailed indicates a background job failed with an error.
	JobFailed JobStatus = "failed"
	// JobCancelled indicates a job was cancelled by request.
	JobCancelled JobStatus = "cancelled"
)

// Job represents a persisted background or watch job managed by the daemon.
type Job struct {
	ID                   string    `json:"id"`
	Kind                 JobKind   `json:"kind"`
	Prompt               string    `json:"prompt,omitempty"`
	Command              string    `json:"command,omitempty"`
	WorkDir              string    `json:"work_dir,omitempty"`
	TargetURI            string    `json:"target_uri,omitempty"`
	Status               JobStatus `json:"status"`
	IntervalSecs         int       `json:"interval_secs,omitempty"`
	DiagnoseFirstFailure bool      `json:"diagnose_first_failure,omitempty"`
	LastExitCode         *int      `json:"last_exit_code,omitempty"`
	Output               string    `json:"output,omitempty"`
	Diagnosis            string    `json:"diagnosis,omitempty"`
	Error                string    `json:"error,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// JobSpec defines the parameters for creating a new job.
type JobSpec struct {
	Kind                 JobKind `json:"kind"`
	Prompt               string  `json:"prompt,omitempty"`
	Command              string  `json:"command,omitempty"`
	WorkDir              string  `json:"work_dir,omitempty"`
	TargetURI            string  `json:"target_uri,omitempty"`
	IntervalSecs         int     `json:"interval_secs,omitempty"`
	DiagnoseFirstFailure bool    `json:"diagnose_first_failure,omitempty"`
}

// JobStore provides thread-safe, atomically persisted job storage.
type JobStore struct {
	mu      sync.RWMutex
	jobsDir string
	jobs    map[string]Job
}

// NewJobStore creates a JobStore backed by jobsDir. When jobsDir is empty,
// jobs are stored in memory only. Existing *.json job files in jobsDir are loaded.
func NewJobStore(jobsDir string) (*JobStore, error) {
	store := &JobStore{
		jobsDir: strings.TrimSpace(jobsDir),
		jobs:    make(map[string]Job),
	}
	if store.jobsDir == "" {
		return store, nil
	}
	if err := os.MkdirAll(store.jobsDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating jobs dir: %w", err)
	}
	if err := store.loadFromDisk(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *JobStore) loadFromDisk() error {
	entries, err := os.ReadDir(s.jobsDir)
	if err != nil {
		return fmt.Errorf("reading jobs dir: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.jobsDir, name))
		if err != nil {
			return fmt.Errorf("reading job file %s: %w", name, err)
		}
		var job Job
		if err := json.Unmarshal(data, &job); err != nil {
			return fmt.Errorf("parsing job file %s: %w", name, err)
		}
		if job.ID == "" {
			continue
		}
		s.jobs[job.ID] = cloneJob(job)
	}
	return nil
}

// Save writes job to the store and atomically persists it to disk when configured.
func (s *JobStore) Save(job Job) error {
	if err := validateJobID(job.ID); err != nil {
		return err
	}
	cloned := cloneJob(job)

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.persistLocked(cloned); err != nil {
		return err
	}
	s.jobs[cloned.ID] = cloned
	return nil
}

// Get returns a snapshot of the job with id and whether it exists.
func (s *JobStore) Get(id string) (Job, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	job, ok := s.jobs[id]
	if !ok {
		return Job{}, false
	}
	return cloneJob(job), true
}

// List returns snapshots of all stored jobs ordered by creation time and ID.
func (s *JobStore) List() []Job {
	s.mu.RLock()
	out := make([]Job, 0, len(s.jobs))
	for _, job := range s.jobs {
		out = append(out, cloneJob(job))
	}
	s.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Update atomically reads, transforms, and persists the job with id.
func (s *JobStore) Update(id string, fn func(*Job)) (Job, error) {
	if err := validateJobID(id); err != nil {
		return Job{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing, ok := s.jobs[id]
	if !ok {
		return Job{}, ErrJobNotFound
	}
	updated := cloneJob(existing)
	fn(&updated)
	updated.UpdatedAt = time.Now().UTC()
	if err := s.persistLocked(updated); err != nil {
		return Job{}, err
	}
	s.jobs[id] = cloneJob(updated)
	return updated, nil
}

func (s *JobStore) persistLocked(job Job) error {
	if s.jobsDir == "" {
		return nil
	}
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling job %s: %w", job.ID, err)
	}
	data = append(data, '\n')

	targetPath := filepath.Join(s.jobsDir, job.ID+".json")
	return writeFileAtomic(targetPath, data, 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".job-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp job file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp job file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temp job file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp job file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("renaming job file: %w", err)
	}
	cleanup = false
	return nil
}

func validateJobID(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("%w: invalid job id %q", ErrInvalidJobSpec, id)
	}
	return nil
}

func cloneJob(job Job) Job {
	if job.LastExitCode != nil {
		code := *job.LastExitCode
		job.LastExitCode = &code
	}
	return job
}

// JobRunner executes background and watch jobs and persists state transitions.
type JobRunner struct {
	Store                *JobStore
	RunBG                func(ctx context.Context, job Job) (string, error)
	DiagnoseWatch        func(ctx context.Context, job Job, stdout, stderr string, exitCode int) (string, error)
	DiagnoseFirstFailure bool

	mu       sync.Mutex
	cancels  map[string]context.CancelFunc
	wg       sync.WaitGroup
	shutting atomic.Bool
}

// NewJobRunner constructs a JobRunner with the given store and execution callbacks.
func NewJobRunner(
	store *JobStore,
	runBG func(ctx context.Context, job Job) (string, error),
	diagnoseWatch func(ctx context.Context, job Job, stdout, stderr string, exitCode int) (string, error),
) *JobRunner {
	return &JobRunner{
		Store:         store,
		RunBG:         runBG,
		DiagnoseWatch: diagnoseWatch,
		cancels:       make(map[string]context.CancelFunc),
	}
}

// Start validates spec, persists a new job, and begins executing it asynchronously.
func (r *JobRunner) Start(ctx context.Context, spec JobSpec) (Job, error) {
	if r.shutting.Load() {
		return Job{}, errors.New("job runner is shutting down")
	}
	normalized, err := normalizeJobSpec(spec)
	if err != nil {
		return Job{}, err
	}
	if err := r.ensureStore(); err != nil {
		return Job{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	now := time.Now().UTC()
	job := Job{
		ID:                   newJobID(),
		Kind:                 normalized.Kind,
		Prompt:               normalized.Prompt,
		Command:              normalized.Command,
		WorkDir:              normalized.WorkDir,
		TargetURI:            normalized.TargetURI,
		Status:               JobPending,
		IntervalSecs:         normalized.IntervalSecs,
		DiagnoseFirstFailure: normalized.DiagnoseFirstFailure,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := r.Store.Save(job); err != nil {
		return Job{}, err
	}

	jobCtx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	if r.cancels == nil {
		r.cancels = make(map[string]context.CancelFunc)
	}
	r.cancels[job.ID] = cancel
	r.mu.Unlock()

	activeStatus := JobRunning
	if job.Kind == JobWatch {
		activeStatus = JobWatching
	}
	started, err := r.Store.Update(job.ID, func(j *Job) {
		j.Status = activeStatus
	})
	if err != nil {
		cancel()
		r.removeCancel(job.ID)
		return Job{}, err
	}

	r.wg.Add(1)
	switch started.Kind {
	case JobBG:
		go r.runBG(jobCtx, started)
	case JobWatch:
		go r.runWatch(jobCtx, started)
	}
	return started, nil
}

// Cancel stops an active job and marks it as cancelled.
func (r *JobRunner) Cancel(id string) (Job, error) {
	if err := r.ensureStore(); err != nil {
		return Job{}, err
	}

	r.mu.Lock()
	cancel, ok := r.cancels[id]
	if ok {
		delete(r.cancels, id)
	}
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	return r.Store.Update(id, func(j *Job) {
		if !isTerminalStatus(j.Status) {
			j.Status = JobCancelled
		}
	})
}

// Shutdown stops launching new jobs, signals active jobs to stop, and waits for them to exit.
func (r *JobRunner) Shutdown() {
	r.shutting.Store(true)

	r.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(r.cancels))
	for id, cancel := range r.cancels {
		cancels = append(cancels, cancel)
		delete(r.cancels, id)
	}
	r.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	r.wg.Wait()
}

func (r *JobRunner) ensureStore() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.Store != nil {
		return nil
	}
	store, err := NewJobStore("")
	if err != nil {
		return err
	}
	r.Store = store
	return nil
}

func (r *JobRunner) removeCancel(id string) {
	r.mu.Lock()
	delete(r.cancels, id)
	r.mu.Unlock()
}

func (r *JobRunner) runBG(ctx context.Context, job Job) {
	defer r.wg.Done()
	defer r.removeCancel(job.ID)

	var out string
	var err error
	switch {
	case r.RunBG != nil:
		out, err = r.RunBG(ctx, job)
	case strings.TrimSpace(job.Command) != "":
		stdout, stderr, exitCode, execErr := runShellCommand(ctx, job.Command, job.WorkDir)
		out = combineOutput(stdout, stderr)
		if execErr != nil {
			err = execErr
		} else if exitCode != 0 {
			err = fmt.Errorf("command exited with status %d", exitCode)
		}
	default:
		err = errors.New("background runner not configured")
	}

	if r.shutting.Load() && ctx.Err() != nil {
		return
	}

	_, _ = r.Store.Update(job.ID, func(j *Job) {
		if j.Status == JobCancelled {
			return
		}
		if out != "" {
			j.Output = out
		}
		if err != nil {
			j.Status = JobFailed
			j.Error = err.Error()
			return
		}
		j.Status = JobDone
		j.Error = ""
	})
}

func (r *JobRunner) runWatch(ctx context.Context, job Job) {
	defer r.wg.Done()
	defer r.removeCancel(job.ID)

	secs := job.IntervalSecs
	if secs <= 0 {
		secs = defaultWatchIntervalSecs
	}
	ticker := time.NewTicker(time.Duration(secs) * time.Second)
	defer ticker.Stop()

	for {
		if !r.watchTick(ctx, job.ID) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *JobRunner) watchTick(ctx context.Context, jobID string) bool {
	if ctx.Err() != nil {
		return false
	}
	job, ok := r.Store.Get(jobID)
	if !ok || job.Status == JobCancelled {
		return false
	}

	stdout, stderr, exitCode, execErr := runShellCommand(ctx, job.Command, job.WorkDir)
	if ctx.Err() != nil {
		return false
	}

	prev := job.LastExitCode
	transitioned := prev != nil && *prev == 0 && exitCode != 0
	firstFailure := prev == nil && exitCode != 0 && (job.DiagnoseFirstFailure || r.DiagnoseFirstFailure)

	var diag string
	var diagErr error
	if (transitioned || firstFailure) && r.DiagnoseWatch != nil {
		diag, diagErr = r.DiagnoseWatch(ctx, job, stdout, stderr, exitCode)
		if ctx.Err() != nil {
			return false
		}
	}

	_, err := r.Store.Update(jobID, func(j *Job) {
		if j.Status == JobCancelled {
			return
		}
		code := exitCode
		j.LastExitCode = &code
		j.Output = combineOutput(stdout, stderr)

		switch {
		case execErr != nil && exitCode < 0:
			j.Error = execErr.Error()
		case diagErr != nil:
			j.Error = diagErr.Error()
		case exitCode == 0:
			j.Error = ""
		}

		if diag != "" {
			if j.Diagnosis != "" {
				j.Diagnosis += "\n\n"
			}
			j.Diagnosis += diag
		}
	})
	return err == nil
}

func normalizeJobSpec(spec JobSpec) (JobSpec, error) {
	switch spec.Kind {
	case JobBG:
		if strings.TrimSpace(spec.Prompt) == "" && strings.TrimSpace(spec.Command) == "" {
			return JobSpec{}, fmt.Errorf("%w: bg job requires prompt or command", ErrInvalidJobSpec)
		}
		return spec, nil
	case JobWatch:
		if strings.TrimSpace(spec.Command) == "" {
			return JobSpec{}, fmt.Errorf("%w: watch job requires command", ErrInvalidJobSpec)
		}
		if spec.IntervalSecs <= 0 {
			spec.IntervalSecs = defaultWatchIntervalSecs
		}
		return spec, nil
	default:
		return JobSpec{}, fmt.Errorf("%w: unsupported job kind %q", ErrInvalidJobSpec, spec.Kind)
	}
}

func isTerminalStatus(status JobStatus) bool {
	switch status {
	case JobDone, JobFailed, JobCancelled:
		return true
	default:
		return false
	}
}

func newJobID() string {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return "job-" + hex.EncodeToString(raw[:])
}

func runShellCommand(ctx context.Context, command, workDir string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.WaitDelay = commandWaitDelay
	if strings.TrimSpace(workDir) != "" {
		cmd.Dir = workDir
	}

	stdoutBuf := &limitedBuffer{max: maxJobOutputBytes}
	stderrBuf := &limitedBuffer{max: maxJobOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	if err == nil {
		return stdoutBuf.String(), stderrBuf.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdoutBuf.String(), stderrBuf.String(), exitErr.ExitCode(), err
	}
	return stdoutBuf.String(), stderrBuf.String(), -1, err
}

func combineOutput(stdout, stderr string) string {
	switch {
	case stdout != "" && stderr != "":
		return strings.TrimRight(stdout, "\n") + "\n" + stderr
	case stdout != "":
		return stdout
	default:
		return stderr
	}
}

type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.max <= 0 {
		return len(p), nil
	}
	remaining := l.max - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = l.buf.Write(p[:remaining])
		l.truncated = true
		return len(p), nil
	}
	_, _ = l.buf.Write(p)
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	if !l.truncated {
		return l.buf.String()
	}
	return l.buf.String() + "\n...[truncated]"
}
