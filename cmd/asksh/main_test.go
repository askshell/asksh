package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/rselbach/asksh/internal/updater"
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

func TestWriteUpdateResult(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	execPath := filepath.Join(home, ".local", "bin", "asksh")

	tests := map[string]struct {
		res  updater.Result
		want string
	}{
		"already latest": {
			res: updater.Result{
				Previous:      "0.2.0",
				Updated:       "0.2.0",
				AlreadyLatest: true,
			},
			want: "asksh v0.2.0 is already up to date.\n",
		},
		"updated from release": {
			res: updater.Result{
				Previous: "0.1.0",
				Updated:  "0.2.0",
				ExecPath: execPath,
			},
			want: "✓ Updated asksh v0.1.0 → v0.2.0 (~/.local/bin/asksh)\n",
		},
		"installed from dev build": {
			res: updater.Result{
				Previous: "0.0.0-abc1234",
				Updated:  "0.2.0",
				ExecPath: execPath,
			},
			want: "✓ Installed asksh v0.2.0 (~/.local/bin/asksh)\n",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			var buf bytes.Buffer
			writeUpdateResult(&buf, tc.res)
			r.Equal(tc.want, buf.String())
		})
	}
}

func TestRunUpdateRejectsExtraArgs(t *testing.T) {
	tests := map[string]struct {
		args []string
	}{
		"positional arg": {args: []string{"v0.2.0"}},
		"unknown flag":   {args: []string{"--channel", "beta"}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			err := runUpdate(tc.args)
			r.Error(err)
			r.Equal("usage: asksh update", err.Error())
		})
	}
}
