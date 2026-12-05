package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rselbach/asksh/internal/config"
	"github.com/rselbach/asksh/internal/llm"
	"github.com/rselbach/asksh/internal/permissions"
	"github.com/rselbach/asksh/internal/skills"
	"github.com/rselbach/asksh/internal/tools"
	"github.com/stretchr/testify/require"
)

func hasEffect(effects []Effect, kind EffectKind) (Effect, bool) {
	for _, e := range effects {
		if e.Kind == kind {
			return e, true
		}
	}
	return Effect{}, false
}

func TestSuggestCommandFlowAndOpenAIPairing(t *testing.T) {
	r := require.New(t)
	cfg := &config.Config{Model: "test"}
	fsm := NewFSM(cfg, nil, skills.Discover("", ""), t.TempDir(), "", "", nil, 0)

	effs := fsm.SubmitPrompt("find large files")
	r.Equal(StateStreaming, fsm.State)
	_, ok := hasEffect(effs, EffectStartStream)
	r.True(ok)

	fsm.OnTextDelta("Here is a find command:")
	fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_suggest",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "suggest_command",
			Arguments: `{"command":"find . -size +50M","danger":"low","confidence":"high"}`,
		},
	}})

	effs = fsm.OnStreamDone()
	r.Equal(StateIdle, fsm.State)
	// No second round-trip after suggest_command alone.
	_, startsAgain := hasEffect(effs, EffectStartStream)
	r.False(startsAgain)

	sc, ok := fsm.LatestSuggestedCommand()
	r.True(ok)
	r.Equal("find . -size +50M", sc.Command)
	r.False(sc.IsDangerous())

	// Verify OpenAI pairing invariant: tool_call is followed by matching tool result.
	msgs := EventsToLLMMessages(fsm.Events, DefaultContextMaxChars)
	r.Len(msgs, 3)
	r.Equal("user", msgs[0].Role)
	r.Equal("assistant", msgs[1].Role)
	r.Len(msgs[1].ToolCalls, 1)
	r.Equal("tool", msgs[2].Role)
	r.Equal("call_suggest", msgs[2].ToolCallID)

	// Enter executes safe command immediately.
	execEffs := fsm.ExecuteSuggested()
	exitEff, ok := hasEffect(execEffs, EffectExit)
	r.True(ok)
	r.Equal(ExitExecute, exitEff.ExitAction)
	r.Equal("find . -size +50M", exitEff.ExitCmd)
}

func TestDangerousCommandDoubleConfirmAndTimeout(t *testing.T) {
	r := require.New(t)
	fsm := NewFSM(&config.Config{}, nil, nil, t.TempDir(), "", "", nil, 0)

	fsm.SubmitPrompt("wipe build")
	fsm.OnToolCallsReady([]llm.ToolCall{{
		ID:   "call_danger",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      "suggest_command",
			Arguments: `{"command":"rm -rf ./dist","danger":"high","danger_notes":"Deletes dist","confidence":"high"}`,
		},
	}})
	fsm.OnStreamDone()
	r.Equal(StateIdle, fsm.State)

	// First Enter arms confirmation.
	eff1 := fsm.ExecuteSuggested()
	r.Equal(StateConfirmDanger, fsm.State)
	timeoutEff, ok := hasEffect(eff1, EffectScheduleDangerTimeout)
	r.True(ok)

	// Stale timeout ignored; matching timeout cancels confirmation.
	fsm.OnDangerTimeout(timeoutEff.TimeoutID + 99)
	r.Equal(StateConfirmDanger, fsm.State)
	fsm.OnDangerTimeout(timeoutEff.TimeoutID)
	r.Equal(StateIdle, fsm.State)

	// Double Enter executes.
	fsm.ExecuteSuggested()
	r.Equal(StateConfirmDanger, fsm.State)
	eff2 := fsm.ExecuteSuggested()
	exitEff, ok := hasEffect(eff2, EffectExit)
	r.True(ok)
	r.Equal(ExitExecute, exitEff.ExitAction)
	r.Equal("rm -rf ./dist", exitEff.ExitCmd)
}

func TestToolPermissionsAskAllowDenyAndContinue(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	permFile := filepath.Join(tmp, ".asksh", "permissions.toml")
	r.NoError(os.MkdirAll(filepath.Dir(permFile), 0o755))
	r.NoError(os.WriteFile(permFile, []byte(`
[permissions]
deny = ["Read(.env)"]
`), 0o600))

	perms, err := permissions.NewResolver(tmp, "")
	r.NoError(err)

	fsm := NewFSM(&config.Config{}, perms, nil, tmp, tmp, "", nil, 0)
	fsm.SubmitPrompt("check files and history")
	fsm.OnToolCallsReady([]llm.ToolCall{
		{
			ID:   "c1",
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      "read_file",
				Arguments: `{"file_path":".env"}`,
			},
		},
		{
			ID:   "c2",
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      "shell_history",
				Arguments: `{"query":"docker"}`,
			},
		},
	})
	fsm.OnStreamDone()

	// c1 is denied by rules, so FSM advances directly to c2 asking user.
	r.Equal(StateAwaitingPermission, fsm.State)
	cur, ok := fsm.CurrentPermissionTool()
	r.True(ok)
	r.Equal("c2", cur.ID)

	effs := fsm.ResolvePermission(PermAllowOnce)
	r.Equal(StateRunningTools, fsm.State)
	execEff, ok := hasEffect(effs, EffectExecuteTool)
	r.True(ok)
	r.Equal("c2", execEff.Tool.ID)

	doneEffs := fsm.OnToolCompleted("c2", tools.Outcome{Content: "docker ps"})
	r.Equal(StateStreaming, fsm.State)
	_, restarts := hasEffect(doneEffs, EffectStartStream)
	r.True(restarts)
}

func TestCancelErrorRetryAndSlashNew(t *testing.T) {
	r := require.New(t)
	fsm := NewFSM(&config.Config{Model: "m1"}, nil, skills.Discover("", ""), t.TempDir(), "", "", nil, 0)

	fsm.SubmitPrompt("hello")
	effs := fsm.OnStreamError(errors.New("boom"))
	_ = effs
	r.Equal(StateError, fsm.State)
	r.Equal("boom", fsm.LastError)

	retryEffs := fsm.Retry()
	r.Equal(StateStreaming, fsm.State)
	_, ok := hasEffect(retryEffs, EffectStartStream)
	r.True(ok)

	// Cancel streaming keeps partial text and exits streaming.
	fsm.OnTextDelta("partial")
	cancelEffs := fsm.Cancel()
	r.Equal(StateIdle, fsm.State)
	_, ok = hasEffect(cancelEffs, EffectCancelStream)
	r.True(ok)

	newEffs := fsm.SubmitPrompt("/new")
	r.Equal(StateIdle, fsm.State)
	r.Empty(fsm.Events)
	_, ok = hasEffect(newEffs, EffectArchiveSession)
	r.True(ok)
}
