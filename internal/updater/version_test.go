package updater

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseVersion(t *testing.T) {
	tests := map[string]struct {
		raw     string
		want    Version
		wantErr bool
	}{
		"bare semver": {
			raw:  "0.1.0",
			want: Version{Major: 0, Minor: 1, Patch: 0},
		},
		"leading v and whitespace": {
			raw:  "  v1.2.3  ",
			want: Version{Major: 1, Minor: 2, Patch: 3},
		},
		"with prerelease": {
			raw:  "0.0.0-abc1234",
			want: Version{Major: 0, Minor: 0, Patch: 0, Prerelease: "abc1234"},
		},
		"empty": {
			raw:     "",
			wantErr: true,
		},
		"double v": {
			raw:     "vv1.0.0",
			wantErr: true,
		},
		"missing patch": {
			raw:     "1.2",
			wantErr: true,
		},
		"trailing hyphen": {
			raw:     "1.2.3-",
			wantErr: true,
		},
		"non numeric": {
			raw:     "1.2.x",
			wantErr: true,
		},
		"signed component": {
			raw:     "1.+2.3",
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := ParseVersion(tc.raw)
			if tc.wantErr {
				r.Error(err)
				return
			}
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

func TestIsReleaseVersion(t *testing.T) {
	tests := map[string]struct {
		raw  string
		want bool
	}{
		"stable":            {raw: "0.1.0", want: true},
		"stable with v":     {raw: "v0.0.1", want: true},
		"zero":              {raw: "0.0.0", want: false},
		"dev build":         {raw: "0.0.0-abc1234", want: false},
		"prerelease tag":    {raw: "1.0.0-rc.1", want: false},
		"dev string":        {raw: "dev", want: false},
		"empty":             {raw: "", want: false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, IsReleaseVersion(tc.raw))
		})
	}
}

func TestIsNewer(t *testing.T) {
	tests := map[string]struct {
		candidate string
		current   string
		want      bool
	}{
		"newer patch":            {candidate: "0.1.1", current: "0.1.0", want: true},
		"newer minor with v":     {candidate: "v0.2.0", current: "0.1.9", want: true},
		"newer major":            {candidate: "1.0.0", current: "0.99.99", want: true},
		"equal":                  {candidate: "0.1.0", current: "v0.1.0", want: false},
		"older":                  {candidate: "0.1.0", current: "0.2.0", want: false},
		"candidate prerelease":   {candidate: "0.2.0-rc.1", current: "0.1.0", want: false},
		"current prerelease":     {candidate: "0.2.0", current: "0.1.0-rc.1", want: true},
		"invalid candidate":      {candidate: "bad", current: "0.1.0", want: false},
		"invalid current":        {candidate: "0.2.0", current: "dev", want: false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			r.Equal(tc.want, IsNewer(tc.candidate, tc.current))
		})
	}
}
