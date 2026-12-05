package shellinit

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScript(t *testing.T) {
	tests := map[string]struct {
		shell  string
		tokens []string
		syntax string
	}{
		"zsh": {
			shell:  "zsh",
			tokens: []string{"ASKSH_SHELL=zsh asksh inline --hook", "self-asksh-question-mark", "bindkey '?'", "zle self-insert"},
			syntax: "zsh",
		},
		"bash": {
			shell:  "bash",
			tokens: []string{"ASKSH_SHELL=bash asksh inline --hook", "_asksh_question_mark", "READLINE_LINE", "bind -x", "accept-line"},
			syntax: "bash",
		},
		"fish": {
			shell:  "fish",
			tokens: []string{"ASKSH_SHELL=fish asksh inline --hook", "_asksh_question_mark", "commandline -b", "bind \"?\""},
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

			if tc.syntax != "" {
				if bin, err := exec.LookPath(tc.syntax); err == nil {
					cmd := exec.Command(bin, "-n")
					cmd.Stdin = strings.NewReader(script)
					out, err := cmd.CombinedOutput()
					r.NoError(err, "syntax check failed: %s", string(out))
				}
			}
		})
	}
}

func TestScriptUnsupported(t *testing.T) {
	r := require.New(t)
	_, err := Script("powershell")
	r.Error(err)
}
