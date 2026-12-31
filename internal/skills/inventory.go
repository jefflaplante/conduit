package skills

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
)

// The owner's view of the skill directories (docs/top.md, "Skills"): also
// what DiscoverSkills leaves out with a line in the log.

// Found is one directory with a SKILL.md.
type Found struct {
	Dir  string // absolute
	Root string // the search path it is in, absolute
	// Skill is nil when SKILL.md cannot be read as one.
	Skill *Skill
	// Err is why the agent does not have it.
	Err error
}

// Roots are the search paths, absolute, in the order they are read.
func (m *Manager) Roots() []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range m.config.SearchPaths {
		if abs, err := filepath.Abs(p); err == nil && !seen[abs] {
			seen[abs] = true
			out = append(out, abs)
		}
	}
	return out
}

// Inventory reads every skill directory anew.
func (m *Manager) Inventory(ctx context.Context) []Found {
	var out []Found
	for _, root := range m.Roots() {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			dir := filepath.Join(root, e.Name())
			if !e.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
				continue
			}
			f := Found{Dir: dir, Root: root}
			if f.Skill, f.Err = m.discovery.loadSkill(ctx, dir); f.Err == nil {
				f.Err = m.validator.ValidateRequirements(*f.Skill)
			}
			out = append(out, f)
		}
	}
	return out
}

// Actions are the skill's actions as its tool offers them.
func (m *Manager) Actions(s Skill) []string { return m.integrator.extractAvailableActions(s) }

// ToolNames are the tools that the skill brings.
func (m *Manager) ToolNames(s Skill) []string {
	names := []string{(&SkillTool{skill: s}).Name()}
	if m.config.ActionToolsEnabled() {
		for _, t := range m.integrator.generateActionTools(s) {
			names = append(names, t.Name())
		}
	}
	return names
}

var skillName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,47}$`)

// ValidName reports whether name can be part of a tool's name.
func ValidName(name string) bool { return skillName.MatchString(name) }
