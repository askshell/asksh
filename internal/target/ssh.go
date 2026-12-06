package target

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/rselbach/asksh/internal/tools"
)

// SSHTarget executes commands and file operations on a remote host over SSH.
type SSHTarget struct {
	User    string
	Host    string
	Port    int
	EnvName string
	Runner  CmdRunner
}

func parseSSHTarget(u *url.URL, env string) (*SSHTarget, error) {
	if u.Path != "" {
		return nil, errors.New("unexpected path in SSH target URI")
	}

	var user string
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			return nil, errors.New("password in SSH target URI is not supported")
		}
		user = u.User.Username()
		if user == "" {
			return nil, errors.New("empty user in SSH target URI")
		}
	}

	host := u.Hostname()
	if host == "" {
		return nil, errors.New("missing host in SSH target URI")
	}

	var port int
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return nil, errors.New("invalid port in SSH target URI")
		}
		port = p
	}

	return &SSHTarget{
		User:    user,
		Host:    host,
		Port:    port,
		EnvName: env,
		Runner:  defaultCmdRunner,
	}, nil
}

// URI returns the canonical ssh:// target URI.
func (t *SSHTarget) URI() string {
	if t == nil {
		return ""
	}
	hostPart := t.Host
	if strings.Contains(hostPart, ":") {
		hostPart = "[" + hostPart + "]"
	}
	authority := hostPart
	if t.User != "" {
		authority = t.User + "@" + authority
	}
	if t.Port > 0 {
		authority += ":" + strconv.Itoa(t.Port)
	}
	return appendEnvQuery("ssh://"+authority, t.Env())
}

// Kind returns KindSSH.
func (t *SSHTarget) Kind() Kind {
	return KindSSH
}

// Env returns the environment tag associated with the target.
func (t *SSHTarget) Env() string {
	if t == nil {
		return ""
	}
	return t.EnvName
}

// IsLocal reports that SSHTarget executes on a remote host.
func (t *SSHTarget) IsLocal() bool {
	return false
}

// Exec runs call on the remote host via ssh -o BatchMode=yes.
func (t *SSHTarget) Exec(ctx context.Context, call tools.ShellCall, onPreview func([]string)) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Host) == "" {
		return tools.Outcome{Content: "Error: SSH target host is required", IsError: true}
	}
	return remoteExec(ctx, t.Runner, t.sshArgs, call, onPreview)
}

// ReadFile reads a file or directory listing on the remote host via sh -c.
func (t *SSHTarget) ReadFile(ctx context.Context, path string, offset, limit int) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Host) == "" {
		return tools.Outcome{Content: "Error: SSH target host is required", IsError: true}
	}
	return remoteReadFile(ctx, t.Runner, t.sshArgs, path, offset, limit)
}

// WriteFile writes content to path on the remote host via stdin with overwrite checking.
func (t *SSHTarget) WriteFile(ctx context.Context, path, content string, overwrite bool) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Host) == "" {
		return tools.Outcome{Content: "Error: SSH target host is required", IsError: true}
	}
	return remoteWriteFile(ctx, t.Runner, t.sshArgs, path, content, overwrite)
}

func (t *SSHTarget) sshArgs(script string, _ bool) (string, []string) {
	args := []string{"-o", "BatchMode=yes"}
	if t.Port > 0 {
		args = append(args, "-p", strconv.Itoa(t.Port))
	}
	dest := t.Host
	if t.User != "" {
		dest = t.User + "@" + t.Host
	}
	args = append(args, dest, "sh -c "+shellQuote(script))
	return "ssh", args
}

// shellQuote wraps s in single quotes so a POSIX login shell passes it verbatim.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
