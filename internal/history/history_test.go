package history

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseZshHistoryAndMetafication(t *testing.T) {
	r := require.New(t)
	// Include metafied UTF-8 bytes for "é" (0xc3 0xa9 -> 0x83 0xe3 0x83 0x89)
	raw := []byte(": 1700000100:0;git status\n: 1700000200:2;echo \\\nhello\n: 1700000300:0;echo \x83\xe3\x83\x89\n")

	p := filepath.Join(t.TempDir(), ".zsh_history")
	r.NoError(os.WriteFile(p, raw, 0o600))

	store := NewStore(p)
	entries, truncated, err := store.Search("", 10)
	r.NoError(err)
	r.False(truncated)
	r.Len(entries, 3)
	r.Equal("echo é", entries[0].Command)
	r.Equal(time.Unix(1700000300, 0), entries[0].Timestamp)
	r.Equal("echo \nhello", entries[1].Command)
	r.Equal("git status", entries[2].Command)
}

func TestParseBashHistory(t *testing.T) {
	r := require.New(t)
	raw := "#1700000010\nls -la\nls -la\n#1700000020\ndocker ps\n"
	p := filepath.Join(t.TempDir(), ".bash_history")
	r.NoError(os.WriteFile(p, []byte(raw), 0o600))

	store := NewStore(p)
	last, err := store.Last()
	r.NoError(err)
	r.NotNil(last)
	r.Equal("docker ps", last.Command)
	r.Equal(time.Unix(1700000020, 0), last.Timestamp)

	entries, _, err := store.Search("", 10)
	r.NoError(err)
	r.Len(entries, 2)
}

func TestParseFishHistory(t *testing.T) {
	r := require.New(t)
	raw := "- cmd: echo troy\\nand\\\\abed\n  when: 1700000500\n- cmd: kubectl get pods\n  when: 1700000600\n"
	p := filepath.Join(t.TempDir(), "fish_history")
	r.NoError(os.WriteFile(p, []byte(raw), 0o600))

	store := NewStore(p)
	entries, _, err := store.Search("troy", 10)
	r.NoError(err)
	r.Len(entries, 1)
	r.Equal("echo troy\nand\\abed", entries[0].Command)
	r.Equal(time.Unix(1700000500, 0), entries[0].Timestamp)
}

func TestSmartCaseSubstringAndFuzzyRanking(t *testing.T) {
	r := require.New(t)
	raw := strings.Join([]string{
		": 1:0;docker buildx build --platform linux/amd64 -t greendale/studyroom:latest .",
		": 2:0;echo d_o_c_k_e_r_b_u_i_l_d_x",
		": 3:0;Go test ./...",
		": 4:0;go build ./...",
	}, "\n")
	p := filepath.Join(t.TempDir(), ".zsh_history")
	r.NoError(os.WriteFile(p, []byte(raw), 0o600))

	store := NewStore(p)

	// Smart-case: uppercase 'Go' matches only 'Go test ./...'
	upper, _, err := store.Search("Go", 10)
	r.NoError(err)
	r.Len(upper, 1)
	r.Equal("Go test ./...", upper[0].Command)

	// Substring match ranks before fuzzy subsequence match
	docker, _, err := store.Search("docker buildx", 10)
	r.NoError(err)
	r.Len(docker, 2)
	r.Contains(docker[0].Command, "docker buildx build")
	r.Contains(docker[1].Command, "d_o_c_k_e_r")
}

func TestFormatResultsTruncationAndClip(t *testing.T) {
	r := require.New(t)
	longCmd := "echo " + strings.Repeat("x", 700)
	out := FormatResults([]Entry{{Command: longCmd}}, true)
	r.Contains(out, "… [+105 chars]")
	r.Contains(out, "more matches exist")
}
