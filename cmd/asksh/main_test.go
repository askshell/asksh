package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteSetupSuccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgPath := filepath.Join(home, ".config", "asksh", "config.toml")

	tests := map[string]struct {
		userShell     string
		showShellHint bool
		want          string
	}{
		"shows shell hook hint by default": {
			userShell:     "zsh",
			showShellHint: true,
			want: "✓ Saved ~/.config/asksh/config.toml\n\n" +
				"To bind `?` at an empty prompt in zsh, add this to ~/.zshrc:\n" +
				"  eval \"$(asksh init zsh)\"\n",
		},
		"suppresses shell hook hint when run from installer": {
			userShell:     "zsh",
			showShellHint: false,
			want:          "✓ Saved ~/.config/asksh/config.toml\n",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var buf bytes.Buffer
			writeSetupSuccess(&buf, cfgPath, tc.userShell, tc.showShellHint)
			r.Equal(tc.want, buf.String())
		})
	}
}
