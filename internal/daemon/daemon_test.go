package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func tempSocketPath(t *testing.T) string {
	t.Helper()
	r := require.New(t)
	dir, err := os.MkdirTemp("/tmp", "askshd-*")
	r.NoError(err)
	t.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})
	return filepath.Join(dir, "d.sock")
}

func startTestServer(t *testing.T, opts Options) (*Server, *Client) {
	t.Helper()
	r := require.New(t)

	srv, err := NewServer(opts)
	r.NoError(err)

	ctx, cancel := context.WithCancel(t.Context())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ctx)
	}()

	client := NewClient(opts.SocketPath)
	t.Cleanup(func() {
		client.Close()
		cancel()
		r.NoError(srv.Close())
		r.NoError(<-serveErr)
	})
	return srv, client
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func TestServerHealthAndSocketLifecycle(t *testing.T) {
	r := require.New(t)
	sockPath := tempSocketPath(t)

	// Create a stale socket left behind by an exited process.
	addr, err := net.ResolveUnixAddr("unix", sockPath)
	r.NoError(err)
	uln, err := net.ListenUnix("unix", addr)
	r.NoError(err)
	uln.SetUnlinkOnClose(false)
	r.NoError(uln.Close())

	_, statErr := os.Lstat(sockPath)
	r.NoError(statErr)

	_, client := startTestServer(t, Options{SocketPath: sockPath})

	info, err := os.Lstat(sockPath)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), info.Mode().Perm())

	health, err := client.Health(t.Context())
	r.NoError(err)
	r.Equal("ok", health.Status)
	r.Equal(os.Getpid(), health.PID)

	// Starting a second server on the active socket must fail without removing it.
	_, err = NewServer(Options{SocketPath: sockPath})
	r.Error(err)

	healthAfter, err := client.Health(t.Context())
	r.NoError(err)
	r.Equal("ok", healthAfter.Status)
}

func TestServerTelemetry(t *testing.T) {
	cases := map[string]struct {
		rawBody    string
		payload    *TelemetryPayload
		cbErr      error
		wantErr    bool
		wantCmd    string
		wantCWD    string
		wantCalled bool
	}{
		"valid greendale telemetry": {
			payload: &TelemetryPayload{
				Shell:       "zsh",
				CWD:         "/greendale/study-room-f",
				VCSRoot:     "/greendale",
				Command:     "go test ./spanish101/...",
				StderrTail:  "",
				ContextJSON: `{"student":"Troy Barnes"}`,
				ExitCode:    0,
				DurationMS:  42,
			},
			wantCmd:    "go test ./spanish101/...",
			wantCWD:    "/greendale/study-room-f",
			wantCalled: true,
		},
		"callback error returns failure": {
			payload: &TelemetryPayload{
				Shell:    "bash",
				CWD:      "/greendale/dean-office",
				Command:  "make dalmatian-costume",
				ExitCode: 1,
			},
			cbErr:      errors.New("telemetry store locked"),
			wantErr:    true,
			wantCalled: true,
		},
		"invalid json returns bad request": {
			rawBody:    `{"shell":`,
			wantErr:    true,
			wantCalled: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			sockPath := tempSocketPath(t)

			var mu sync.Mutex
			var got TelemetryPayload
			var called bool

			_, client := startTestServer(t, Options{
				SocketPath: sockPath,
				OnTelemetry: func(p TelemetryPayload) error {
					mu.Lock()
					defer mu.Unlock()
					called = true
					got = p
					return tc.cbErr
				},
			})

			if tc.rawBody != "" {
				req, err := http.NewRequestWithContext(
					t.Context(),
					http.MethodPost,
					unixBaseURL+"/v1/telemetry",
					strings.NewReader(tc.rawBody),
				)
				r.NoError(err)
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.httpClient.Do(req)
				r.NoError(err)
				_ = resp.Body.Close()
				r.Equal(http.StatusBadRequest, resp.StatusCode)
				mu.Lock()
				r.Equal(tc.wantCalled, called)
				mu.Unlock()
				return
			}

			err := client.SendTelemetry(t.Context(), *tc.payload)
			if tc.wantErr {
				r.Error(err)
			} else {
				r.NoError(err)
			}

			mu.Lock()
			r.Equal(tc.wantCalled, called)
			if !tc.wantErr {
				r.Equal(tc.wantCmd, got.Command)
				r.Equal(tc.wantCWD, got.CWD)
				r.False(got.TS.IsZero())
			}
			mu.Unlock()
		})
	}
}

func TestBGJobLifecycleAndPersistence(t *testing.T) {
	r := require.New(t)
	sockPath := tempSocketPath(t)
	jobsDir := t.TempDir()

	srv, client := startTestServer(t, Options{
		SocketPath: sockPath,
		JobsDir:    jobsDir,
		RunBG: func(_ context.Context, job Job) (string, error) {
			if job.Prompt == "fail-senor-chang" {
				return "partial output", errors.New("keytar malfunction")
			}
			return "Troy and Abed in the morning: " + job.Prompt, nil
		},
	})

	doneJob, err := client.CreateJob(t.Context(), JobSpec{
		Kind:   JobBG,
		Prompt: "inspect Greendale HVAC",
	})
	r.NoError(err)
	r.NotEmpty(doneJob.ID)

	var fetched Job
	waitUntil(t, 2*time.Second, func() bool {
		j, err := client.GetJob(t.Context(), doneJob.ID)
		if err != nil {
			return false
		}
		fetched = j
		return j.Status == JobDone
	})
	r.Equal("Troy and Abed in the morning: inspect Greendale HVAC", fetched.Output)
	r.Empty(fetched.Error)

	failJob, err := client.CreateJob(t.Context(), JobSpec{
		Kind:   JobBG,
		Prompt: "fail-senor-chang",
	})
	r.NoError(err)

	waitUntil(t, 2*time.Second, func() bool {
		j, err := client.GetJob(t.Context(), failJob.ID)
		if err != nil {
			return false
		}
		fetched = j
		return j.Status == JobFailed
	})
	r.Equal("partial output", fetched.Output)
	r.Equal("keytar malfunction", fetched.Error)

	promptInfo, err := client.Prompt(t.Context())
	r.NoError(err)
	r.Equal(1, promptInfo.FailedJobs)
	r.Equal("[asksh: 1 alert]", promptInfo.Formatted)

	jobs, err := client.ListJobs(t.Context())
	r.NoError(err)
	r.Len(jobs, 2)

	// Shut down first server and restart with the same jobsDir to verify persistence.
	client.Close()
	r.NoError(srv.Close())

	sockPath2 := tempSocketPath(t)
	_, client2 := startTestServer(t, Options{
		SocketPath: sockPath2,
		JobsDir:    jobsDir,
	})

	reloaded, err := client2.ListJobs(t.Context())
	r.NoError(err)
	r.Len(reloaded, 2)

	reloadedFail, err := client2.GetJob(t.Context(), failJob.ID)
	r.NoError(err)
	r.Equal(JobFailed, reloadedFail.Status)
	r.Equal("keytar malfunction", reloadedFail.Error)
}

func TestWatchJobTransitionsAndDiagnosis(t *testing.T) {
	r := require.New(t)
	sockPath := tempSocketPath(t)
	workDir := t.TempDir()
	markerFile := filepath.Join(workDir, "pass-once")

	var diagCalls atomic.Int32
	var mu sync.Mutex
	var diagStdout, diagStderr string
	var diagExit int

	_, client := startTestServer(t, Options{
		SocketPath: sockPath,
		DiagnoseWatch: func(_ context.Context, _ Job, stdout, stderr string, exitCode int) (string, error) {
			diagCalls.Add(1)
			mu.Lock()
			diagStdout = stdout
			diagStderr = stderr
			diagExit = exitCode
			mu.Unlock()
			return fmt.Sprintf("Annie Edison diagnosed exit %d: %s", exitCode, stderr), nil
		},
	})

	// First run succeeds and touches marker; subsequent runs fail with exit 2.
	cmd := fmt.Sprintf(
		`if [ ! -f %q ]; then touch %q; echo "study room clear"; exit 0; fi; echo "air conditioner broken" >&2; exit 2`,
		markerFile, markerFile,
	)

	job, err := client.CreateJob(t.Context(), JobSpec{
		Kind:         JobWatch,
		Command:      cmd,
		WorkDir:      workDir,
		IntervalSecs: 1,
	})
	r.NoError(err)
	r.Equal(JobWatching, job.Status)

	waitUntil(t, 4*time.Second, func() bool {
		return diagCalls.Load() >= 1
	})

	// Wait until the store reflects the updated diagnosis after DiagnoseWatch returns.
	var updated Job
	waitUntil(t, 2*time.Second, func() bool {
		j, err := client.GetJob(t.Context(), job.ID)
		if err != nil {
			return false
		}
		updated = j
		return j.Diagnosis != "" && j.LastExitCode != nil && *j.LastExitCode == 2
	})

	r.Equal(JobWatching, updated.Status)
	r.Contains(updated.Diagnosis, "Annie Edison diagnosed exit 2")

	mu.Lock()
	r.Equal(2, diagExit)
	r.Empty(diagStdout)
	r.Contains(diagStderr, "air conditioner broken")
	mu.Unlock()

	promptInfo, err := client.Prompt(t.Context())
	r.NoError(err)
	r.Equal(1, promptInfo.WatchingJobs)
	r.Equal(1, promptInfo.FailedJobs)
	r.Equal("[asksh: 1 watch, 1 alert]", promptInfo.Formatted)

	// Verify DiagnoseFirstFailure triggers when the very first check fails.
	firstFailJob, err := client.CreateJob(t.Context(), JobSpec{
		Kind:                 JobWatch,
		Command:              `echo "Britta spilled coffee" >&2; exit 3`,
		WorkDir:              workDir,
		IntervalSecs:         1,
		DiagnoseFirstFailure: true,
	})
	r.NoError(err)

	waitUntil(t, 2*time.Second, func() bool {
		j, err := client.GetJob(t.Context(), firstFailJob.ID)
		if err != nil {
			return false
		}
		return j.Diagnosis != ""
	})
}

func TestCancelJobAndNotFound(t *testing.T) {
	r := require.New(t)
	sockPath := tempSocketPath(t)

	started := make(chan struct{})
	stopped := make(chan struct{})

	_, client := startTestServer(t, Options{
		SocketPath: sockPath,
		RunBG: func(ctx context.Context, _ Job) (string, error) {
			close(started)
			<-ctx.Done()
			close(stopped)
			return "", ctx.Err()
		},
	})

	bgJob, err := client.CreateJob(t.Context(), JobSpec{
		Kind:   JobBG,
		Prompt: "organize Greendale archives",
	})
	r.NoError(err)
	<-started

	watchJob, err := client.CreateJob(t.Context(), JobSpec{
		Kind:         JobWatch,
		Command:      "true",
		IntervalSecs: 1,
	})
	r.NoError(err)

	promptInfo, err := client.Prompt(t.Context())
	r.NoError(err)
	r.Equal(1, promptInfo.RunningJobs)
	r.Equal(1, promptInfo.WatchingJobs)
	r.Equal("[asksh: 1 bg, 1 watch]", promptInfo.Formatted)

	cancelledBG, err := client.CancelJob(t.Context(), bgJob.ID)
	r.NoError(err)
	r.Equal(JobCancelled, cancelledBG.Status)
	<-stopped

	cancelledWatch, err := client.CancelJob(t.Context(), watchJob.ID)
	r.NoError(err)
	r.Equal(JobCancelled, cancelledWatch.Status)

	promptAfter, err := client.Prompt(t.Context())
	r.NoError(err)
	r.Empty(promptAfter.Formatted)

	_, err = client.GetJob(t.Context(), "missing-jeff-winger")
	r.ErrorIs(err, ErrJobNotFound)

	_, err = client.CancelJob(t.Context(), "missing-jeff-winger")
	r.ErrorIs(err, ErrJobNotFound)
}

func TestPromptStatusFastFallback(t *testing.T) {
	cases := map[string]struct {
		setup   func(t *testing.T) string
		want    string
		maxTime time.Duration
	}{
		"missing socket returns empty immediately": {
			setup: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "absent.sock")
			},
			want:    "",
			maxTime: 20 * time.Millisecond,
		},
		"unresponsive socket times out within 50ms budget": {
			setup: func(t *testing.T) string {
				r := require.New(t)
				sockPath := tempSocketPath(t)
				ln, err := net.Listen("unix", sockPath)
				r.NoError(err)
				done := make(chan struct{})
				t.Cleanup(func() {
					close(done)
					_ = ln.Close()
				})
				go func() {
					for {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						go func(c net.Conn) {
							defer func() { _ = c.Close() }()
							select {
							case <-done:
							case <-time.After(250 * time.Millisecond):
							}
						}(conn)
					}
				}()
				return sockPath
			},
			want:    "",
			maxTime: 120 * time.Millisecond,
		},
		"live daemon returns formatted prompt": {
			setup: func(t *testing.T) string {
				r := require.New(t)
				sockPath := tempSocketPath(t)
				gate := make(chan struct{})
				t.Cleanup(func() { close(gate) })
				_, client := startTestServer(t, Options{
					SocketPath: sockPath,
					RunBG: func(ctx context.Context, _ Job) (string, error) {
						select {
						case <-gate:
							return "done", nil
						case <-ctx.Done():
							return "", ctx.Err()
						}
					},
				})
				_, err := client.CreateJob(t.Context(), JobSpec{
					Kind:   JobBG,
					Prompt: "paintball prep",
				})
				r.NoError(err)
				return sockPath
			},
			want:    "[asksh: 1 bg]",
			maxTime: 100 * time.Millisecond,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			sockPath := tc.setup(t)

			start := time.Now()
			got := PromptStatus(sockPath)
			elapsed := time.Since(start)

			r.Equal(tc.want, got)
			r.Less(elapsed, tc.maxTime)
		})
	}
}
