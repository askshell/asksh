package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/history"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool {
	return &v
}

func TestDefaultRegistryDefinitionsAndCapabilities(t *testing.T) {
	reg := NewDefaultRegistry()

	tests := map[string]struct {
		caps       config.Capabilities
		hasHistory bool
		hasSkills  bool
		wantNames  []string
	}{
		"all enabled": {
			caps:       config.Capabilities{},
			hasHistory: true,
			hasSkills:  true,
			wantNames: []string{
				"suggest_command",
				"propose_plan",
				"read_file",
				"edit_file",
				"write_file",
				"shell_history",
				"execute_shell_command",
				"load_skill",
				"grep_files",
				"glob_files",
				"command_help",
			},
		},
		"file tools disabled": {
			caps: config.Capabilities{
				EnableFileTools: boolPtr(false),
			},
			hasHistory: true,
			hasSkills:  true,
			wantNames: []string{
				"suggest_command",
				"propose_plan",
				"shell_history",
				"execute_shell_command",
				"load_skill",
				"command_help",
			},
		},
		"no history or skills": {
			caps: config.Capabilities{
				EnableCommandExecution: boolPtr(false),
			},
			hasHistory: false,
			hasSkills:  false,
			wantNames: []string{
				"suggest_command",
				"propose_plan",
				"read_file",
				"edit_file",
				"write_file",
				"grep_files",
				"glob_files",
				"command_help",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			defs := reg.Definitions(tc.caps, tc.hasHistory, tc.hasSkills)
			got := make([]string, len(defs))
			for i, d := range defs {
				got[i] = d.Function.Name
			}
			r.Equal(tc.wantNames, got)
		})
	}
}

type stubTool struct {
	name     string
	readOnly bool
}

func (s stubTool) Name() string { return s.name }
func (s stubTool) Schema() llm.ToolDefinition {
	return llm.ToolDefinition{
		Type: "function",
		Function: llm.FunctionSchema{
			Name:        s.name,
			Description: "Stub tool for Greendale tests",
			Parameters:  map[string]any{"type": "object"},
		},
	}
}
func (s stubTool) ReadOnly() bool                                { return s.readOnly }
func (s stubTool) Enabled(_ config.Capabilities, _, _ bool) bool { return true }
func (s stubTool) Permission(_, _ string) (permissions.Request, permissions.Rule, string) {
	return permissions.Request{Kind: permissions.ToolKind("Stub")}, permissions.Rule{Tool: "Stub"}, "stub"
}
func (s stubTool) Execute(_ context.Context, argsJSON string, _ ExecEnv) Outcome {
	return Outcome{Content: "stub:" + argsJSON}
}

func TestRegistryRegisterUnregisterAndConcurrency(t *testing.T) {
	r := require.New(t)
	reg := NewRegistry()

	reg.Register(stubTool{name: "blanket_fort", readOnly: true})
	reg.Register(stubTool{name: "pillow_fort", readOnly: false})
	// Re-registering preserves original position.
	reg.Register(stubTool{name: "blanket_fort", readOnly: false})

	r.False(reg.IsReadOnly("blanket_fort"))
	r.False(reg.IsReadOnly("missing_tool"))

	defs := reg.Definitions(config.Capabilities{}, false, false)
	r.Len(defs, 4)
	r.Equal("suggest_command", defs[0].Function.Name)
	r.Equal("propose_plan", defs[1].Function.Name)
	r.Equal("blanket_fort", defs[2].Function.Name)
	r.Equal("pillow_fort", defs[3].Function.Name)

	reg.Unregister("blanket_fort")
	_, ok := reg.Get("blanket_fort")
	r.False(ok)

	out := reg.Execute(context.Background(), "missing_tool", "{}", ExecEnv{})
	r.True(out.IsError)
	r.Contains(out.Content, "Unknown tool")

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			toolName := fmt.Sprintf("study_group_%d", id%4)
			reg.Register(stubTool{name: toolName, readOnly: true})
			_ = reg.IsReadOnly(toolName)
			_, _, _, _ = reg.PermissionFor(toolName, `{}`, "")
			_ = reg.Definitions(config.Capabilities{}, true, true)
			_ = reg.Execute(context.Background(), toolName, `{"dean":"pelton"}`, ExecEnv{})
		}(i)
	}
	wg.Wait()
}

func TestRegistryExecuteBuiltinTools(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	reg := NewDefaultRegistry()

	histPath := filepath.Join(tmp, "zsh_history")
	r.NoError(os.WriteFile(histPath, []byte(": 1700000000:0;echo troy and abed\n"), 0o600))

	skillDir := filepath.Join(tmp, ".asksh", "skills", "study-room")
	r.NoError(os.MkdirAll(skillDir, 0o755))
	r.NoError(os.WriteFile(
		filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: study-room\ndescription: Study Room F notes\n---\nMeet at Study Room F.\n"),
		0o600,
	))

	env := ExecEnv{
		WorkDir:   tmp,
		UserShell: "sh",
		Tracker:   NewFileReadTracker(),
		Snapshots: NewSnapshotStore(filepath.Join(tmp, "snapshots")),
		History:   history.NewStore(histPath),
		Skills:    skills.Discover(tmp, ""),
	}

	writeOut := reg.Execute(context.Background(), "write_file", `{"file_path":"roster.txt","content":"Troy Barnes\nAbed Nadir\n"}`, env)
	r.False(writeOut.IsError)
	r.Contains(writeOut.Content, "Created")

	readOut := reg.Execute(context.Background(), "read_file", `{"file_path":"roster.txt","offset":0,"limit":10}`, env)
	r.False(readOut.IsError)
	r.Contains(readOut.Content, "1\tTroy Barnes")

	editOut := reg.Execute(context.Background(), "edit_file", `{"file_path":"roster.txt","old_string":"Abed Nadir","new_string":"Annie Edison"}`, env)
	r.False(editOut.IsError)
	r.Contains(editOut.Content, "Edited")

	histOut := reg.Execute(context.Background(), "shell_history", `{"query":"troy"}`, env)
	r.False(histOut.IsError)
	r.Contains(histOut.Content, "troy and abed")

	skillOut := reg.Execute(context.Background(), "load_skill", `{"name":"study-room"}`, env)
	r.False(skillOut.IsError)
	r.Contains(skillOut.Content, "Meet at Study Room F.")

	shellOut := reg.Execute(context.Background(), "execute_shell_command", `{"command":"printf 'greendale'"}`, env)
	r.False(shellOut.IsError)
	r.Contains(shellOut.Content, "greendale")
}

func TestRegistryPermissionsMapping(t *testing.T) {
	tmp := t.TempDir()
	resolvedTmp := ResolveToolPath(tmp)
	resolvedFile := filepath.Join(resolvedTmp, "notes.txt")

	reg := NewDefaultRegistry()

	tests := map[string]struct {
		tool         string
		argsJSON     string
		wantOK       bool
		wantReadOnly bool
		wantKind     permissions.ToolKind
		wantRule     permissions.Rule
	}{
		"read_file": {
			tool:         "read_file",
			argsJSON:     `{"file_path":"notes.txt"}`,
			wantOK:       true,
			wantReadOnly: true,
			wantKind:     permissions.ToolRead,
			wantRule:     permissions.Rule{Tool: "Read", Scope: resolvedFile, HasScope: true},
		},
		"edit_file": {
			tool:         "edit_file",
			argsJSON:     `{"file_path":"notes.txt"}`,
			wantOK:       true,
			wantReadOnly: false,
			wantKind:     permissions.ToolWrite,
			wantRule:     permissions.Rule{Tool: "Write", Scope: resolvedFile, HasScope: true},
		},
		"write_file": {
			tool:         "write_file",
			argsJSON:     `{"file_path":"notes.txt"}`,
			wantOK:       true,
			wantReadOnly: false,
			wantKind:     permissions.ToolWrite,
			wantRule:     permissions.Rule{Tool: "Write", Scope: resolvedFile, HasScope: true},
		},
		"shell_history": {
			tool:         "shell_history",
			argsJSON:     `{"query":"paintball"}`,
			wantOK:       true,
			wantReadOnly: true,
			wantKind:     permissions.ToolShellHistory,
			wantRule:     permissions.Rule{Tool: "ShellHistory"},
		},
		"execute_shell_command": {
			tool:         "execute_shell_command",
			argsJSON:     `{"command":"git status"}`,
			wantOK:       true,
			wantReadOnly: false,
			wantKind:     permissions.ToolShell,
			wantRule:     permissions.Rule{Tool: "Shell", Scope: "git status", HasScope: true},
		},
		"load_skill": {
			tool:         "load_skill",
			argsJSON:     `{"name":"study-room"}`,
			wantOK:       true,
			wantReadOnly: true,
			wantKind:     permissions.ToolLoadSkill,
			wantRule:     permissions.Rule{Tool: "LoadSkill"},
		},
		"grep_files default path": {
			tool:         "grep_files",
			argsJSON:     `{"pattern":"Greendale"}`,
			wantOK:       true,
			wantReadOnly: true,
			wantKind:     permissions.ToolRead,
			wantRule:     permissions.Rule{Tool: "Read", Scope: resolvedTmp, HasScope: true},
		},
		"glob_files subpath": {
			tool:         "glob_files",
			argsJSON:     `{"pattern":"**/*.go","path":"notes.txt"}`,
			wantOK:       true,
			wantReadOnly: true,
			wantKind:     permissions.ToolRead,
			wantRule:     permissions.Rule{Tool: "Read", Scope: resolvedFile, HasScope: true},
		},
		"command_help": {
			tool:         "command_help",
			argsJSON:     `{"command":"  git   commit  "}`,
			wantOK:       true,
			wantReadOnly: true,
			wantKind:     permissions.ToolKind("CommandHelp"),
			wantRule:     permissions.Rule{Tool: "CommandHelp", Scope: "git commit", HasScope: true},
		},
		"unknown tool": {
			tool:         "air_conditioning_repair",
			argsJSON:     `{}`,
			wantOK:       false,
			wantReadOnly: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			req, rule, summary, ok := reg.PermissionFor(tc.tool, tc.argsJSON, tmp)
			r.Equal(tc.wantOK, ok)
			r.Equal(tc.wantReadOnly, reg.IsReadOnly(tc.tool))
			if !tc.wantOK {
				return
			}
			r.Equal(tc.wantKind, req.Kind)
			r.Equal(tc.wantRule, rule)
			r.NotEmpty(summary)
		})
	}

	t.Run("resolver enforces Read rule for grep_files and glob_files", func(t *testing.T) {
		r := require.New(t)
		permDir := filepath.Join(tmp, ".asksh")
		r.NoError(os.MkdirAll(permDir, 0o755))
		permContent := fmt.Sprintf("[permissions]\nallow = [%q]\n", "Read("+resolvedTmp+"/**)")
		r.NoError(os.WriteFile(filepath.Join(permDir, "permissions.toml"), []byte(permContent), 0o600))

		resolver, err := permissions.NewResolver(tmp, "")
		r.NoError(err)

		grepReq, _, _, ok := reg.PermissionFor("grep_files", `{"pattern":"Troy"}`, tmp)
		r.True(ok)
		r.Equal(permissions.Allow, resolver.Check(grepReq))

		globReq, _, _, ok := reg.PermissionFor("glob_files", `{"pattern":"**/*.txt"}`, tmp)
		r.True(ok)
		r.Equal(permissions.Allow, resolver.Check(globReq))
	})
}

func TestGrepFiles(t *testing.T) {
	r := require.New(t)
	root := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(root, rel)
		r.NoError(os.MkdirAll(filepath.Dir(full), 0o755))
		r.NoError(os.WriteFile(full, data, 0o600))
	}

	mustWrite("study_group.txt", []byte("Troy Barnes\nAbed Nadir\nStudy Room[F]\n"))
	mustWrite("sub/dean.go", []byte("package sub\n// Greendale Community College\nfunc Dean() string { return \"Pelton\" }\n"))
	mustWrite("sub/notes.md", []byte("greendale paintball\n"))
	mustWrite(".git/HEAD", []byte("Troy Barnes in git\n"))
	mustWrite(".jj/repo/store", []byte("Troy Barnes in jj\n"))
	mustWrite("node_modules/pkg/index.js", []byte("Troy Barnes in node_modules\n"))
	mustWrite(".build/out.txt", []byte("Troy Barnes in build\n"))
	mustWrite("binary.dat", []byte("Troy Barnes\x00binary payload\n"))
	mustWrite("many.txt", []byte("chang 1\nchang 2\nchang 3\nchang 4\n"))

	reg := NewDefaultRegistry()
	env := ExecEnv{WorkDir: root}

	tests := map[string]struct {
		args        map[string]any
		wantErr     bool
		wantInclude []string
		wantExclude []string
	}{
		"regex search skips vcs node_modules hidden build and binary": {
			args: map[string]any{
				"pattern": "Troy.*Barnes",
			},
			wantInclude: []string{"study_group.txt:1: Troy Barnes"},
			wantExclude: []string{".git", ".jj", "node_modules", ".build", "binary.dat"},
		},
		"case insensitive with glob filter": {
			args: map[string]any{
				"pattern":          "GREENDALE",
				"glob":             "*.md",
				"case_insensitive": true,
			},
			wantInclude: []string{"sub/notes.md:1: greendale paintball"},
			wantExclude: []string{"sub/dean.go"},
		},
		"literal search with regex metacharacters": {
			args: map[string]any{
				"pattern": "Room[F]",
				"literal": true,
			},
			wantInclude: []string{"study_group.txt:3: Study Room[F]"},
		},
		"max_results truncates accurately": {
			args: map[string]any{
				"pattern":     "chang",
				"max_results": 2,
			},
			wantInclude: []string{"many.txt:1: chang 1", "many.txt:2: chang 2", "truncated at 2 matches"},
			wantExclude: []string{"many.txt:3"},
		},
		"exact match count equal to max_results does not claim truncation": {
			args: map[string]any{
				"pattern":     "Pelton",
				"max_results": 1,
			},
			wantInclude: []string{"sub/dean.go:3:"},
			wantExclude: []string{"truncated"},
		},
		"single file path": {
			args: map[string]any{
				"pattern": "Abed",
				"path":    "study_group.txt",
			},
			wantInclude: []string{"study_group.txt:2: Abed Nadir"},
		},
		"no matches": {
			args: map[string]any{
				"pattern": "CityCollegeWins",
			},
			wantInclude: []string{"No matches found."},
		},
		"invalid regex": {
			args: map[string]any{
				"pattern": "[unclosed",
			},
			wantErr: true,
		},
		"empty pattern": {
			args: map[string]any{
				"pattern": "",
			},
			wantErr: true,
		},
		"missing path": {
			args: map[string]any{
				"pattern": "Troy",
				"path":    "does_not_exist",
			},
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			raw, err := json.Marshal(tc.args)
			r.NoError(err)

			out := reg.Execute(context.Background(), "grep_files", string(raw), env)
			r.Equal(tc.wantErr, out.IsError, out.Content)
			for _, sub := range tc.wantInclude {
				r.Contains(out.Content, sub)
			}
			for _, sub := range tc.wantExclude {
				r.NotContains(out.Content, sub)
			}
		})
	}
}

func TestGlobFiles(t *testing.T) {
	r := require.New(t)
	root := t.TempDir()
	mustTouch := func(rel string) {
		t.Helper()
		full := filepath.Join(root, rel)
		r.NoError(os.MkdirAll(filepath.Dir(full), 0o755))
		r.NoError(os.WriteFile(full, []byte("Greendale\n"), 0o600))
	}

	mustTouch("z_last.go")
	mustTouch("a_first.go")
	mustTouch("sub/middle.go")
	mustTouch("notes.txt")
	mustTouch(".git/ignored.go")
	mustTouch(".jj/ignored.go")
	mustTouch("node_modules/pkg/ignored.go")

	reg := NewDefaultRegistry()
	env := ExecEnv{WorkDir: root}

	tests := map[string]struct {
		args    map[string]any
		wantErr bool
		want    string
	}{
		"sorted doublestar go files skipping vcs and node_modules": {
			args: map[string]any{"pattern": "**/*.go"},
			want: "a_first.go\nsub/middle.go\nz_last.go",
		},
		"top-level pattern only": {
			args: map[string]any{"pattern": "*.go"},
			want: "a_first.go\nz_last.go",
		},
		"subpath root": {
			args: map[string]any{"pattern": "*.go", "path": "sub"},
			want: "middle.go",
		},
		"no matching files": {
			args: map[string]any{"pattern": "**/*.rs"},
			want: "No matching files found.",
		},
		"empty pattern": {
			args:    map[string]any{"pattern": ""},
			wantErr: true,
		},
		"invalid pattern": {
			args:    map[string]any{"pattern": "["},
			wantErr: true,
		},
		"missing dir": {
			args:    map[string]any{"pattern": "*.go", "path": "missing"},
			wantErr: true,
		},
		"path is file not dir": {
			args:    map[string]any{"pattern": "*.go", "path": "notes.txt"},
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			raw, err := json.Marshal(tc.args)
			r.NoError(err)

			out := reg.Execute(context.Background(), "glob_files", string(raw), env)
			r.Equal(tc.wantErr, out.IsError, out.Content)
			if !tc.wantErr {
				r.Equal(tc.want, out.Content)
			}
		})
	}

	t.Run("caps results at 200", func(t *testing.T) {
		r := require.New(t)
		capRoot := t.TempDir()
		for i := range 215 {
			p := filepath.Join(capRoot, fmt.Sprintf("file_%03d.txt", i))
			r.NoError(os.WriteFile(p, []byte("x"), 0o600))
		}
		out := reg.Execute(context.Background(), "glob_files", `{"pattern":"*.txt"}`, ExecEnv{WorkDir: capRoot})
		r.False(out.IsError)
		lines := strings.Split(out.Content, "\n")
		r.Len(lines, 201)
		r.Equal("file_000.txt", lines[0])
		r.Equal("file_199.txt", lines[199])
		r.Contains(lines[200], "truncated at 200 files")
	})
}

func TestStripOverstrikes(t *testing.T) {
	tests := map[string]struct {
		in   string
		want string
	}{
		"bold ascii": {
			in:   "N\bNA\bAM\bME\bE",
			want: "NAME",
		},
		"underline ascii": {
			in:   "_\bw_\bh_\be_\bn",
			want: "when",
		},
		"char then backspace then underscore": {
			in:   "a\b_b\b_",
			want: "ab",
		},
		"utf8 en-dash overstrike": {
			in:   "_\b– –\b–",
			want: "– –",
		},
		"leading backspace ignored": {
			in:   "\b\bTroy",
			want: "Troy",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, stripOverstrikes(tc.in))
		})
	}
}

func TestCommandHelpValidationAndExecution(t *testing.T) {
	reg := NewDefaultRegistry()

	t.Run("token validation rejects metacharacters and flags", func(t *testing.T) {
		badCommands := map[string]string{
			"empty":           "",
			"semicolon":       "ls; id",
			"pipe":            "ls | cat",
			"and":             "ls && id",
			"subshell":        "$(whoami)",
			"backticks":       "`whoami`",
			"redirect":        "ls > /tmp/out",
			"leading flag":    "git --exec-path=/tmp",
			"dash token":      "ls -la",
			"quotes":          `ls "foo"`,
			"newline":         "ls\nid",
			"too many tokens": "a b c d e f g h i",
		}
		for name, cmd := range badCommands {
			t.Run(name, func(t *testing.T) {
				r := require.New(t)
				args, err := json.Marshal(map[string]any{"command": cmd})
				r.NoError(err)
				out := reg.Execute(context.Background(), "command_help", string(args), ExecEnv{})
				r.True(out.IsError)
			})
		}
	})

	t.Run("invalid mode fails", func(t *testing.T) {
		r := require.New(t)
		out := reg.Execute(context.Background(), "command_help", `{"command":"go","mode":"tldr"}`, ExecEnv{})
		r.True(out.IsError)
		r.Contains(out.Content, "Invalid mode")
	})

	t.Run("mocked help, man fallback, and 16KB cap", func(t *testing.T) {
		r := require.New(t)
		binDir := t.TempDir()

		// Helper binary for --help and subcommand invocation.
		greendaleBin := filepath.Join(binDir, "greendale")
		greendaleScript := `#!/bin/sh
if [ "$1" = "paintball" ] && [ "$2" = "--help" ]; then
  printf 'greendale paintball --help: Study Room F rules\n'
  exit 0
fi
if [ "$1" = "huge" ] && [ "$2" = "--help" ]; then
  i=0
  while [ "$i" -lt 400 ]; do
    printf '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n'
    i=$((i+1))
  done
  exit 0
fi
if [ "$1" = "manonly" ] && [ "$2" = "--help" ]; then
  printf 'manonly: illegal option -- -\n' >&2
  exit 1
fi
exit 1
`
		r.NoError(os.WriteFile(greendaleBin, []byte(greendaleScript), 0o755))

		// Mock `man` script emitting nroff backspace overstrikes.
		manBin := filepath.Join(binDir, "man")
		manScript := `#!/bin/sh
if [ "$1" = "greendale-manonly" ]; then
  printf 'N\bNA\bAM\bME\bE\n     _\bg_\br_\be_\be_\bn_\bd_\ba_\bl_\be - Study Group Manual (MANWIDTH=%s)\n' "$MANWIDTH"
  exit 0
fi
printf 'No manual entry for %s\n' "$1" >&2
exit 1
`
		r.NoError(os.WriteFile(manBin, []byte(manScript), 0o755))

		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		helpOut := reg.Execute(context.Background(), "command_help", `{"command":"greendale paintball","mode":"help"}`, ExecEnv{})
		r.False(helpOut.IsError, helpOut.Content)
		r.Equal("greendale paintball --help: Study Room F rules", helpOut.Content)

		autoManOut := reg.Execute(context.Background(), "command_help", `{"command":"greendale manonly","mode":"auto"}`, ExecEnv{})
		r.False(autoManOut.IsError, autoManOut.Content)
		r.Contains(autoManOut.Content, "NAME")
		r.Contains(autoManOut.Content, "greendale - Study Group Manual (MANWIDTH=80)")

		hugeOut := reg.Execute(context.Background(), "command_help", `{"command":"greendale huge","mode":"help"}`, ExecEnv{})
		r.False(hugeOut.IsError, hugeOut.Content)
		r.LessOrEqual(len(hugeOut.Content), maxCommandHelpBytes)
		r.Contains(hugeOut.Content, "truncated at 16KB")
	})

	t.Run("real go command in auto mode", func(t *testing.T) {
		r := require.New(t)
		out := reg.Execute(context.Background(), "command_help", `{"command":"go"}`, ExecEnv{})
		r.False(out.IsError, out.Content)
		r.Contains(out.Content, "Go is a tool for managing Go source code.")
	})

	t.Run("context cancellation aborts promptly", func(t *testing.T) {
		r := require.New(t)
		binDir := t.TempDir()
		slowBin := filepath.Join(binDir, "slowcmd")
		r.NoError(os.WriteFile(slowBin, []byte("#!/bin/sh\nsleep 10\n"), 0o755))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		out := reg.Execute(ctx, "command_help", `{"command":"slowcmd","mode":"help"}`, ExecEnv{})
		r.True(out.IsError)
	})
}

type stubRemoteTarget struct {
	uri      string
	env      string
	files    map[string]string
	execCall *ShellCall
}

func (s *stubRemoteTarget) URI() string   { return s.uri }
func (s *stubRemoteTarget) Env() string   { return s.env }
func (s *stubRemoteTarget) IsLocal() bool { return false }

func (s *stubRemoteTarget) Exec(_ context.Context, call ShellCall, _ func([]string)) Outcome {
	c := call
	s.execCall = &c
	code := 0
	return Outcome{
		Content:  "Exit code: 0\n\nstdout:\nremote ok from " + s.uri,
		ExitCode: &code,
	}
}

func (s *stubRemoteTarget) ReadFile(_ context.Context, path string, _, _ int) Outcome {
	body, ok := s.files[path]
	if !ok {
		return Outcome{Content: "Error: file does not exist: " + path, IsError: true}
	}
	if body == "" {
		return Outcome{Content: ""}
	}
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d\t%s", i+1, line)
	}
	return Outcome{Content: b.String()}
}

func (s *stubRemoteTarget) WriteFile(_ context.Context, path, content string, overwrite bool) Outcome {
	if _, exists := s.files[path]; exists && !overwrite {
		return Outcome{Content: "File already exists: " + path, IsError: true}
	}
	s.files[path] = content
	return Outcome{Content: "Wrote " + path}
}

func TestRegistryRoutesToolsThroughRemoteTarget(t *testing.T) {
	r := require.New(t)
	reg := NewDefaultRegistry()

	remote := &stubRemoteTarget{
		uri: "ssh://troy@greendale.edu?env=prod",
		env: "prod",
		files: map[string]string{
			"/srv/roster.txt": "Troy Barnes\nAbed Nadir\n",
		},
	}
	env := ExecEnv{
		WorkDir: t.TempDir(),
		Target:  remote,
	}

	readOut := reg.Execute(context.Background(), "read_file", `{"file_path":"/srv/roster.txt"}`, env)
	r.False(readOut.IsError)
	r.Contains(readOut.Content, "1\tTroy Barnes")

	editOut := reg.Execute(context.Background(), "edit_file", `{"file_path":"/srv/roster.txt","old_string":"Abed Nadir","new_string":"Annie Edison"}`, env)
	r.False(editOut.IsError, editOut.Content)
	r.NotNil(editOut.EditPreview)
	r.Equal("Troy Barnes\nAnnie Edison\n", remote.files["/srv/roster.txt"])

	writeOut := reg.Execute(context.Background(), "write_file", `{"file_path":"/srv/new.txt","content":"Pop pop!\n"}`, env)
	r.False(writeOut.IsError, writeOut.Content)
	r.Equal("Pop pop!\n", remote.files["/srv/new.txt"])

	shellOut := reg.Execute(context.Background(), "execute_shell_command", `{"command":"uptime"}`, env)
	r.False(shellOut.IsError)
	r.Contains(shellOut.Content, "remote ok from ssh://troy@greendale.edu?env=prod")
	r.NotNil(remote.execCall)
	r.Empty(remote.execCall.Dir, "remote shell command should not inherit local WorkDir")
}
