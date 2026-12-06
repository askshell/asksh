package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCollectGitAndWorktreeBranches(t *testing.T) {
	tests := map[string]struct {
		setup      func(t *testing.T, root string) (cwd string, vcsRoot string)
		wantKind   string
		wantBranch string
	}{
		"standard git repo with branch ref": {
			setup: func(t *testing.T, root string) (string, string) {
				r := require.New(t)
				gitDir := filepath.Join(root, ".git")
				subDir := filepath.Join(root, "studyroom", "vents")
				r.NoError(os.MkdirAll(gitDir, 0o755))
				r.NoError(os.MkdirAll(subDir, 0o755))
				r.NoError(os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/troy/blanket-fort\n"), 0o644))
				return subDir, root
			},
			wantKind:   "git",
			wantBranch: "troy/blanket-fort",
		},
		"detached HEAD SHA prefix": {
			setup: func(t *testing.T, root string) (string, string) {
				r := require.New(t)
				gitDir := filepath.Join(root, ".git")
				r.NoError(os.MkdirAll(gitDir, 0o755))
				r.NoError(os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644))
				return root, ""
			},
			wantKind:   "git",
			wantBranch: "01234567",
		},
		"git worktree .git file overrides main repo HEAD": {
			setup: func(t *testing.T, root string) (string, string) {
				r := require.New(t)
				mainRepo := filepath.Join(root, "greendale-main")
				mainGit := filepath.Join(mainRepo, ".git")
				wtGitDir := filepath.Join(mainGit, "worktrees", "annie-wt")
				wtDir := filepath.Join(root, "annie-wt")
				wtSub := filepath.Join(wtDir, "notes")

				r.NoError(os.MkdirAll(wtGitDir, 0o755))
				r.NoError(os.MkdirAll(wtSub, 0o755))
				r.NoError(os.WriteFile(filepath.Join(mainGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
				r.NoError(os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/annie/study-guide\n"), 0o644))
				r.NoError(os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644))
				return wtSub, mainRepo
			},
			wantKind:   "git",
			wantBranch: "annie/study-guide",
		},
		"jj directory detected": {
			setup: func(t *testing.T, root string) (string, string) {
				r := require.New(t)
				r.NoError(os.MkdirAll(filepath.Join(root, ".jj"), 0o755))
				sub := filepath.Join(root, "abed", "films")
				r.NoError(os.MkdirAll(sub, 0o755))
				return sub, root
			},
			wantKind:   "jj",
			wantBranch: "",
		},
		"colocated jj and git directory reports jj and git branch": {
			setup: func(t *testing.T, root string) (string, string) {
				r := require.New(t)
				r.NoError(os.MkdirAll(filepath.Join(root, ".jj"), 0o755))
				r.NoError(os.MkdirAll(filepath.Join(root, ".git"), 0o755))
				r.NoError(os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/britta/protest\n"), 0o644))
				return root, root
			},
			wantKind:   "jj",
			wantBranch: "britta/protest",
		},
		"no vcs directory": {
			setup: func(t *testing.T, root string) (string, string) {
				return root, ""
			},
			wantKind:   "",
			wantBranch: "",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing-kubeconfig"))
			t.Setenv("AWS_PROFILE", "")
			t.Setenv("VIRTUAL_ENV", "")
			t.Setenv("DOCKER_HOST", "")

			cwd, vcsRoot := tc.setup(t, t.TempDir())
			got := Collect(cwd, vcsRoot)
			r.Equal(tc.wantKind, got.VCSKind)
			r.Equal(tc.wantBranch, got.VCSBranch)
		})
	}
}

func TestCollectKubeContextAndEnvVars(t *testing.T) {
	tests := map[string]struct {
		kubeConfigContent string
		multiKubeConfig   bool
		useDefaultHome    bool
		awsProfile        string
		virtualEnv        string
		dockerHost        string
		want              AmbientContext
	}{
		"KUBECONFIG single file with yaml comments and quotes": {
			kubeConfigContent: strings.Join([]string{
				"apiVersion: v1",
				"kind: Config",
				`current-context: "greendale-studyroom" # dean approved`,
				"clusters: []",
			}, "\n"),
			awsProfile: "troy-barnes",
			virtualEnv: "/Users/troy/devel/greendale/.venv",
			dockerHost: "unix:///var/run/docker.sock",
			want: AmbientContext{
				KubeContext: "greendale-studyroom",
				AWSProfile:  "troy-barnes",
				VirtualEnv:  ".venv",
				DockerHost:  "unix:///var/run/docker.sock",
			},
		},
		"KUBECONFIG colon separated picks first file": {
			kubeConfigContent: "current-context: pillow-town-ctx\n",
			multiKubeConfig:   true,
			want: AmbientContext{
				KubeContext: "pillow-town-ctx",
			},
		},
		"JSON kubeconfig fallback": {
			kubeConfigContent: `{"apiVersion":"v1","current-context":"blanket-fort-json"}`,
			want: AmbientContext{
				KubeContext: "blanket-fort-json",
			},
		},
		"default HOME kube config when KUBECONFIG unset": {
			kubeConfigContent: "current-context: jeff-winger-cluster",
			useDefaultHome:    true,
			want: AmbientContext{
				KubeContext: "jeff-winger-cluster",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			tmp := t.TempDir()

			switch {
			case tc.useDefaultHome:
				t.Setenv("HOME", tmp)
				t.Setenv("KUBECONFIG", "")
				kubeDir := filepath.Join(tmp, ".kube")
				r.NoError(os.MkdirAll(kubeDir, 0o755))
				r.NoError(os.WriteFile(filepath.Join(kubeDir, "config"), []byte(tc.kubeConfigContent), 0o600))
			default:
				firstCfg := filepath.Join(tmp, "kube-first.yaml")
				r.NoError(os.WriteFile(firstCfg, []byte(tc.kubeConfigContent), 0o600))
				kubeEnv := firstCfg
				if tc.multiKubeConfig {
					secondCfg := filepath.Join(tmp, "kube-second.yaml")
					r.NoError(os.WriteFile(secondCfg, []byte("current-context: city-college-ctx\n"), 0o600))
					kubeEnv = firstCfg + string(filepath.ListSeparator) + secondCfg
				}
				t.Setenv("KUBECONFIG", kubeEnv)
			}

			t.Setenv("AWS_PROFILE", tc.awsProfile)
			t.Setenv("VIRTUAL_ENV", tc.virtualEnv)
			t.Setenv("DOCKER_HOST", tc.dockerHost)

			got := Collect(tmp, "")
			r.Equal(tc.want, got)
		})
	}
}

func TestAmbientContextFormatAndJSON(t *testing.T) {
	tests := map[string]struct {
		ctx        AmbientContext
		wantFormat string
		wantJSON   map[string]string
	}{
		"empty context": {
			ctx:        AmbientContext{},
			wantFormat: "",
			wantJSON:   map[string]string{},
		},
		"full context": {
			ctx: AmbientContext{
				VCSKind:     "git",
				VCSBranch:   "greendale/main",
				KubeContext: "studyroom-prod",
				AWSProfile:  "dean-pelton",
				VirtualEnv:  "venv-312",
				DockerHost:  "tcp://127.0.0.1:2375",
			},
			wantFormat: "vcs=git(greendale/main), kube=studyroom-prod, aws=dean-pelton, venv=venv-312, docker=tcp://127.0.0.1:2375",
			wantJSON: map[string]string{
				"vcs_kind":     "git",
				"vcs_branch":   "greendale/main",
				"kube_context": "studyroom-prod",
				"aws_profile":  "dean-pelton",
				"virtual_env":  "venv-312",
				"docker_host":  "tcp://127.0.0.1:2375",
			},
		},
		"jj without branch": {
			ctx: AmbientContext{
				VCSKind: "jj",
			},
			wantFormat: "vcs=jj",
			wantJSON: map[string]string{
				"vcs_kind": "jj",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.wantFormat, tc.ctx.Format())

			var decoded map[string]string
			r.NoError(json.Unmarshal([]byte(tc.ctx.JSON()), &decoded))
			r.Equal(tc.wantJSON, decoded)
		})
	}
}
