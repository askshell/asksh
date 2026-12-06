// Package telemetry collects lightweight local ambient environment context without spawning heavy subprocesses.
package telemetry

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rselbach/asksh/internal/paths"
)

const detachedSHAPrefixLen = 8

// AmbientContext describes lightweight local VCS, cluster, cloud, and runtime environment state.
type AmbientContext struct {
	VCSKind     string `json:"vcs_kind,omitempty"`
	VCSBranch   string `json:"vcs_branch,omitempty"`
	KubeContext string `json:"kube_context,omitempty"`
	AWSProfile  string `json:"aws_profile,omitempty"`
	VirtualEnv  string `json:"virtual_env,omitempty"`
	DockerHost  string `json:"docker_host,omitempty"`
}

// Collect gathers ambient context directly from the filesystem and environment without network calls or heavy CLIs.
func Collect(cwd, vcsRoot string) AmbientContext {
	var ctx AmbientContext
	ctx.VCSKind, ctx.VCSBranch = collectVCS(cwd, vcsRoot)
	ctx.KubeContext = collectKubeContext()
	ctx.AWSProfile = strings.TrimSpace(os.Getenv("AWS_PROFILE"))
	ctx.VirtualEnv = collectVirtualEnv()
	ctx.DockerHost = strings.TrimSpace(os.Getenv("DOCKER_HOST"))
	return ctx
}

// Format returns a concise single-line summary of non-empty ambient fields, or "" if empty.
func (a AmbientContext) Format() string {
	var parts []string
	switch {
	case a.VCSKind != "" && a.VCSBranch != "":
		parts = append(parts, fmt.Sprintf("vcs=%s(%s)", a.VCSKind, a.VCSBranch))
	case a.VCSKind != "":
		parts = append(parts, "vcs="+a.VCSKind)
	}
	if a.KubeContext != "" {
		parts = append(parts, "kube="+a.KubeContext)
	}
	if a.AWSProfile != "" {
		parts = append(parts, "aws="+a.AWSProfile)
	}
	if a.VirtualEnv != "" {
		parts = append(parts, "venv="+a.VirtualEnv)
	}
	if a.DockerHost != "" {
		parts = append(parts, "docker="+a.DockerHost)
	}
	return strings.Join(parts, ", ")
}

// JSON returns the compact JSON encoding of a.
func (a AmbientContext) JSON() string {
	data, err := json.Marshal(a)
	if err != nil {
		return "{}"
	}
	return string(data)
}

func collectVCS(cwd, vcsRoot string) (string, string) {
	if kind, branch := detectVCSFromDir(cwd); kind != "" {
		return kind, branch
	}
	if vcsRoot != "" && vcsRoot != cwd {
		if kind, branch := detectVCSFromDir(vcsRoot); kind != "" {
			return kind, branch
		}
	}
	return "", ""
}

func detectVCSFromDir(startDir string) (string, string) {
	if startDir == "" {
		return "", ""
	}
	cur, err := filepath.Abs(startDir)
	if err != nil {
		cur = startDir
	}

	for {
		jjPath := filepath.Join(cur, ".jj")
		if _, err := os.Stat(jjPath); err == nil {
			branch := readGitHeadFromDir(cur)
			return "jj", branch
		}

		gitPath := filepath.Join(cur, ".git")
		if _, err := os.Stat(gitPath); err == nil {
			branch := readGitHeadFromDir(cur)
			return "git", branch
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return "", ""
		}
		cur = parent
	}
}

func readGitHeadFromDir(repoDir string) string {
	gitPath := filepath.Join(repoDir, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return ""
	}

	gitDir := gitPath
	if !info.IsDir() {
		resolved := resolveGitDirFile(repoDir, gitPath)
		if resolved == "" {
			return ""
		}
		gitDir = resolved
	}

	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	return parseGitHEAD(string(data))
}

func resolveGitDirFile(worktreeDir, gitFile string) string {
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir:") {
		return ""
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if gitDir == "" {
		return ""
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeDir, gitDir)
	}
	return filepath.Clean(gitDir)
}

func parseGitHEAD(raw string) string {
	line := strings.TrimSpace(raw)
	if line == "" {
		return ""
	}
	if ref, ok := strings.CutPrefix(line, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return branch
		}
		if trimmed, ok := strings.CutPrefix(ref, "refs/"); ok {
			return trimmed
		}
		return ref
	}
	if isHexString(line) && len(line) > detachedSHAPrefixLen {
		return line[:detachedSHAPrefixLen]
	}
	return line
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func collectKubeContext() string {
	var cfgPath string
	if env := strings.TrimSpace(os.Getenv("KUBECONFIG")); env != "" {
		for _, part := range strings.Split(env, string(filepath.ListSeparator)) {
			part = strings.TrimSpace(part)
			if part != "" {
				cfgPath = paths.ExpandPath(part)
				break
			}
		}
	}
	if cfgPath == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		cfgPath = filepath.Join(home, ".kube", "config")
	}
	return readKubeCurrentContext(cfgPath)
}

func readKubeCurrentContext(cfgPath string) string {
	f, err := os.Open(cfgPath)
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()

	r := bufio.NewReader(f)
	sawContent := false
	for {
		line, err := r.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if !sawContent && trimmed != "" && !strings.HasPrefix(trimmed, "#") && trimmed != "---" {
			sawContent = true
			if strings.HasPrefix(trimmed, "{") {
				// kubeconfig may occasionally be JSON; fall back to full JSON unmarshal.
				return readJSONKubeCurrentContext(cfgPath)
			}
		}
		if strings.HasPrefix(line, "current-context:") {
			var parsed struct {
				CurrentContext string `yaml:"current-context"`
			}
			if yamlErr := yaml.Unmarshal([]byte(line), &parsed); yamlErr == nil {
				return strings.TrimSpace(parsed.CurrentContext)
			}
			val := strings.TrimSpace(strings.TrimPrefix(line, "current-context:"))
			return strings.Trim(val, `"'`)
		}
		if err != nil {
			if err != io.EOF {
				return ""
			}
			return ""
		}
	}
}

func readJSONKubeCurrentContext(cfgPath string) string {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	var parsed struct {
		CurrentContext string `json:"current-context"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.CurrentContext)
}

func collectVirtualEnv() string {
	raw := strings.TrimSpace(os.Getenv("VIRTUAL_ENV"))
	if raw == "" {
		return ""
	}
	base := filepath.Base(filepath.Clean(raw))
	if base == "." || base == string(filepath.Separator) {
		return ""
	}
	return base
}
