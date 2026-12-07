// Package paths resolves configuration, data, and repository paths for asksh.
package paths

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ConfigDir returns the asksh configuration directory.
// Precedence: $ASKSH_CONFIG_DIR, $XDG_CONFIG_HOME/asksh, ~/.config/asksh.
func ConfigDir() string {
	if v := os.Getenv("ASKSH_CONFIG_DIR"); v != "" {
		return ExpandPath(v)
	}
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(ExpandPath(v), "asksh")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".config/asksh"
	}
	return filepath.Join(home, ".config", "asksh")
}

// DataDir returns the asksh data directory.
// Precedence: $ASKSH_DATA_DIR, $XDG_DATA_HOME/asksh, ~/.local/share/asksh.
func DataDir() string {
	if v := os.Getenv("ASKSH_DATA_DIR"); v != "" {
		return ExpandPath(v)
	}
	if v := os.Getenv("XDG_DATA_HOME"); v != "" {
		return filepath.Join(ExpandPath(v), "asksh")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".local/share/asksh"
	}
	return filepath.Join(home, ".local", "share", "asksh")
}

// ConfigFile returns the path to config.toml.
func ConfigFile() string {
	return filepath.Join(ConfigDir(), "config.toml")
}

// GlobalPermissionsFile returns the path to the global permissions.toml file.
func GlobalPermissionsFile() string {
	return filepath.Join(ConfigDir(), "permissions.toml")
}

// GlobalSkillsDir returns the path to the global skills directory.
func GlobalSkillsDir() string {
	return filepath.Join(ConfigDir(), "skills")
}

// GlobalRunbooksDir returns the path to the global runbooks directory.
func GlobalRunbooksDir() string {
	return filepath.Join(ConfigDir(), "runbooks")
}

// GlobalMemoryFile returns the path to the global procedural memory TOML file.
func GlobalMemoryFile() string {
	return filepath.Join(ConfigDir(), "memory.toml")
}

// ProjectRunbooksDir returns <root>/.asksh/runbooks, or empty string if root is empty.
func ProjectRunbooksDir(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	return filepath.Join(root, ".asksh", "runbooks")
}

// ProjectMemoryFile returns <root>/.asksh/memory.toml, or empty string if root is empty.
func ProjectMemoryFile(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	return filepath.Join(root, ".asksh", "memory.toml")
}

// SessionsDBPath returns the path to the SQLite sessions database.
func SessionsDBPath() string {
	return filepath.Join(DataDir(), "sessions.db")
}

// SnapshotsDir returns the path to the pre-edit file snapshots directory.
func SnapshotsDir() string {
	return filepath.Join(DataDir(), "snapshots")
}

// LogFile returns the path to asksh.log.
func LogFile() string {
	return filepath.Join(DataDir(), "asksh.log")
}

// UpdateCheckFile returns the path to the cached update check file.
func UpdateCheckFile() string {
	return filepath.Join(DataDir(), "update.json")
}

// CopilotAuthFile returns the path to the cached GitHub Copilot OAuth and session token file.
func CopilotAuthFile() string {
	return filepath.Join(DataDir(), "copilot_auth.json")
}

// DaemonSocketPath returns the Unix domain socket path for askshd.
// If the path under DataDir exceeds 96 bytes (Unix sun_path limit), it falls back to /tmp/askshd-<uid>.sock.
func DaemonSocketPath() string {
	p := filepath.Join(DataDir(), "askshd.sock")
	if len(p) > 96 {
		return fmt.Sprintf("/tmp/askshd-%d.sock", os.Getuid())
	}
	return p
}

// DaemonPIDPath returns the path to the askshd PID file.
func DaemonPIDPath() string {
	return filepath.Join(DataDir(), "askshd.pid")
}

// JobsDir returns the directory where askshd persists background and watch jobs.
func JobsDir() string {
	return filepath.Join(DataDir(), "jobs")
}

// ExpandPath expands leading ~ and environment variables ($VAR / ${VAR}) in raw.
func ExpandPath(raw string) string {
	if raw == "" {
		return ""
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if raw == "~" {
				raw = home
			} else {
				raw = filepath.Join(home, raw[2:])
			}
		}
	}
	return os.ExpandEnv(raw)
}

// VCSRoot walks upward from dir to find a .jj or .git root.
// For Git worktrees where .git is a file containing `gitdir: ...`, it resolves
// to the main repository root when possible. Returns empty string if none found.
func VCSRoot(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}

	cur := abs
	for {
		jjPath := filepath.Join(cur, ".jj")
		if _, err := os.Stat(jjPath); err == nil {
			return cur
		}

		gitPath := filepath.Join(cur, ".git")
		if info, err := os.Stat(gitPath); err == nil {
			if info.IsDir() {
				return cur
			}
			if root := resolveGitWorktreeRoot(cur, gitPath); root != "" {
				return root
			}
			return cur
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func resolveGitWorktreeRoot(worktreeDir, gitFile string) string {
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir:") {
		return ""
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeDir, gitDir)
	}
	gitDir = filepath.Clean(gitDir)

	// Standard worktree layout: <main-repo>/.git/worktrees/<name>
	// Check commondir if present, else strip /worktrees/<name>.
	if common, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		c := strings.TrimSpace(string(common))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitDir, c)
		}
		c = filepath.Clean(c)
		if filepath.Base(c) == ".git" {
			return filepath.Dir(c)
		}
	}
	parent := filepath.Dir(gitDir)
	if filepath.Base(parent) == "worktrees" {
		mainGit := filepath.Dir(parent)
		if filepath.Base(mainGit) == ".git" {
			return filepath.Dir(mainGit)
		}
	}
	return ""
}

// DisplayFromHome shortens paths under $HOME to ~/... for display.
func DisplayFromHome(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	cleanPath := filepath.Clean(path)
	cleanHome := filepath.Clean(home)
	if cleanPath == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(cleanPath, prefix) {
		return "~" + string(filepath.Separator) + strings.TrimPrefix(cleanPath, prefix)
	}
	return path
}
