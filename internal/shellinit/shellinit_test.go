package shellinit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScript(t *testing.T) {
	tests := map[string]struct {
		shell  string
		tokens []string
		syntax string
	}{
		"zsh": {
			shell: "zsh",
			tokens: []string{
				"ASKSH_SHELL=zsh asksh inline --hook",
				"ASKSH_SHELL=zsh asksh inline --hook --buffer",
				"3>&1 1>&2 2>&3",
				"self-asksh-question-mark",
				"_asksh_assist",
				"bindkey '?'",
				`bindkey '\e?' _asksh_assist`,
				"zle self-insert",
				"add-zsh-hook preexec _asksh_preexec",
				"add-zsh-hook precmd _asksh_precmd",
				"asksh record --shell zsh --exit",
				`^[[:space:]]*asksh([[:space:]]|$)`,
			},
			syntax: "zsh",
		},
		"bash": {
			shell: "bash",
			tokens: []string{
				"ASKSH_SHELL=bash asksh inline --hook",
				"ASKSH_SHELL=bash asksh inline --hook --buffer",
				"3>&1 1>&2 2>&3",
				"_asksh_question_mark",
				"_asksh_assist",
				"READLINE_LINE",
				"bind -x",
				`bind '"\e?":`,
				"accept-line",
				"PROMPT_COMMAND",
				"trap '_asksh_debug_trap' DEBUG",
				"asksh record --shell bash --exit",
				`^[[:space:]]*asksh([[:space:]]|$)`,
			},
			syntax: "bash",
		},
		"fish": {
			shell: "fish",
			tokens: []string{
				"ASKSH_SHELL=fish asksh inline --hook",
				"ASKSH_SHELL=fish asksh inline --hook --buffer",
				"3>&1 1>&2 2>&3",
				"_asksh_question_mark",
				"_asksh_assist",
				"commandline -b",
				`bind "?" _asksh_question_mark`,
				`bind \e\? _asksh_assist`,
				"--on-event fish_preexec",
				"--on-event fish_postexec",
				"asksh record --shell fish --exit",
				`^\s*asksh(\s|$)`,
				"disown $last_pid",
			},
			syntax: "fish",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			script, err := Script(tc.shell)
			r.NoError(err)

			for _, tok := range []string{DirectiveExecute, DirectiveInsert, DirectiveCancel} {
				r.Contains(script, tok)
			}
			for _, tok := range tc.tokens {
				r.Contains(script, tok)
			}

			if bin, err := exec.LookPath(tc.syntax); err == nil {
				cmd := exec.Command(bin, "-n")
				cmd.Stdin = strings.NewReader(script)
				out, err := cmd.CombinedOutput()
				r.NoError(err, "syntax check failed: %s", string(out))
			}
		})
	}
}

func TestScriptUnsupported(t *testing.T) {
	r := require.New(t)
	_, err := Script("powershell")
	r.Error(err)
}

func TestTelemetryHooksExecution(t *testing.T) {
	tests := map[string]struct {
		shell     string
		wantLines int
		wantExit  string
		run       func(t *testing.T, bin, script, logFile string)
	}{
		"zsh": {
			shell:     "zsh",
			wantLines: 1,
			wantExit:  "--exit 42",
			run: func(t *testing.T, bin, script, logFile string) {
				r := require.New(t)
				harness := strings.Join([]string{
					script,
					`_asksh_preexec ""`,
					`_asksh_precmd`,
					`_asksh_preexec "asksh inline"`,
					`_asksh_precmd`,
					`_asksh_preexec "  asksh sessions"`,
					`_asksh_precmd`,
					`_asksh_preexec "echo Troy Barnes at Greendale"`,
					`(exit 42)`,
					`_asksh_precmd`,
					`sleep 0.1`,
				}, "\n")

				cmd := exec.Command(bin, "-c", harness)
				cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(logFile)+string(os.PathListSeparator)+os.Getenv("PATH"), "ASKSH_TEST_LOG="+logFile)
				out, err := cmd.CombinedOutput()
				r.NoError(err, "zsh telemetry harness failed: %s", string(out))
			},
		},
		"bash": {
			shell:     "bash",
			wantLines: 2,
			wantExit:  "--exit 17",
			run: func(t *testing.T, bin, script, logFile string) {
				r := require.New(t)
				harness := strings.Join([]string{
					`PC_EXIT=""`,
					`user_pc() { PC_EXIT="$?"; }`,
					`fail_cmd() { return 17; }`,
					`PROMPT_COMMAND="user_pc;"`,
					script,
					`[[ "$PROMPT_COMMAND" == *user_pc* ]] || exit 91`,
					`_asksh_arm`,
					`asksh sessions`,
					`eval "$PROMPT_COMMAND"`,
					`  asksh inline`,
					`eval "$PROMPT_COMMAND"`,
					`echo "Troy Barnes at Greendale" >/dev/null`,
					`eval "$PROMPT_COMMAND"`,
					`fail_cmd`,
					`eval "$PROMPT_COMMAND"`,
					`[[ "$PC_EXIT" == "17" ]] || exit 92`,
					`sleep 0.1`,
				}, "\n")

				cmd := exec.Command(bin, "-c", harness)
				cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(logFile)+string(os.PathListSeparator)+os.Getenv("PATH"), "ASKSH_TEST_LOG="+logFile)
				out, err := cmd.CombinedOutput()
				r.NoError(err, "bash telemetry harness failed: %s", string(out))
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			bin, err := exec.LookPath(tc.shell)
			if err != nil {
				t.Skipf("%s not installed", tc.shell)
			}

			script, err := Script(tc.shell)
			r.NoError(err)

			tmpDir := t.TempDir()
			logFile := filepath.Join(tmpDir, "record.log")
			fakeAsksh := filepath.Join(tmpDir, "asksh")
			fakeScript := "#!/bin/sh\nif [ \"$1\" = \"record\" ]; then\n  printf '%s\\n' \"$*\" >> \"$ASKSH_TEST_LOG\"\nfi\n"
			err = os.WriteFile(fakeAsksh, []byte(fakeScript), 0o755)
			r.NoError(err)

			tc.run(t, bin, script, logFile)

			var lines []string
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				data, readErr := os.ReadFile(logFile)
				if readErr == nil && len(data) > 0 {
					lines = strings.Split(strings.TrimSpace(string(data)), "\n")
					if len(lines) >= tc.wantLines {
						err = nil
						break
					}
				}
				err = readErr
				time.Sleep(25 * time.Millisecond)
			}
			r.NoError(err)
			r.Len(lines, tc.wantLines)
			joined := strings.Join(lines, "\n")
			r.Contains(joined, "record --shell "+tc.shell+" --exit ")
			r.Contains(joined, tc.wantExit)
			r.Contains(joined, "Troy Barnes at Greendale")
			r.NotContains(joined, "asksh sessions")
			r.NotContains(joined, "asksh inline")
		})
	}
}
