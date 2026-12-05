package skills

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiscoverAndOverride(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	globalDir := filepath.Join(tmp, "global-skills")
	projectRoot := filepath.Join(tmp, "project")

	r.NoError(os.MkdirAll(filepath.Join(globalDir, "deploy"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(globalDir, "deploy", "SKILL.md"), []byte(`---
name: deploy
description: Global deploy
---
Global body $ARGUMENTS
`), 0o600))

	r.NoError(os.MkdirAll(filepath.Join(globalDir, "secret-only"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(globalDir, "secret-only", "SKILL.md"), []byte(`---
disable-model-invocation: true
---
First paragraph fallback description.

Second paragraph.
`), 0o600))

	r.NoError(os.MkdirAll(filepath.Join(projectRoot, ".asksh", "skills", "deploy"), 0o755))
	r.NoError(os.WriteFile(filepath.Join(projectRoot, ".asksh", "skills", "deploy", "SKILL.md"), []byte(`---
name: deploy
description: Project deploy
---
Project body $ARGUMENTS
`), 0o600))

	reg := Discover(projectRoot, globalDir)
	all := reg.All()
	r.Len(all, 2)

	deploy, ok := reg.Get("deploy")
	r.True(ok)
	r.Equal("Project deploy", deploy.Description)
	r.Equal("Project body $ARGUMENTS", deploy.Body)

	secret, ok := reg.Get("secret-only")
	r.True(ok)
	r.True(secret.DisableModelInvocation)
	r.Equal("First paragraph fallback description.", secret.Description)

	summaries, overflow := reg.ModelSummaries(DefaultBudgetChars)
	r.Empty(overflow)
	r.Len(summaries, 1)
	r.Equal("deploy", summaries[0].Name)
}

func TestModelSummariesBudget(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	for _, name := range []string{"alpha", "beta"} {
		dir := filepath.Join(tmp, name)
		r.NoError(os.MkdirAll(dir, 0o755))
		r.NoError(os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\ndescription: "+strings.Repeat("x", 60)+"\n---\nBody\n"), 0o600))
	}

	reg := Discover("", tmp)
	summaries, overflow := reg.ModelSummaries(80)
	r.Len(summaries, 1)
	r.Equal([]string{"beta"}, overflow)
}

func TestRenderArgumentsAndDynamicCommands(t *testing.T) {
	r := require.New(t)
	s := Skill{
		Name: "greet",
		Body: "Hello $ARGUMENTS!\nInline: !`printf troy`\n\n```!\nprintf abed\n```",
	}
	r.True(HasDynamicCommands(s.Body))

	out, err := Render(context.Background(), s, "Greendale", t.TempDir())
	r.NoError(err)
	r.Equal("Hello Greendale!\nInline: troy\n\nabed", out)

	s2 := Skill{
		Name: "plain",
		Body: "Static instructions",
	}
	r.False(HasDynamicCommands(s2.Body))
	out2, err := Render(context.Background(), s2, "extra", t.TempDir())
	r.NoError(err)
	r.Equal("Static instructions\n\nARGUMENTS: extra", out2)
}
