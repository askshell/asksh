package updater

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCacheRoundTripAndErrors(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "update.json")

	_, ok := LoadCache(path)
	r.False(ok)

	want := CheckCache{
		Latest:    "0.2.0",
		CheckedAt: time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC),
	}
	r.NoError(SaveCache(path, want))

	got, ok := LoadCache(path)
	r.True(ok)
	r.Equal(want.Latest, got.Latest)
	r.True(want.CheckedAt.Equal(got.CheckedAt))

	r.NoError(os.WriteFile(path, []byte("{corrupt"), 0o600))
	_, ok = LoadCache(path)
	r.False(ok)
}

func TestCheckDisabled(t *testing.T) {
	tests := map[string]struct {
		val  string
		want bool
	}{
		"unset or empty": {val: "", want: false},
		"zero":           {val: "0", want: false},
		"false":          {val: "false", want: false},
		"FALSE":          {val: "FALSE", want: false},
		"no":             {val: "no", want: false},
		"NO":             {val: "NO", want: false},
		"one":            {val: "1", want: true},
		"true":           {val: "true", want: true},
		"yes":            {val: "yes", want: true},
		"arbitrary":      {val: "off", want: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			t.Setenv(EnvNoUpdateCheck, tc.val)
			r.Equal(tc.want, CheckDisabled())
		})
	}
}
