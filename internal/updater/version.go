// Package updater checks for new asksh releases and performs atomic self-updates.
package updater

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Version represents a parsed semantic version.
type Version struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
}

// NormalizeVersion trims whitespace and a single optional leading "v".
func NormalizeVersion(raw string) string {
	s := strings.TrimSpace(raw)
	return strings.TrimPrefix(s, "v")
}

// ParseVersion parses a semantic version string such as "v0.1.0" or "0.0.0-abc1234".
func ParseVersion(raw string) (Version, error) {
	s := NormalizeVersion(raw)
	if s == "" {
		return Version{}, errors.New("empty version")
	}

	core, pre, hasPre := strings.Cut(s, "-")
	if hasPre && pre == "" {
		return Version{}, fmt.Errorf("invalid version %q: empty prerelease", raw)
	}

	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("invalid version %q: expected MAJOR.MINOR.PATCH", raw)
	}

	nums := make([]int, 3)
	for i, part := range parts {
		n, err := parseNonNegDigits(part)
		if err != nil {
			return Version{}, fmt.Errorf("invalid version %q: %w", raw, err)
		}
		nums[i] = n
	}

	return Version{
		Major:      nums[0],
		Minor:      nums[1],
		Patch:      nums[2],
		Prerelease: pre,
	}, nil
}

func parseNonNegDigits(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty version component")
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid component %q", s)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// IsReleaseVersion reports whether raw is a stable non-zero release version.
func IsReleaseVersion(raw string) bool {
	v, err := ParseVersion(raw)
	if err != nil {
		return false
	}
	if v.Prerelease != "" {
		return false
	}
	return v.Major != 0 || v.Minor != 0 || v.Patch != 0
}

// IsNewer reports whether candidate is a stable version strictly newer than current.
func IsNewer(candidate, current string) bool {
	cand, err := ParseVersion(candidate)
	if err != nil || cand.Prerelease != "" {
		return false
	}
	cur, err := ParseVersion(current)
	if err != nil {
		return false
	}
	if cand.Major != cur.Major {
		return cand.Major > cur.Major
	}
	if cand.Minor != cur.Minor {
		return cand.Minor > cur.Minor
	}
	return cand.Patch > cur.Patch
}
