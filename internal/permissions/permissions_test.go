package permissions

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShellPatternMatching(t *testing.T) {
	tests := map[string]struct {
		cmd        string
		pattern    string
		prefixBare bool
		want       bool
	}{
		"wildcard_all":          {cmd: "ls -la", pattern: "*", want: true},
		"word_boundary_exact":   {cmd: "git commit", pattern: "git commit *", want: true},
		"word_boundary_args":    {cmd: "git commit -m hi", pattern: "git commit *", want: true},
		"word_boundary_no_sub":  {cmd: "git push", pattern: "git commit *", want: false},
		"ls_boundary_no_lsof":   {cmd: "lsof -i", pattern: "ls *", want: false},
		"ls_prefix_glob":        {cmd: "lsof -i", pattern: "ls*", want: true},
		"internal_wildcard":     {cmd: "git rebase --amend", pattern: "git * --amend", want: true},
		"bare_allow_exact":      {cmd: "git commit", pattern: "git commit", prefixBare: false, want: true},
		"bare_allow_no_args":    {cmd: "git commit -m msg", pattern: "git commit", prefixBare: false, want: false},
		"bare_deny_prefix_hits": {cmd: "rm -rf /", pattern: "rm", prefixBare: true, want: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			parsed := ParseShellCommand(tc.cmd)
			r.False(parsed.Opaque)
			r.NotEmpty(parsed.Subcommands)
			r.Equal(tc.want, MatchShellPattern(parsed.Subcommands[0].Words, tc.pattern, tc.prefixBare))
		})
	}
}

func TestCompoundShellPermissions(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	permFile := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
	r.NoError(os.WriteFile(permFile, []byte(`
[permissions]
allow = ["Shell(git status)", "Shell(git add *)", "Shell(npm test)"]
deny = ["Shell(rm)"]
`), 0o600))

	res, err := NewResolver(tmp, "")
	r.NoError(err)

	r.Equal(Allow, res.Check(Request{Kind: ToolShell, Command: "git add . && npm test"}))
	r.Equal(Deny, res.Check(Request{Kind: ToolShell, Command: "git add . && rm -rf /"}))
	r.Equal(Deny, res.Check(Request{Kind: ToolShell, Command: "echo $(rm -rf /tmp/x)"}))
	r.Equal(Ask, res.Check(Request{Kind: ToolShell, Command: "git status > ~/.bashrc"}))
	r.Equal(Ask, res.Check(Request{Kind: ToolShell, Command: "git status && ("}))
}

func TestHierarchyAndWriteImpliesRead(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	parent := filepath.Join(tmp, "repo")
	child := filepath.Join(parent, "sub")
	r.NoError(os.MkdirAll(filepath.Join(parent, ".asksh"), 0o755))
	r.NoError(os.MkdirAll(filepath.Join(child, ".asksh"), 0o755))

	globalFile := filepath.Join(tmp, "global.toml")
	r.NoError(os.WriteFile(globalFile, []byte(`
[permissions]
allow = ["ShellHistory"]
`), 0o600))

	r.NoError(os.WriteFile(filepath.Join(parent, ".asksh", "permissions.toml"), []byte(`
[permissions]
deny = ["Read(.env)"]
allow = ["Write(**/*.md)"]
`), 0o600))

	// Child allows .env read, overriding parent deny; also tests ask > deny > allow within a file.
	r.NoError(os.WriteFile(filepath.Join(child, ".asksh", "permissions.toml"), []byte(`
[permissions]
ask = ["Read(secret.txt)"]
deny = ["Read(secret.txt)"]
allow = ["Read(.env)", "Read(secret.txt)"]
`), 0o600))

	res, err := NewResolver(child, globalFile)
	r.NoError(err)

	r.Equal(Allow, res.Check(Request{Kind: ToolShellHistory}))
	r.Equal(Allow, res.Check(Request{Kind: ToolRead, FilePath: filepath.Join(child, ".env")}))
	r.Equal(Ask, res.Check(Request{Kind: ToolRead, FilePath: filepath.Join(child, "secret.txt")}))
	r.Equal(Allow, res.Check(Request{Kind: ToolRead, FilePath: filepath.Join(parent, "notes.md")}))
}

func TestSymlinkAndProjectScopeAndWriteRule(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	linkDir := filepath.Join(tmp, "link")
	r.NoError(os.MkdirAll(realDir, 0o755))
	r.NoError(os.Symlink(realDir, linkDir))

	permFile := filepath.Join(tmp, "permissions.toml")
	r.NoError(WriteRule(permFile, Rule{Tool: "Read", Scope: filepath.Join(realDir, "secret.txt"), HasScope: true}, "deny"))
	// Writing duplicate rule should not duplicate.
	r.NoError(WriteRule(permFile, Rule{Tool: "Read", Scope: filepath.Join(realDir, "secret.txt"), HasScope: true}, "deny"))

	res, err := NewResolver(tmp, permFile)
	r.NoError(err)
	r.Equal(Deny, res.Check(Request{Kind: ToolRead, FilePath: filepath.Join(linkDir, "secret.txt")}))

	home, err := os.UserHomeDir()
	r.NoError(err)
	r.Equal(ScopeHome, DetectProjectScope("", home))
	r.Equal(ScopeWorkspace, DetectProjectScope(tmp, tmp))
	r.Equal(ScopeDirectory, DetectProjectScope("", tmp))
}
