// Package skills discovers, parses, and renders SKILL.md instruction files.
package skills

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultBudgetChars is the total description character budget for system prompts.
	DefaultBudgetChars  = 12000
	maxDescriptionBytes = 1024
)

var (
	fencedCmdRe = regexp.MustCompile("(?ms)^```!\\s*\\n(.*?)\\n```")
	inlineCmdRe = regexp.MustCompile("!`([^`\n]+)`")
)

// Skill represents a discovered SKILL.md file.
type Skill struct {
	Name                   string
	Description            string
	Body                   string
	SourcePath             string
	DisableModelInvocation bool
}

// SkillSummary is the compact metadata included in the LLM system prompt.
type SkillSummary struct {
	Name        string
	Description string
}

// Registry holds discovered skills, with project skills overriding global skills on name collision.
type Registry struct {
	byName map[string]Skill
	order  []string
}

type frontmatter struct {
	Name                   string `yaml:"name"`
	Description            string `yaml:"description"`
	DisableModelInvocation bool   `yaml:"disable-model-invocation"`
}

// Discover walks globalDir and <projectRoot>/.asksh/skills for SKILL.md files.
func Discover(projectRoot, globalDir string) *Registry {
	reg := &Registry{
		byName: make(map[string]Skill),
	}

	if globalDir != "" {
		reg.walkDir(globalDir)
	}
	if projectRoot != "" {
		projectSkills := filepath.Join(projectRoot, ".asksh", "skills")
		if filepath.Clean(projectSkills) != filepath.Clean(globalDir) {
			reg.walkDir(projectSkills)
		}
	}

	reg.order = make([]string, 0, len(reg.byName))
	for name := range reg.byName {
		reg.order = append(reg.order, name)
	}
	sort.Strings(reg.order)
	return reg
}

func (r *Registry) walkDir(root string) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() != "SKILL.md" {
			return nil
		}
		skill, parseErr := parseSkillFile(p)
		if parseErr != nil || skill.Name == "" {
			return nil
		}
		r.byName[skill.Name] = skill
		return nil
	})
}

func parseSkillFile(path string) (Skill, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")

	var fm frontmatter
	body := text

	if strings.HasPrefix(text, "---\n") {
		rest := text[4:]
		if idx := strings.Index(rest, "\n---\n"); idx >= 0 {
			yamlPart := rest[:idx]
			body = rest[idx+5:]
			_ = yaml.Unmarshal([]byte(yamlPart), &fm)
		} else if strings.HasSuffix(rest, "\n---") {
			yamlPart := strings.TrimSuffix(rest, "\n---")
			body = ""
			_ = yaml.Unmarshal([]byte(yamlPart), &fm)
		}
	}

	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = filepath.Base(filepath.Dir(path))
	}

	desc := strings.TrimSpace(fm.Description)
	if desc == "" {
		desc = firstParagraph(body)
	}

	return Skill{
		Name:                   name,
		Description:            desc,
		Body:                   strings.TrimSpace(body),
		SourcePath:             path,
		DisableModelInvocation: fm.DisableModelInvocation,
	}, nil
}

func firstParagraph(body string) string {
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if len(lines) > 0 {
				break
			}
			continue
		}
		lines = append(lines, trimmed)
	}
	return strings.Join(lines, " ")
}

// Get returns a skill by name.
func (r *Registry) Get(name string) (Skill, bool) {
	if r == nil {
		return Skill{}, false
	}
	s, ok := r.byName[name]
	return s, ok
}

// All returns all discovered skills sorted by name.
func (r *Registry) All() []Skill {
	if r == nil {
		return nil
	}
	out := make([]Skill, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.byName[name])
	}
	return out
}

// ModelSummaries packs model-invocable skills within budgetChars, returning included summaries and overflow names.
func (r *Registry) ModelSummaries(budgetChars int) ([]SkillSummary, []string) {
	if r == nil {
		return nil, nil
	}
	if budgetChars <= 0 {
		budgetChars = DefaultBudgetChars
	}

	var summaries []SkillSummary
	var overflow []string
	used := 0

	for _, name := range r.order {
		s := r.byName[name]
		if s.DisableModelInvocation {
			continue
		}
		desc := clipUTF8Bytes(s.Description, maxDescriptionBytes)
		entryLen := len(s.Name) + len(desc) + 8
		if used+entryLen > budgetChars {
			overflow = append(overflow, s.Name)
			continue
		}
		used += entryLen
		summaries = append(summaries, SkillSummary{
			Name:        s.Name,
			Description: desc,
		})
	}
	return summaries, overflow
}

func clipUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	b := []byte(s)
	n := maxBytes
	for n > 0 && (b[n]&0xc0) == 0x80 {
		n--
	}
	return strings.TrimSpace(string(b[:n])) + "…"
}

// HasDynamicCommands reports whether body contains inline !`...` or fenced ```! command blocks.
func HasDynamicCommands(body string) bool {
	return fencedCmdRe.MatchString(body) || inlineCmdRe.MatchString(body)
}

// Render substitutes arguments and executes any embedded dynamic shell commands in workDir.
func Render(ctx context.Context, skill Skill, args, workDir string) (string, error) {
	body := skill.Body
	trimmedArgs := strings.TrimSpace(args)
	if strings.Contains(body, "$ARGUMENTS") {
		body = strings.ReplaceAll(body, "$ARGUMENTS", trimmedArgs)
	} else if trimmedArgs != "" {
		body = body + "\n\nARGUMENTS: " + trimmedArgs
	}

	var execErr error
	body = fencedCmdRe.ReplaceAllStringFunc(body, func(match string) string {
		if execErr != nil {
			return match
		}
		sub := fencedCmdRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		out, err := runSkillCmd(ctx, sub[1], workDir)
		if err != nil {
			execErr = err
			return match
		}
		return out
	})
	if execErr != nil {
		return "", execErr
	}

	body = inlineCmdRe.ReplaceAllStringFunc(body, func(match string) string {
		if execErr != nil {
			return match
		}
		sub := inlineCmdRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		out, err := runSkillCmd(ctx, sub[1], workDir)
		if err != nil {
			execErr = err
			return match
		}
		return out
	})
	if execErr != nil {
		return "", execErr
	}

	return body, nil
}

func runSkillCmd(ctx context.Context, script, workDir string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, "sh", "-c", script)
	if workDir != "" {
		cmd.Dir = workDir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("skill command %q failed: %w (%s)", strings.TrimSpace(script), err, msg)
		}
		return "", fmt.Errorf("skill command %q failed: %w", strings.TrimSpace(script), err)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}
