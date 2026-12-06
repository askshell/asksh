package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func setupGreendaleDir(t *testing.T) string {
	t.Helper()
	r := require.New(t)
	dir := t.TempDir()

	r.NoError(os.WriteFile(filepath.Join(dir, "troy.txt"), []byte("Troy Barnes\n"), 0o644))
	r.NoError(os.WriteFile(filepath.Join(dir, "abed.txt"), []byte("Abed Nadir\n"), 0o644))
	r.NoError(os.MkdirAll(filepath.Join(dir, "studyroom"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(dir, "studyroom", "roster.txt"), []byte("Annie Edison\nBritta Perry\n"), 0o644))

	// Excluded directories and symlinks must not be copied into the dry-run workspace.
	r.NoError(os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/greendale\n"), 0o644))
	r.NoError(os.MkdirAll(filepath.Join(dir, ".jj"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(dir, ".jj", "working_copy"), []byte("ignored\n"), 0o644))
	r.NoError(os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "index.js"), []byte("module.exports = {}\n"), 0o644))
	r.NoError(os.Symlink(filepath.Join(dir, "troy.txt"), filepath.Join(dir, "troy-link.txt")))

	return dir
}

func TestRunDryRunMutationsAndIsolation(t *testing.T) {
	r := require.New(t)
	workDir := setupGreendaleDir(t)

	cases := map[string]struct {
		command      string
		disableOSBox bool
		wantExitCode int
		wantModified []string
		wantStdout   string
		wantDegraded bool
		wantKind     string
	}{
		"create modify and delete without touching source": {
			command:      "printf 'Jeff Winger\\n' > jeff.txt && printf 'Troy \"Butt Soup\" Barnes\\n' > troy.txt && rm studyroom/roster.txt && printf 'cool cool cool\\n'",
			disableOSBox: true,
			wantExitCode: 0,
			wantModified: []string{"jeff.txt", "studyroom/roster.txt", "troy.txt"},
			wantStdout:   "cool cool cool\n",
			wantDegraded: true,
			wantKind:     sandboxKindTempdir,
		},
		"unchanged rewrite reports no modified files": {
			command:      "printf 'Troy Barnes\\n' > troy.txt",
			disableOSBox: true,
			wantExitCode: 0,
			wantModified: nil,
			wantDegraded: true,
			wantKind:     sandboxKindTempdir,
		},
		"excluded dirs and symlinks are not copied": {
			command:      "test ! -e .git && test ! -e .jj && test ! -e node_modules && test ! -e troy-link.txt && printf 'isolated\\n'",
			disableOSBox: true,
			wantExitCode: 0,
			wantModified: nil,
			wantStdout:   "isolated\n",
			wantDegraded: true,
			wantKind:     sandboxKindTempdir,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			res, err := RunDryRunWithOptions(context.Background(), tc.command, Options{
				WorkingDir:   workDir,
				UserShell:    "sh",
				DisableOSBox: tc.disableOSBox,
			})
			r.NoError(err)
			r.Equal(tc.command, res.Command)
			r.Equal(tc.wantExitCode, res.ExitCode)
			r.Equal(tc.wantModified, res.ModifiedFiles)
			r.Equal(tc.wantDegraded, res.Degraded)
			r.Equal(tc.wantKind, res.SandboxKind)
			if tc.wantStdout != "" {
				r.Equal(tc.wantStdout, res.Stdout)
			}
			r.GreaterOrEqual(res.Duration, time.Duration(0))
			if tc.wantDegraded {
				r.NotEmpty(res.Note)
			}
		})
	}

	// Verify the original working directory was never modified.
	troyData, err := os.ReadFile(filepath.Join(workDir, "troy.txt"))
	r.NoError(err)
	r.Equal("Troy Barnes\n", string(troyData))

	rosterData, err := os.ReadFile(filepath.Join(workDir, "studyroom", "roster.txt"))
	r.NoError(err)
	r.Equal("Annie Edison\nBritta Perry\n", string(rosterData))

	_, err = os.Stat(filepath.Join(workDir, "jeff.txt"))
	r.ErrorIs(err, os.ErrNotExist)
}

func TestRunDryRunDefaultEntryPoint(t *testing.T) {
	r := require.New(t)
	workDir := setupGreendaleDir(t)

	res, err := RunDryRun(context.Background(), "printf 'Greendale\\n' > dean.txt && cat troy.txt", workDir, "sh")
	r.NoError(err)
	r.Equal(0, res.ExitCode)
	r.Equal("Troy Barnes\n", res.Stdout)
	r.Equal([]string{"dean.txt"}, res.ModifiedFiles)

	_, err = os.Stat(filepath.Join(workDir, "dean.txt"))
	r.ErrorIs(err, os.ErrNotExist)
}

func TestRunDryRunExitCodesAndStreams(t *testing.T) {
	cases := map[string]struct {
		command      string
		wantExitCode int
		wantStdout   string
		wantStderr   string
	}{
		"non zero exit code": {
			command:      "printf 'out\\n'; printf 'err\\n' >&2; exit 42",
			wantExitCode: 42,
			wantStdout:   "out\n",
			wantStderr:   "err\n",
		},
		"empty working dir creates file": {
			command:      "printf 'Pierce Hawthorne\\n' > pierce.txt",
			wantExitCode: 0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			res, err := RunDryRunWithOptions(context.Background(), tc.command, Options{
				UserShell:    "sh",
				DisableOSBox: true,
			})
			r.NoError(err)
			r.Equal(tc.wantExitCode, res.ExitCode)
			if tc.wantStdout != "" {
				r.Equal(tc.wantStdout, res.Stdout)
			}
			if tc.wantStderr != "" {
				r.Equal(tc.wantStderr, res.Stderr)
			}
		})
	}
}

func TestRunDryRunTimeoutAndCancel(t *testing.T) {
	t.Run("timeout exceeded", func(t *testing.T) {
		r := require.New(t)
		res, err := RunDryRunWithOptions(context.Background(), "printf 'starting\\n'; sleep 10", Options{
			UserShell:    "sh",
			Timeout:      120 * time.Millisecond,
			DisableOSBox: true,
		})
		r.ErrorIs(err, context.DeadlineExceeded)
		r.Contains(res.Note, "timed out")
		r.Equal(sandboxKindTempdir, res.SandboxKind)
		r.True(res.Degraded)
	})

	t.Run("parent context cancelled", func(t *testing.T) {
		r := require.New(t)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)

		res, err := RunDryRunWithOptions(ctx, "sleep 10", Options{
			UserShell:    "sh",
			Timeout:      5 * time.Second,
			DisableOSBox: true,
		})
		r.ErrorIs(err, context.Canceled)
		r.Contains(res.Note, "interrupted")
	})
}

func TestRunDryRunValidationAndCopyCaps(t *testing.T) {
	t.Run("empty command errors", func(t *testing.T) {
		r := require.New(t)
		_, err := RunDryRunWithOptions(context.Background(), "   ", Options{})
		r.Error(err)
	})

	t.Run("missing working dir errors", func(t *testing.T) {
		r := require.New(t)
		_, err := RunDryRunWithOptions(context.Background(), "echo hi", Options{
			WorkingDir: filepath.Join(t.TempDir(), "missing"),
		})
		r.Error(err)
	})

	t.Run("copy file and byte caps", func(t *testing.T) {
		r := require.New(t)
		workDir := t.TempDir()
		for i := range 5 {
			r.NoError(os.WriteFile(filepath.Join(workDir, fmt.Sprintf("f%d.txt", i)), []byte("greendale"), 0o644))
		}
		r.NoError(os.WriteFile(filepath.Join(workDir, "large.bin"), make([]byte, 1024), 0o644))

		res, err := RunDryRunWithOptions(context.Background(), "ls -1 | wc -l | tr -d ' '", Options{
			WorkingDir:   workDir,
			UserShell:    "sh",
			DisableOSBox: true,
			MaxCopyFiles: 3,
			MaxCopyBytes: 100,
		})
		r.NoError(err)
		r.Equal(0, res.ExitCode)
		r.Equal("3\n", res.Stdout)
		r.Contains(res.Note, "capped")
	})
}

func TestSelectBackend(t *testing.T) {
	has := func(target string) func(string) (string, error) {
		return func(bin string) (string, error) {
			if bin == target {
				return "/usr/bin/" + bin, nil
			}
			return "", errors.New("not found")
		}
	}
	none := func(string) (string, error) { return "", errors.New("not found") }

	cases := map[string]struct {
		goos         string
		disableOSBox bool
		lookPath     func(string) (string, error)
		wantKind     string
		wantBin      string
		wantNote     string
	}{
		"darwin seatbelt available": {
			goos:     "darwin",
			lookPath: has("sandbox-exec"),
			wantKind: sandboxKindSeatbelt,
			wantBin:  "/usr/bin/sandbox-exec",
		},
		"darwin sandbox-exec missing": {
			goos:     "darwin",
			lookPath: none,
			wantKind: sandboxKindTempdir,
			wantNote: "sandbox-exec not found",
		},
		"linux bwrap available": {
			goos:     "linux",
			lookPath: has("bwrap"),
			wantKind: sandboxKindBwrap,
			wantBin:  "/usr/bin/bwrap",
		},
		"linux bwrap missing": {
			goos:     "linux",
			lookPath: none,
			wantKind: sandboxKindTempdir,
			wantNote: "bwrap not found",
		},
		"explicit disable overrides os box": {
			goos:         "darwin",
			disableOSBox: true,
			lookPath:     has("sandbox-exec"),
			wantKind:     sandboxKindTempdir,
			wantNote:     "OS sandbox disabled",
		},
		"unsupported os falls back to tempdir": {
			goos:     "windows",
			lookPath: none,
			wantKind: sandboxKindTempdir,
			wantNote: "no OS sandbox backend for windows",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			env := runtimeEnv{goos: tc.goos, lookPath: tc.lookPath}
			kind, bin, note := selectBackend(env, tc.disableOSBox)
			r.Equal(tc.wantKind, kind)
			r.Equal(tc.wantBin, bin)
			if tc.wantNote != "" {
				r.Contains(note, tc.wantNote)
			} else {
				r.Empty(note)
			}
		})
	}
}

func TestBuildProfilesAndArgs(t *testing.T) {
	t.Run("seatbelt profile restricts writes and denies network", func(t *testing.T) {
		r := require.New(t)
		prof := buildSeatbeltProfile(`/private/tmp/asksh-dryrun-"test"`)
		r.Contains(prof, "(version 1)")
		r.Contains(prof, "(deny network*)")
		r.Contains(prof, "(deny file-write*)")
		r.Contains(prof, `(allow file-write* (subpath "/private/tmp/asksh-dryrun-\"test\""))`)
		r.Contains(prof, `(allow file-write* (literal "/dev/null"))`)
	})

	t.Run("bwrap args bind temp dir writable and system dirs read only", func(t *testing.T) {
		r := require.New(t)
		env := runtimeEnv{
			stat: func(p string) (os.FileInfo, error) {
				switch p {
				case "/usr", "/bin", "/lib", "/lib64":
					return nil, nil
				default:
					return nil, os.ErrNotExist
				}
			},
			glob: func(pattern string) ([]string, error) {
				r.Equal("/lib*", pattern)
				return []string{"/lib64", "/lib"}, nil
			},
		}
		args := buildBwrapArgs("/tmp/asksh-dryrun-1", "sh", []string{"-c", "echo hi"}, env)
		joined := strings.Join(args, " ")
		r.Contains(joined, "--unshare-net")
		r.Contains(joined, "--ro-bind /usr /usr")
		r.Contains(joined, "--ro-bind /bin /bin")
		r.Contains(joined, "--ro-bind /lib /lib")
		r.Contains(joined, "--ro-bind /lib64 /lib64")
		r.Contains(joined, "--bind /tmp/asksh-dryrun-1 /tmp/asksh-dryrun-1")
		r.Equal([]string{"--", "sh", "-c", "echo hi"}, args[len(args)-4:])
	})
}

func TestNestedSandboxFallback(t *testing.T) {
	cases := map[string]struct {
		goos      string
		binName   string
		simStderr string
		simExit   int
		simErr    error
	}{
		"darwin nested sandbox_apply EPERM": {
			goos:      "darwin",
			binName:   "sandbox-exec",
			simStderr: "sandbox-exec: sandbox_apply: Operation not permitted\n",
			simExit:   71,
		},
		"linux bwrap userns EPERM": {
			goos:      "linux",
			binName:   "bwrap",
			simStderr: "bwrap: Creating new namespace failed: Operation not permitted\n",
			simExit:   1,
		},
		"os sandbox binary fails to start": {
			goos:    "darwin",
			binName: "sandbox-exec",
			simExit: -1,
			simErr:  errors.New("exec permission denied"),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var calls int
			env := runtimeEnv{
				goos: tc.goos,
				lookPath: func(bin string) (string, error) {
					if bin == tc.binName {
						return "/usr/bin/" + bin, nil
					}
					return "", errors.New("not found")
				},
				stat: os.Stat,
				glob: func(string) ([]string, error) { return nil, nil },
				runCmd: func(_ context.Context, dir, bin string, _ []string) (cmdOutcome, error) {
					calls++
					if calls == 1 {
						r.Equal("/usr/bin/"+tc.binName, bin)
						return cmdOutcome{exitCode: tc.simExit, stderr: tc.simStderr}, tc.simErr
					}
					r.Equal("sh", bin)
					r.NoError(os.WriteFile(filepath.Join(dir, "fallback.txt"), []byte("ok\n"), 0o644))
					return cmdOutcome{exitCode: 0, stdout: "fallback ok\n"}, nil
				},
			}

			res, err := runDryRunWithEnv(context.Background(), "echo fallback ok > fallback.txt", Options{UserShell: "sh"}, env)
			r.NoError(err)
			r.Equal(2, calls)
			r.Equal(sandboxKindTempdir, res.SandboxKind)
			r.True(res.Degraded)
			r.Contains(res.Note, "fell back to isolated temp directory")
			r.Equal("fallback ok\n", res.Stdout)
			r.Equal([]string{"fallback.txt"}, res.ModifiedFiles)
		})
	}
}

func TestCappedBuffer(t *testing.T) {
	r := require.New(t)
	cb := newCappedBuffer(10)
	_, err := cb.Write([]byte("12345"))
	r.NoError(err)
	_, err = cb.Write([]byte("67890abcdef"))
	r.NoError(err)
	r.Equal("1234567890\n... [output truncated]", cb.String())
}

func TestDarwinSeatbeltBlocksOutsideWrites(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only Seatbelt test")
	}

	r := require.New(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "dean-pelton.txt")

	res, err := RunDryRun(
		context.Background(),
		fmt.Sprintf("printf 'inside\\n' > local.txt && printf 'outside\\n' > %q", outsideFile),
		"",
		"sh",
	)
	r.NoError(err)
	if res.Degraded {
		t.Skipf("Seatbelt degraded in this runner environment: %s", res.Note)
	}

	r.Equal(sandboxKindSeatbelt, res.SandboxKind)
	r.NotEqual(0, res.ExitCode)
	r.Contains(res.Stderr, "Operation not permitted")
	r.Equal([]string{"local.txt"}, res.ModifiedFiles)

	_, err = os.Stat(outsideFile)
	r.ErrorIs(err, os.ErrNotExist)
}
