// Package permissions enforces layered permission rules for client tool calls.
package permissions

import (
	"fmt"
	"regexp"
	"strings"
)

var ruleRe = regexp.MustCompile(`^(\w+)(?:\((.*)\))?$`)

// Rule represents a single permission rule such as "Read(*.md)" or "Shell(git *)".
type Rule struct {
	Tool     string
	Scope    string
	HasScope bool
}

// ParseRule parses a rule string into a Rule.
func ParseRule(raw string) (Rule, error) {
	trimmed := strings.TrimSpace(raw)
	m := ruleRe.FindStringSubmatch(trimmed)
	if m == nil {
		return Rule{}, fmt.Errorf("invalid permission rule %q", raw)
	}
	hasScope := strings.Contains(trimmed, "(")
	return Rule{
		Tool:     m[1],
		Scope:    m[2],
		HasScope: hasScope,
	}, nil
}

// String formats r back to its rule representation.
func (r Rule) String() string {
	if r.HasScope {
		return fmt.Sprintf("%s(%s)", r.Tool, r.Scope)
	}
	return r.Tool
}
