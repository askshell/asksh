package target

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rselbach/asksh/internal/tools"
)

func TestParseTarget(t *testing.T) {
	cases := map[string]struct {
		uri      string
		wantKind Kind
		wantURI  string
		wantEnv  string
		wantErr  bool
	}{
		"empty defaults to local": {
			uri:      "",
			wantKind: KindLocal,
			wantURI:  "local",
		},
		"explicit local": {
			uri:      "local",
			wantKind: KindLocal,
			wantURI:  "local",
		},
		"local with env": {
			uri:      "local?env=prod",
			wantKind: KindLocal,
			wantURI:  "local?env=prod",
			wantEnv:  "prod",
		},
		"ssh host only": {
			uri:      "ssh://greendale.edu",
			wantKind: KindSSH,
			wantURI:  "ssh://greendale.edu",
		},
		"ssh user host port and env": {
			uri:      "ssh://troy@greendale.edu:2222?env=prod",
			wantKind: KindSSH,
			wantURI:  "ssh://troy@greendale.edu:2222?env=prod",
			wantEnv:  "prod",
		},
		"ssh ipv6 host and port": {
			uri:      "ssh://[::1]:2222",
			wantKind: KindSSH,
			wantURI:  "ssh://[::1]:2222",
		},
		"docker container with env": {
			uri:      "docker://study-room-db?env=staging",
			wantKind: KindDocker,
			wantURI:  "docker://study-room-db?env=staging",
			wantEnv:  "staging",
		},
		"k8s namespace and pod": {
			uri:      "k8s://greendale/troy-pod",
			wantKind: KindK8s,
			wantURI:  "k8s://greendale/troy-pod",
		},
		"k8s namespace pod container and env": {
			uri:      "k8s://greendale/troy-pod/abed-ctr?env=prod",
			wantKind: KindK8s,
			wantURI:  "k8s://greendale/troy-pod/abed-ctr?env=prod",
			wantEnv:  "prod",
		},
		"unsupported scheme": {
			uri:     "http://greendale.edu",
			wantErr: true,
		},
		"local with path": {
			uri:     "local/study-room",
			wantErr: true,
		},
		"local with scheme": {
			uri:     "local://greendale",
			wantErr: true,
		},
		"unsupported query param": {
			uri:     "local?dean=pelton",
			wantErr: true,
		},
		"empty env query param": {
			uri:     "local?env=",
			wantErr: true,
		},
		"duplicate env query param": {
			uri:     "local?env=dev&env=prod",
			wantErr: true,
		},
		"ssh missing host": {
			uri:     "ssh://",
			wantErr: true,
		},
		"ssh empty username": {
			uri:     "ssh://@greendale.edu",
			wantErr: true,
		},
		"ssh password rejected": {
			uri:     "ssh://troy:paintball@greendale.edu",
			wantErr: true,
		},
		"ssh port zero": {
			uri:     "ssh://greendale.edu:0",
			wantErr: true,
		},
		"ssh port out of range": {
			uri:     "ssh://greendale.edu:70000",
			wantErr: true,
		},
		"ssh non-numeric port": {
			uri:     "ssh://greendale.edu:abc",
			wantErr: true,
		},
		"ssh unexpected path": {
			uri:     "ssh://greendale.edu/cafeteria",
			wantErr: true,
		},
		"docker missing container": {
			uri:     "docker://",
			wantErr: true,
		},
		"docker userinfo rejected": {
			uri:     "docker://abed@study-room",
			wantErr: true,
		},
		"docker unexpected path": {
			uri:     "docker://study-room/extra",
			wantErr: true,
		},
		"k8s missing pod": {
			uri:     "k8s://greendale",
			wantErr: true,
		},
		"k8s trailing slash": {
			uri:     "k8s://greendale/troy-pod/",
			wantErr: true,
		},
		"k8s too many path segments": {
			uri:     "k8s://greendale/troy-pod/abed-ctr/annie",
			wantErr: true,
		},
		"k8s userinfo rejected": {
			uri:     "k8s://troy@greendale/troy-pod",
			wantErr: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := ParseTarget(tc.uri)
			if tc.wantErr {
				r.Error(err)
				r.Nil(got)
				return
			}
			r.NoError(err)
			r.NotNil(got)
			r.Equal(tc.wantKind, got.Kind())
			r.Equal(tc.wantURI, got.URI())
			r.Equal(tc.wantEnv, got.Env())
		})
	}
}

func TestLocalTarget(t *testing.T) {
	r := require.New(t)

	tgt, err := ParseTarget("local?env=prod")
	r.NoError(err)
	r.Equal(KindLocal, tgt.Kind())
	r.Equal("local?env=prod", tgt.URI())
	r.Equal("prod", tgt.Env())

	dir := t.TempDir()
	notePath := filepath.Join(dir, "roster.txt")

	// Write new file.
	w1 := tgt.WriteFile(context.Background(), notePath, "Troy Barnes\nAbed Nadir\n", false)
	r.False(w1.IsError)
	r.Contains(w1.Content, "Created")

	// Existing file without overwrite fails.
	w2 := tgt.WriteFile(context.Background(), notePath, "Britta Perry\n", false)
	r.True(w2.IsError)
	r.Contains(w2.Content, "already exists")

	// Read file records freshness, allowing subsequent overwrite.
	rd := tgt.ReadFile(context.Background(), notePath, 0, 10)
	r.False(rd.IsError)
	r.Equal("1\tTroy Barnes\n2\tAbed Nadir", rd.Content)

	w3 := tgt.WriteFile(context.Background(), notePath, "Annie Edison\n", true)
	r.False(w3.IsError)
	r.Contains(w3.Content, "Overwrote")

	// Directory read returns entries.
	dirOut := tgt.ReadFile(context.Background(), dir, 0, 10)
	r.False(dirOut.IsError)
	r.Contains(dirOut.Content, "Directory contents:")
	r.Contains(dirOut.Content, "roster.txt")

	// Exec runs command in directory.
	execOut := tgt.Exec(context.Background(), tools.ShellCall{
		Command:     "printf 'Six seasons and a movie\\n'",
		Dir:         dir,
		Shell:       "sh",
		TimeoutSecs: 5,
	}, nil)
	r.False(execOut.IsError)
	r.NotNil(execOut.ExitCode)
	r.Equal(0, *execOut.ExitCode)
	r.Contains(execOut.Content, "Six seasons and a movie")
}

func TestSSHTarget(t *testing.T) {
	cases := map[string]struct {
		target       *SSHTarget
		call         tools.ShellCall
		runnerStdout string
		runnerStderr string
		runnerCode   int
		runnerErr    error
		wantArgs     []string
		wantErr      bool
		wantCode     *int
		wantSubstr   []string
	}{
		"basic host exec with quoting": {
			target: &SSHTarget{Host: "greendale.edu"},
			call: tools.ShellCall{
				Command: "echo 'Troy & Abed'",
			},
			runnerStdout: "Troy & Abed\n",
			wantArgs: []string{
				"-o", "BatchMode=yes",
				"greendale.edu",
				`sh -c 'echo '\''Troy & Abed'\'''`,
			},
			wantCode:   intPtr(0),
			wantSubstr: []string{"Exit code: 0", "Troy & Abed"},
		},
		"user port dir and custom shell": {
			target: &SSHTarget{User: "troy", Host: "greendale.edu", Port: 2222, EnvName: "prod"},
			call: tools.ShellCall{
				Command: "pwd",
				Dir:     "/srv/study room",
				Shell:   "/bin/bash",
			},
			runnerStdout: "/srv/study room\n",
			wantArgs: []string{
				"-o", "BatchMode=yes",
				"-p", "2222",
				"troy@greendale.edu",
				"sh -c 'cd '\\''/srv/study room'\\'' || exit $?\n'\\''/bin/bash'\\'' -c '\\''pwd'\\'''",
			},
			wantCode:   intPtr(0),
			wantSubstr: []string{"/srv/study room"},
		},
		"non-zero remote exit code": {
			target:       &SSHTarget{Host: "greendale.edu"},
			call:         tools.ShellCall{Command: "false"},
			runnerStderr: "paintball failed\n",
			runnerCode:   2,
			wantArgs: []string{
				"-o", "BatchMode=yes",
				"greendale.edu",
				"sh -c 'false'",
			},
			wantErr:    true,
			wantCode:   intPtr(2),
			wantSubstr: []string{"Exit code: 2", "paintball failed"},
		},
		"runner transport error": {
			target:       &SSHTarget{Host: "greendale.edu"},
			call:         tools.ShellCall{Command: "uname"},
			runnerStderr: "Permission denied (publickey)",
			runnerErr:    errors.New("exit status 255"),
			wantErr:      true,
			wantSubstr:   []string{"Failed to execute remote command", "Permission denied (publickey)"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var gotBin string
			var gotArgs []string
			var gotStdin string
			var previewCalls [][]string

			tc.target.Runner = func(_ context.Context, bin string, args []string, stdin string) (string, string, int, error) {
				gotBin = bin
				gotArgs = args
				gotStdin = stdin
				return tc.runnerStdout, tc.runnerStderr, tc.runnerCode, tc.runnerErr
			}

			out := tc.target.Exec(context.Background(), tc.call, func(lines []string) {
				previewCalls = append(previewCalls, lines)
			})

			r.Equal("ssh", gotBin)
			r.Empty(gotStdin)
			if tc.wantArgs != nil {
				r.Equal(tc.wantArgs, gotArgs)
			}
			r.Equal(tc.wantErr, out.IsError)
			if tc.wantCode != nil {
				r.NotNil(out.ExitCode)
				r.Equal(*tc.wantCode, *out.ExitCode)
			} else {
				r.Nil(out.ExitCode)
			}
			for _, sub := range tc.wantSubstr {
				r.Contains(out.Content, sub)
			}
			r.Len(previewCalls, 1)
		})
	}
}

func TestSSHTargetTimeoutAndCancel(t *testing.T) {
	r := require.New(t)

	tgt := &SSHTarget{
		Host: "greendale.edu",
		Runner: func(ctx context.Context, _ string, _ []string, _ string) (string, string, int, error) {
			<-ctx.Done()
			return "", "", 0, ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()

	out := tgt.Exec(ctx, tools.ShellCall{Command: "sleep 30", TimeoutSecs: 10}, nil)
	r.True(out.IsError)
	r.Equal("[Interrupted by user]", out.Interrupted)
	r.Contains(out.Content, "[Interrupted by user]")
}

func TestDockerTarget(t *testing.T) {
	cases := map[string]struct {
		op         func(tgt *DockerTarget) tools.Outcome
		runnerOut  string
		runnerErr  error
		runnerCode int
		wantArgs   []string
		wantStdin  string
		wantErr    bool
		wantSubstr string
	}{
		"exec runs docker exec without -i": {
			op: func(tgt *DockerTarget) tools.Outcome {
				return tgt.Exec(context.Background(), tools.ShellCall{Command: "hostname"}, nil)
			},
			runnerOut:  "study-room-db\n",
			wantArgs:   []string{"exec", "study-room-db", "sh", "-c", "hostname"},
			wantSubstr: "study-room-db",
		},
		"read file invokes docker exec": {
			op: func(tgt *DockerTarget) tools.Outcome {
				return tgt.ReadFile(context.Background(), "/etc/greendale.conf", 0, 50)
			},
			runnerOut:  markerFile + "dean=pelton\ncampus=greendale\n",
			wantArgs:   []string{"exec", "study-room-db", "sh", "-c", ""},
			wantSubstr: "1\tdean=pelton\n2\tcampus=greendale",
		},
		"write file uses docker exec -i with stdin": {
			op: func(tgt *DockerTarget) tools.Outcome {
				return tgt.WriteFile(context.Background(), "/tmp/troy.txt", "Cool. Cool cool cool.\n", true)
			},
			runnerOut:  markerOverwrote,
			wantArgs:   []string{"exec", "-i", "study-room-db", "sh", "-c", ""},
			wantStdin:  "Cool. Cool cool cool.\n",
			wantSubstr: "Overwrote /tmp/troy.txt (1 lines).",
		},
		"read file runner error": {
			op: func(tgt *DockerTarget) tools.Outcome {
				return tgt.ReadFile(context.Background(), "/tmp/missing", 0, 10)
			},
			runnerErr:  errors.New("daemon unavailable"),
			wantErr:    true,
			wantSubstr: "daemon unavailable",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var gotBin string
			var gotArgs []string
			var gotStdin string

			tgt := &DockerTarget{
				Container: "study-room-db",
				EnvName:   "dev",
				Runner: func(_ context.Context, bin string, args []string, stdin string) (string, string, int, error) {
					gotBin = bin
					gotArgs = args
					gotStdin = stdin
					return tc.runnerOut, "", tc.runnerCode, tc.runnerErr
				},
			}

			out := tc.op(tgt)
			r.Equal("docker", gotBin)
			r.Equal(tc.wantStdin, gotStdin)
			r.Equal(tc.wantErr, out.IsError)
			r.Contains(out.Content, tc.wantSubstr)
			if tc.wantArgs != nil {
				r.Len(gotArgs, len(tc.wantArgs))
				for i, wantArg := range tc.wantArgs {
					if wantArg != "" {
						r.Equal(wantArg, gotArgs[i])
					}
				}
			}
		})
	}
}

func TestK8sTarget(t *testing.T) {
	cases := map[string]struct {
		target     *K8sTarget
		op         func(tgt *K8sTarget) tools.Outcome
		runnerOut  string
		runnerErr  string
		runnerCode int
		wantPrefix []string
		wantStdin  string
		wantErr    bool
		wantSubstr string
	}{
		"exec without container": {
			target: &K8sTarget{Namespace: "greendale", Pod: "troy-pod"},
			op: func(tgt *K8sTarget) tools.Outcome {
				return tgt.Exec(context.Background(), tools.ShellCall{Command: "id"}, nil)
			},
			runnerOut:  "uid=1000(troy)\n",
			wantPrefix: []string{"exec", "-n", "greendale", "troy-pod", "--", "sh", "-c", "id"},
			wantSubstr: "uid=1000(troy)",
		},
		"exec with container": {
			target: &K8sTarget{Namespace: "greendale", Pod: "troy-pod", Container: "abed-ctr", EnvName: "prod"},
			op: func(tgt *K8sTarget) tools.Outcome {
				return tgt.Exec(context.Background(), tools.ShellCall{Command: "uname -a"}, nil)
			},
			runnerOut:  "Linux troy-pod\n",
			wantPrefix: []string{"exec", "-n", "greendale", "troy-pod", "-c", "abed-ctr", "--", "sh", "-c", "uname -a"},
			wantSubstr: "Linux troy-pod",
		},
		"write file with container uses -i": {
			target: &K8sTarget{Namespace: "greendale", Pod: "troy-pod", Container: "abed-ctr"},
			op: func(tgt *K8sTarget) tools.Outcome {
				return tgt.WriteFile(context.Background(), "/app/episodes.txt", "Remedial Chaos Theory\n", false)
			},
			runnerOut:  markerCreated,
			wantPrefix: []string{"exec", "-i", "-n", "greendale", "troy-pod", "-c", "abed-ctr", "--", "sh", "-c"},
			wantStdin:  "Remedial Chaos Theory\n",
			wantSubstr: "Created /app/episodes.txt (1 lines).",
		},
		"write file exits non-zero": {
			target: &K8sTarget{Namespace: "greendale", Pod: "troy-pod"},
			op: func(tgt *K8sTarget) tools.Outcome {
				return tgt.WriteFile(context.Background(), "/readonly/out.txt", "data", true)
			},
			runnerErr:  "Read-only file system",
			runnerCode: 1,
			wantPrefix: []string{"exec", "-i", "-n", "greendale", "troy-pod", "--", "sh", "-c"},
			wantStdin:  "data",
			wantErr:    true,
			wantSubstr: "Read-only file system",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var gotBin string
			var gotArgs []string
			var gotStdin string

			tc.target.Runner = func(_ context.Context, bin string, args []string, stdin string) (string, string, int, error) {
				gotBin = bin
				gotArgs = args
				gotStdin = stdin
				return tc.runnerOut, tc.runnerErr, tc.runnerCode, nil
			}

			out := tc.op(tc.target)
			r.Equal("kubectl", gotBin)
			r.Equal(tc.wantStdin, gotStdin)
			r.Equal(tc.wantErr, out.IsError)
			r.Contains(out.Content, tc.wantSubstr)
			r.GreaterOrEqual(len(gotArgs), len(tc.wantPrefix))
			r.Equal(tc.wantPrefix, gotArgs[:len(tc.wantPrefix)])
		})
	}
}

func TestRemoteFileOpsRealShell(t *testing.T) {
	shRunner := func(ctx context.Context, bin string, args []string, stdin string) (string, string, int, error) {
		var cmd *exec.Cmd
		switch bin {
		case "ssh":
			remoteCmd := args[len(args)-1]
			cmd = exec.CommandContext(ctx, "sh", "-c", remoteCmd)
		case "docker":
			shIdx := len(args) - 3
			cmd = exec.CommandContext(ctx, args[shIdx], args[shIdx+1], args[shIdx+2])
		case "kubectl":
			shIdx := len(args) - 3
			cmd = exec.CommandContext(ctx, args[shIdx], args[shIdx+1], args[shIdx+2])
		default:
			return "", "", 1, errors.New("unexpected binary: " + bin)
		}
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		if err == nil {
			return outBuf.String(), errBuf.String(), 0, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return outBuf.String(), errBuf.String(), exitErr.ExitCode(), nil
		}
		return outBuf.String(), errBuf.String(), 0, err
	}

	targets := map[string]Target{
		"ssh": &SSHTarget{
			User:   "troy",
			Host:   "greendale.edu",
			Port:   2222,
			Runner: shRunner,
		},
		"docker": &DockerTarget{
			Container: "study-room-db",
			Runner:    shRunner,
		},
		"k8s": &K8sTarget{
			Namespace: "greendale",
			Pod:       "troy-pod",
			Container: "abed-ctr",
			Runner:    shRunner,
		},
	}

	for name, tgt := range targets {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			dir := t.TempDir()
			nested := filepath.Join(dir, "study group", "dean's notes.txt")
			content := "Troy Barnes\nAbed Nadir\nAnnie Edison\nJeff Winger\n"

			// Create nested file with spaces and apostrophe in path.
			w1 := tgt.WriteFile(context.Background(), nested, content, false)
			r.False(w1.IsError, w1.Content)
			r.Equal("Created "+nested+" (4 lines).", w1.Content)
			r.NotNil(w1.WritePreview)
			r.Equal(4, w1.WritePreview.TotalLines)

			// Reject overwrite when overwrite=false.
			w2 := tgt.WriteFile(context.Background(), nested, "changed", false)
			r.True(w2.IsError)
			r.Contains(w2.Content, "already exists")

			// Read slice with offset and limit.
			rd1 := tgt.ReadFile(context.Background(), nested, 1, 2)
			r.False(rd1.IsError, rd1.Content)
			r.Equal("2\tAbed Nadir\n3\tAnnie Edison", rd1.Content)

			// Read beyond EOF returns empty content without error.
			rdEOF := tgt.ReadFile(context.Background(), nested, 10, 5)
			r.False(rdEOF.IsError, rdEOF.Content)
			r.Equal("", rdEOF.Content)

			// Overwrite with single quotes and no trailing newline.
			updated := "Pierce's 'quotes'\nShirley Bennett"
			w3 := tgt.WriteFile(context.Background(), nested, updated, true)
			r.False(w3.IsError, w3.Content)
			r.Equal("Overwrote "+nested+" (2 lines).", w3.Content)

			raw, err := os.ReadFile(nested)
			r.NoError(err)
			r.Equal(updated, string(raw))

			// Writing to a directory fails cleanly.
			wDir := tgt.WriteFile(context.Background(), dir, "nope", true)
			r.True(wDir.IsError)
			r.Contains(wDir.Content, "is a directory")

			// Directory listing includes trailing slash on subdirectories.
			dirRead := tgt.ReadFile(context.Background(), dir, 0, 50)
			r.False(dirRead.IsError, dirRead.Content)
			r.Contains(dirRead.Content, "Directory contents:")
			r.Contains(dirRead.Content, "study group/")

			// Missing file returns error.
			missingRead := tgt.ReadFile(context.Background(), filepath.Join(dir, "ghost.txt"), 0, 10)
			r.True(missingRead.IsError)
			r.Contains(missingRead.Content, "does not exist")

			// Exec with Dir containing spaces.
			execOut := tgt.Exec(context.Background(), tools.ShellCall{
				Command: "pwd",
				Dir:     filepath.Join(dir, "study group"),
			}, nil)
			r.False(execOut.IsError, execOut.Content)
			r.Contains(execOut.Content, "study group")
		})
	}
}

func TestNilAndInvalidTargetGuards(t *testing.T) {
	r := require.New(t)

	var nilSSH *SSHTarget
	r.True(nilSSH.Exec(context.Background(), tools.ShellCall{Command: "id"}, nil).IsError)
	r.True(nilSSH.ReadFile(context.Background(), "/tmp/a", 0, 10).IsError)
	r.True(nilSSH.WriteFile(context.Background(), "/tmp/a", "x", false).IsError)

	var nilDocker *DockerTarget
	r.True(nilDocker.Exec(context.Background(), tools.ShellCall{Command: "id"}, nil).IsError)
	r.True(nilDocker.ReadFile(context.Background(), "/tmp/a", 0, 10).IsError)
	r.True(nilDocker.WriteFile(context.Background(), "/tmp/a", "x", false).IsError)

	var nilK8s *K8sTarget
	r.True(nilK8s.Exec(context.Background(), tools.ShellCall{Command: "id"}, nil).IsError)
	r.True(nilK8s.ReadFile(context.Background(), "/tmp/a", 0, 10).IsError)
	r.True(nilK8s.WriteFile(context.Background(), "/tmp/a", "x", false).IsError)

	sshTgt := &SSHTarget{Host: "greendale.edu", Runner: func(_ context.Context, _ string, _ []string, _ string) (string, string, int, error) {
		t.Fatal("runner should not be called for invalid paths")
		return "", "", 0, nil
	}}
	r.True(sshTgt.ReadFile(context.Background(), "", 0, 10).IsError)
	r.True(sshTgt.WriteFile(context.Background(), "bad\x00path", "x", false).IsError)
}

func intPtr(v int) *int {
	return &v
}
