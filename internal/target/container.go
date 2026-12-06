package target

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/rselbach/asksh/internal/tools"
)

// DockerTarget executes commands and file operations inside a Docker container.
type DockerTarget struct {
	Container string
	EnvName   string
	Runner    CmdRunner
}

func parseDockerTarget(u *url.URL, env string) (*DockerTarget, error) {
	if u.User != nil {
		return nil, errors.New("userinfo is not supported in docker target URI")
	}
	if u.Path != "" {
		return nil, errors.New("unexpected path in docker target URI")
	}
	container := strings.TrimSpace(u.Host)
	if container == "" {
		return nil, errors.New("missing container name in docker target URI")
	}
	return &DockerTarget{
		Container: container,
		EnvName:   env,
		Runner:    defaultCmdRunner,
	}, nil
}

// URI returns the canonical docker:// target URI.
func (t *DockerTarget) URI() string {
	if t == nil {
		return ""
	}
	return appendEnvQuery("docker://"+t.Container, t.Env())
}

// Kind returns KindDocker.
func (t *DockerTarget) Kind() Kind {
	return KindDocker
}

// Env returns the environment tag associated with the target.
func (t *DockerTarget) Env() string {
	if t == nil {
		return ""
	}
	return t.EnvName
}

// IsLocal reports that DockerTarget executes inside a remote container.
func (t *DockerTarget) IsLocal() bool {
	return false
}

// Exec runs call inside the Docker container via docker exec.
func (t *DockerTarget) Exec(ctx context.Context, call tools.ShellCall, onPreview func([]string)) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Container) == "" {
		return tools.Outcome{Content: "Error: docker container name is required", IsError: true}
	}
	return remoteExec(ctx, t.Runner, t.execArgs, call, onPreview)
}

// ReadFile reads a file or directory listing inside the Docker container.
func (t *DockerTarget) ReadFile(ctx context.Context, path string, offset, limit int) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Container) == "" {
		return tools.Outcome{Content: "Error: docker container name is required", IsError: true}
	}
	return remoteReadFile(ctx, t.Runner, t.execArgs, path, offset, limit)
}

// WriteFile writes content to path inside the Docker container via docker exec -i.
func (t *DockerTarget) WriteFile(ctx context.Context, path, content string, overwrite bool) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Container) == "" {
		return tools.Outcome{Content: "Error: docker container name is required", IsError: true}
	}
	return remoteWriteFile(ctx, t.Runner, t.execArgs, path, content, overwrite)
}

func (t *DockerTarget) execArgs(script string, needsStdin bool) (string, []string) {
	args := []string{"exec"}
	if needsStdin {
		args = append(args, "-i")
	}
	args = append(args, t.Container, "sh", "-c", script)
	return "docker", args
}

// K8sTarget executes commands and file operations inside a Kubernetes pod container.
type K8sTarget struct {
	Namespace string
	Pod       string
	Container string
	EnvName   string
	Runner    CmdRunner
}

func parseK8sTarget(u *url.URL, env string) (*K8sTarget, error) {
	if u.User != nil {
		return nil, errors.New("userinfo is not supported in k8s target URI")
	}
	ns := strings.TrimSpace(u.Host)
	if ns == "" {
		return nil, errors.New("missing namespace in k8s target URI")
	}
	rawPath := strings.TrimPrefix(u.Path, "/")
	if rawPath == "" {
		return nil, errors.New("missing pod name in k8s target URI")
	}
	parts := strings.Split(rawPath, "/")
	if len(parts) > 2 {
		return nil, errors.New("unexpected extra path segments in k8s target URI")
	}
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			return nil, errors.New("empty path segment in k8s target URI")
		}
	}
	var container string
	if len(parts) == 2 {
		container = parts[1]
	}
	return &K8sTarget{
		Namespace: ns,
		Pod:       parts[0],
		Container: container,
		EnvName:   env,
		Runner:    defaultCmdRunner,
	}, nil
}

// URI returns the canonical k8s:// target URI.
func (t *K8sTarget) URI() string {
	if t == nil {
		return ""
	}
	base := "k8s://" + t.Namespace + "/" + t.Pod
	if t.Container != "" {
		base += "/" + t.Container
	}
	return appendEnvQuery(base, t.Env())
}

// Kind returns KindK8s.
func (t *K8sTarget) Kind() Kind {
	return KindK8s
}

// Env returns the environment tag associated with the target.
func (t *K8sTarget) Env() string {
	if t == nil {
		return ""
	}
	return t.EnvName
}

// IsLocal reports that K8sTarget executes inside a Kubernetes pod.
func (t *K8sTarget) IsLocal() bool {
	return false
}

// Exec runs call inside the Kubernetes pod via kubectl exec.
func (t *K8sTarget) Exec(ctx context.Context, call tools.ShellCall, onPreview func([]string)) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Namespace) == "" || strings.TrimSpace(t.Pod) == "" {
		return tools.Outcome{Content: "Error: k8s namespace and pod are required", IsError: true}
	}
	return remoteExec(ctx, t.Runner, t.execArgs, call, onPreview)
}

// ReadFile reads a file or directory listing inside the Kubernetes pod.
func (t *K8sTarget) ReadFile(ctx context.Context, path string, offset, limit int) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Namespace) == "" || strings.TrimSpace(t.Pod) == "" {
		return tools.Outcome{Content: "Error: k8s namespace and pod are required", IsError: true}
	}
	return remoteReadFile(ctx, t.Runner, t.execArgs, path, offset, limit)
}

// WriteFile writes content to path inside the Kubernetes pod via kubectl exec -i.
func (t *K8sTarget) WriteFile(ctx context.Context, path, content string, overwrite bool) tools.Outcome {
	if t == nil || strings.TrimSpace(t.Namespace) == "" || strings.TrimSpace(t.Pod) == "" {
		return tools.Outcome{Content: "Error: k8s namespace and pod are required", IsError: true}
	}
	return remoteWriteFile(ctx, t.Runner, t.execArgs, path, content, overwrite)
}

func (t *K8sTarget) execArgs(script string, needsStdin bool) (string, []string) {
	args := []string{"exec"}
	if needsStdin {
		args = append(args, "-i")
	}
	args = append(args, "-n", t.Namespace, t.Pod)
	if t.Container != "" {
		args = append(args, "-c", t.Container)
	}
	args = append(args, "--", "sh", "-c", script)
	return "kubectl", args
}
