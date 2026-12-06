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

func TestCommandHelpAndMCPPermissions(t *testing.T) {
	tests := map[string]struct {
		toml string
		req  Request
		want Decision
	}{
		"command_help_default_ask": {
			toml: "",
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "git"},
			want: Ask,
		},
		"command_help_bare_allow": {
			toml: `[permissions]
allow = ["CommandHelp"]`,
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "grep"},
			want: Allow,
		},
		"command_help_wildcard_allow": {
			toml: `[permissions]
allow = ["CommandHelp(*)"]`,
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "awk"},
			want: Allow,
		},
		"command_help_exact_match": {
			toml: `[permissions]
allow = ["CommandHelp(git)"]`,
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "git"},
			want: Allow,
		},
		"command_help_exact_mismatch": {
			toml: `[permissions]
allow = ["CommandHelp(git)"]`,
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "git-lfs"},
			want: Ask,
		},
		"command_help_glob_match": {
			toml: `[permissions]
allow = ["CommandHelp(git*)"]`,
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "git-lfs"},
			want: Allow,
		},
		"command_help_doublestar_braces": {
			toml: `[permissions]
allow = ["CommandHelp({ls,cat})"]`,
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "cat"},
			want: Allow,
		},
		"command_help_deny_beats_allow": {
			toml: `[permissions]
allow = ["CommandHelp(*)"]
deny = ["CommandHelp(rm*)"]`,
			req:  Request{Kind: ToolCommandHelp, CommandHelpName: "rm"},
			want: Deny,
		},
		"mcp_default_ask": {
			toml: "",
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "study_room"},
			want: Ask,
		},
		"mcp_bare_allow": {
			toml: `[permissions]
allow = ["MCP"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "study_room"},
			want: Allow,
		},
		"mcp_wildcard_allow": {
			toml: `[permissions]
allow = ["MCP(*)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "paintball"},
			want: Allow,
		},
		"mcp_server_only_scope": {
			toml: `[permissions]
allow = ["MCP(greendale)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "study_room"},
			want: Allow,
		},
		"mcp_server_only_mismatch": {
			toml: `[permissions]
allow = ["MCP(greendale)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "citycollege", MCPTool: "study_room"},
			want: Ask,
		},
		"mcp_server_wildcard_tools": {
			toml: `[permissions]
allow = ["MCP(greendale/*)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "enroll"},
			want: Allow,
		},
		"mcp_server_exact_tool": {
			toml: `[permissions]
allow = ["MCP(greendale/study_room)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "study_room"},
			want: Allow,
		},
		"mcp_server_exact_tool_mismatch": {
			toml: `[permissions]
allow = ["MCP(greendale/study_room)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "paintball"},
			want: Ask,
		},
		"mcp_server_glob_tool": {
			toml: `[permissions]
allow = ["MCP(greendale/study_*)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "study_guide"},
			want: Allow,
		},
		"mcp_ask_overrides_deny_and_allow": {
			toml: `[permissions]
allow = ["MCP(greendale/*)"]
deny = ["MCP(greendale/paintball)"]
ask = ["MCP(greendale/paintball)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "paintball"},
			want: Ask,
		},
		"mcp_deny_server_tool": {
			toml: `[permissions]
allow = ["MCP(greendale/*)"]
deny = ["MCP(greendale/drop_table)"]`,
			req:  Request{Kind: ToolMCP, MCPServer: "greendale", MCPTool: "drop_table"},
			want: Deny,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			tmp := t.TempDir()
			if tc.toml != "" {
				permFile := filepath.Join(tmp, ".asksh", "permissions.toml")
				r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
				r.NoError(os.WriteFile(permFile, []byte(tc.toml), 0o600))
			}

			res, err := NewResolver(tmp, "")
			r.NoError(err)
			r.Equal(tc.want, res.Check(tc.req))
		})
	}
}

func TestTargetEnvPermissionOverrides(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	parent := filepath.Join(tmp, "greendale")
	child := filepath.Join(parent, "studyroom")
	r.NoError(os.MkdirAll(filepath.Join(parent, ".asksh"), 0o755))
	r.NoError(os.MkdirAll(filepath.Join(child, ".asksh"), 0o755))

	parentFile := filepath.Join(parent, ".asksh", "permissions.toml")
	r.NoError(os.WriteFile(parentFile, []byte(`
[permissions]
allow = ["Shell(docker ps)", "Shell(kubectl get *)", "Read(README.md)"]
deny = ["Shell(rm)"]

[targets.prod]
ask = ["Shell(kubectl get *)"]
deny = ["Shell(docker *)"]
allow = ["Read(status.txt)"]

[targets.staging]
allow = ["Shell(docker *)"]
`), 0o600))

	// Child overrides prod allow for kubectl get pods, while still inheriting other rules.
	childFile := filepath.Join(child, ".asksh", "permissions.toml")
	r.NoError(os.WriteFile(childFile, []byte(`
[targets.prod]
allow = ["Shell(kubectl get pods)"]
`), 0o600))

	res, err := NewResolver(child, "")
	r.NoError(err)

	tests := map[string]struct {
		req  Request
		want Decision
	}{
		"local allows docker ps": {
			req:  Request{Kind: ToolShell, Command: "docker ps"},
			want: Allow,
		},
		"prod denies docker ps": {
			req:  Request{Kind: ToolShell, Command: "docker ps", TargetEnv: "prod"},
			want: Deny,
		},
		"staging allows docker logs": {
			req:  Request{Kind: ToolShell, Command: "docker logs app", TargetEnv: "staging"},
			want: Allow,
		},
		"child prod allows kubectl get pods": {
			req:  Request{Kind: ToolShell, Command: "kubectl get pods", TargetEnv: "prod"},
			want: Allow,
		},
		"parent prod asks for kubectl get nodes": {
			req:  Request{Kind: ToolShell, Command: "kubectl get nodes", TargetEnv: "prod"},
			want: Ask,
		},
		"prod falls through to base permissions for README": {
			req:  Request{Kind: ToolRead, FilePath: filepath.Join(child, "README.md"), TargetEnv: "prod"},
			want: Allow,
		},
		"prod allows status.txt": {
			req:  Request{Kind: ToolRead, FilePath: filepath.Join(child, "status.txt"), TargetEnv: "prod"},
			want: Allow,
		},
		"local asks for status.txt when only allowed in prod": {
			req:  Request{Kind: ToolRead, FilePath: filepath.Join(child, "status.txt")},
			want: Ask,
		},
		"unknown env falls through to base permissions": {
			req:  Request{Kind: ToolShell, Command: "docker ps", TargetEnv: "dev"},
			want: Allow,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.New(t).Equal(tc.want, res.Check(tc.req))
		})
	}

	// WriteRule preserves existing [targets.<env>] tables.
	r.NoError(WriteRule(parentFile, Rule{Tool: "Shell", Scope: "git status", HasScope: true}, "allow"))
	resAfterWrite, err := NewResolver(parent, "")
	r.NoError(err)
	r.Equal(Deny, resAfterWrite.Check(Request{Kind: ToolShell, Command: "docker ps", TargetEnv: "prod"}))
	r.Equal(Allow, resAfterWrite.Check(Request{Kind: ToolShell, Command: "git status", TargetEnv: "prod"}))
}
