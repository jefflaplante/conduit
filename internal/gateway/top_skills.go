package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/sandbox"
	"conduit/internal/skills"
	"conduit/internal/top"
)

// The skills in `conduit top` (docs/top.md, "Skills"). A caller names a
// skill by a directory of the list, never another path, and a change names
// the text it was made from: the agent writes skills too.

var (
	errTopSkillUnknown = errors.New("that skill is not there any more")
	errTopNoSkills     = errors.New("skills are off: set skills.enabled and skills.search_paths in the config and restart")
)

const (
	skillFile = "SKILL.md"
	// skillsRemovedDir keeps what was removed, inside the search path. It
	// has no SKILL.md of its own, so nothing in it is found.
	skillsRemovedDir = ".removed"
	maxSkillLine     = 300 // characters of a description in a member's prompt
)

// topSkillText reads the skill's file if it is one that can be edited here.
func topSkillText(dir string) ([]byte, os.FileInfo, error) {
	path := filepath.Join(dir, skillFile)
	st, err := os.Lstat(path)
	switch {
	case err != nil:
		return nil, nil, errors.New("SKILL.md cannot be read")
	case !st.Mode().IsRegular():
		return nil, st, errors.New("SKILL.md is a link or no file: edit it on the host")
	case st.Size() > top.MaxFileBytes:
		return nil, st, fmt.Errorf("SKILL.md is longer than %d KiB: edit it on the host", top.MaxFileBytes>>10)
	}
	b, err := os.ReadFile(path)
	switch {
	case err != nil:
		return nil, st, errors.New("SKILL.md cannot be read")
	case !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0:
		return nil, st, errors.New("SKILL.md is not plain text")
	}
	return b, st, nil
}

// topSkills lists the skills, and the shared copies whose skill is gone.
func (g *Gateway) topSkills(ctx context.Context) []top.Skill {
	shared, err := g.members.SharedSkills()
	if err != nil {
		g.logger.Warn("shared skills not read", "component", "top", "error", err)
	}
	copies := map[string]members.SharedSkill{}
	for _, s := range shared {
		copies[s.Dir] = s
	}
	found := g.skillsManager.Inventory(ctx)
	named := map[string][]string{}
	for _, f := range found {
		if f.Err == nil {
			named[f.Skill.Name] = append(named[f.Skill.Name], f.Dir)
		}
	}
	out := make([]top.Skill, 0, len(found))
	for _, f := range found {
		s := top.Skill{ID: f.Dir, Root: f.Root, Name: filepath.Base(f.Dir)}
		if k := f.Skill; k != nil {
			s.Name, s.Description, s.Scripts = k.Name, k.Description, len(k.Scripts)
			s.Actions, s.Tools = g.skillsManager.Actions(*k), g.skillsManager.ToolNames(*k)
		}
		if f.Err != nil {
			s.Problem = f.Err.Error()
		} else if same := named[f.Skill.Name]; len(same) > 1 {
			s.Problem = "more than one skill has this name: " + strings.Join(same, ", ")
		}
		b, st, err := topSkillText(f.Dir)
		if err != nil {
			s.Problem = err.Error()
		} else {
			s.Rev = fileRev(b)
		}
		if st != nil {
			at := st.ModTime()
			s.Size, s.Changed = st.Size(), &at
		}
		if c, ok := copies[f.Dir]; ok {
			s.Shared, s.Older = &c.At, c.Rev != s.Rev
			delete(copies, f.Dir)
		}
		out = append(out, s)
	}
	for _, c := range shared {
		if _, left := copies[c.Dir]; left {
			at := c.At
			out = append(out, top.Skill{ID: c.Dir, Name: c.Name, Description: c.Description, Gone: true, Shared: &at})
		}
	}
	return out
}

// TopSkill does one thing about the skills. by says who asked.
func (g *Gateway) TopSkill(req top.SkillRequest, by string) ([]top.Skill, error) {
	if g.skillsManager == nil || !g.skillsManager.IsEnabled() {
		return nil, errTopNoSkills
	}
	ctx, cancel := context.WithTimeout(context.Background(), topAITimeout)
	defer cancel()
	switch req.Action {
	case top.EditList:
		return g.topSkills(ctx), nil
	case top.EditNew:
		return []top.Skill{{Fields: g.topSkillForm()}}, nil
	}
	g.topSvc.editMu.Lock()
	defer g.topSvc.editMu.Unlock()
	if req.Action == top.SkillCreate {
		return g.createTopSkill(ctx, req.Values, by)
	}
	s, ok := findTopSkill(g.topSkills(ctx), req.ID)
	if !ok {
		return nil, errTopSkillUnknown
	}
	if req.Action == top.SkillUnshare {
		if err := g.members.UnshareSkill(s.ID); err != nil {
			return nil, err
		}
		g.skillShareChanged(s, "unshared", by)
		s.Shared, s.Older = nil, false
		s.Note = "Members do not have it any more."
		return []top.Skill{s}, nil
	}
	if s.Gone {
		return nil, errTopSkillUnknown
	}
	old, _, err := topSkillText(s.ID)
	if err != nil {
		if req.Action == top.EditRemove && s.Rev == req.Rev {
			return g.removeTopSkill(ctx, s, by)
		}
		return nil, err
	}
	if s.Rev = fileRev(old); req.Action != top.EditGet && s.Rev != req.Rev {
		s.Conflict = true
		return []top.Skill{s}, nil
	}
	switch req.Action {
	case top.EditGet:
		s.Text = string(old)
		return []top.Skill{s}, nil
	case top.EditSave:
		return g.saveTopSkill(ctx, s, old, req.Text, by)
	case top.EditRemove:
		return g.removeTopSkill(ctx, s, by)
	case top.SkillShare:
		if s.Problem != "" {
			return nil, errors.New("it does not work as it stands: " + s.Problem)
		}
		if err := g.shareTopSkill(s, old); err != nil {
			return nil, err
		}
		g.skillShareChanged(s, "shared", by)
		s, _ = findTopSkill(g.topSkills(ctx), s.ID)
		s.Note = "Members can read it from their next message on."
		return []top.Skill{s}, nil
	}
	return nil, errors.New("unknown action")
}

func findTopSkill(list []top.Skill, id string) (top.Skill, bool) {
	for _, s := range list {
		if s.ID == id {
			return s, true
		}
	}
	return top.Skill{}, false
}

// checkTopSkill reads text as the skill in dir and says why it cannot be
// one there.
func (g *Gateway) checkTopSkill(dir, text string) error {
	switch {
	case len(text) > top.MaxFileBytes:
		return fmt.Errorf("a skill's text holds at most %d KiB", top.MaxFileBytes>>10)
	case !utf8.ValidString(text) || strings.ContainsRune(text, 0):
		return errors.New("that is not plain text")
	}
	k, err := skills.NewSkillLoader().LoadSkillFromContent(text)
	if err != nil {
		return err
	}
	if !skills.ValidName(k.Name) {
		return fmt.Errorf("the name %q cannot be part of a tool's name: use letters, digits, - and _, at most 48", k.Name)
	}
	for _, f := range g.skillsManager.Inventory(context.Background()) {
		if f.Dir == dir {
			if f.Skill != nil {
				k.Scripts = f.Skill.Scripts
			}
		} else if f.Skill != nil && strings.EqualFold(f.Skill.Name, k.Name) {
			return fmt.Errorf("%s has the name %s already", f.Dir, k.Name)
		}
	}
	if g.tools != nil {
		if other := g.tools.SkillToolConflict(g.skillsManager.ToolNames(*k)); other != "" {
			return fmt.Errorf("it would bring a tool in the place of %s, which is there already: choose another name or other actions", other)
		}
	}
	return nil
}

func (g *Gateway) saveTopSkill(ctx context.Context, s top.Skill, old []byte, text, by string) ([]top.Skill, error) {
	if err := g.checkTopSkill(s.ID, text); err != nil {
		return nil, err
	}
	path := filepath.Join(s.ID, skillFile)
	if err := sandbox.CheckWrite(path); err != nil {
		return nil, errors.New("it is a protected file")
	}
	if _, err := config.ReplaceFile(path, []byte(text), old); err != nil {
		if errors.Is(err, config.ErrConfigChangedOnDisk) {
			b, _, _ := topSkillText(s.ID)
			s.Rev, s.Conflict = fileRev(b), true
			return []top.Skill{s}, nil
		}
		g.logger.Warn("skill not saved from conduit top", "component", "top", "skill", s.Name, "by", by, "error", err)
		return nil, errors.New("the file could not be written: " + plainPathError(err))
	}
	g.logger.Info("skill saved from conduit top", "component", "top", "skill", s.Name, "bytes", len(text), "was_bytes", len(old), "by", by)
	note := g.reloadTopSkills(ctx)
	after, ok := findTopSkill(g.topSkills(ctx), s.ID)
	if !ok {
		return nil, errTopSkillUnknown
	}
	// The members' copy follows the owner's own change of what they have,
	// and nothing else: a text the agent has written since waits for m.
	if s.Shared != nil && !s.Older {
		err := g.shareTopSkill(after, []byte(text))
		if err == nil {
			g.skillShareChanged(after, "shared", by)
			after, _ = findTopSkill(g.topSkills(ctx), s.ID)
		} else {
			note = strings.TrimSpace(note + " Members keep the version they had: " + err.Error() + ".")
		}
	}
	after.Note = note
	return []top.Skill{after}, nil
}

// createTopSkill makes a directory with the beginning of a SKILL.md.
func (g *Gateway) createTopSkill(ctx context.Context, v map[string]string, by string) ([]top.Skill, error) {
	name, about, root := strings.TrimSpace(v["name"]), cleanLine(v["description"]), v["root"]
	known := false
	for _, r := range g.skillsManager.Roots() {
		known = known || r == root
	}
	switch {
	case !skills.ValidName(name):
		return nil, errors.New("the name is letters, digits, - and _, at most 48")
	case about == "":
		return nil, errors.New("say what the skill is for: the agent chooses it by that")
	case !known:
		return nil, errors.New("choose one of the skill directories")
	}
	dir := filepath.Join(root, name)
	text := "---\nname: " + strconv.Quote(name) + "\ndescription: " + strconv.Quote(about) + "\n---\n\n# " + name + "\n\n"
	if err := g.checkTopSkill(dir, text); err != nil {
		return nil, err
	}
	if err := sandbox.CheckWrite(filepath.Join(dir, skillFile)); err != nil {
		return nil, errors.New("that is a protected place")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, errors.New("the skill directory cannot be made: " + plainPathError(err))
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%s is there already", dir)
		}
		return nil, errors.New("the skill's directory cannot be made: " + plainPathError(err))
	}
	if err := os.WriteFile(filepath.Join(dir, skillFile), []byte(text), 0o644); err != nil {
		_ = os.Remove(filepath.Join(dir, skillFile))
		_ = os.Remove(dir)
		return nil, errors.New("SKILL.md could not be written: " + plainPathError(err))
	}
	g.logger.Info("skill added from conduit top", "component", "top", "skill", name, "by", by)
	note := g.reloadTopSkills(ctx)
	s, ok := findTopSkill(g.topSkills(ctx), dir)
	if !ok {
		return nil, errTopSkillUnknown
	}
	s.Note = note
	return []top.Skill{s}, nil
}

// removeTopSkill moves the skill's directory out of the way.
func (g *Gateway) removeTopSkill(ctx context.Context, s top.Skill, by string) ([]top.Skill, error) {
	if s.Shared != nil {
		if err := g.members.UnshareSkill(s.ID); err != nil {
			return nil, err
		}
		g.skillShareChanged(s, "unshared", by)
	}
	away := filepath.Join(s.Root, skillsRemovedDir)
	to := filepath.Join(away, filepath.Base(s.ID)+"-"+time.Now().UTC().Format("20060102T150405.000"))
	err := os.MkdirAll(away, 0o700)
	if err == nil {
		err = os.Rename(s.ID, to)
	}
	if err != nil {
		g.logger.Warn("skill not removed from conduit top", "component", "top", "skill", s.Name, "by", by, "error", err)
		return nil, errors.New("its directory could not be moved: " + plainPathError(err))
	}
	g.logger.Info("skill removed from conduit top", "component", "top", "skill", s.Name, "kept", to, "by", by)
	s.Gone, s.Shared, s.Older, s.Rev = true, nil, false, ""
	s.Note = strings.TrimSpace("It is kept in " + to + ". " + g.reloadTopSkills(ctx))
	return []top.Skill{s}, nil
}

// shareTopSkill gives members the text raw of s.
func (g *Gateway) shareTopSkill(s top.Skill, raw []byte) error {
	k, err := skills.NewSkillLoader().LoadSkillFromContent(string(raw))
	if err != nil {
		return err
	}
	about := cleanLine(k.Description)
	if r := []rune(about); len(r) > maxSkillLine {
		about = string(r[:maxSkillLine-1]) + "…"
	}
	body := strings.TrimSpace(k.Content)
	switch {
	case !skills.ValidName(k.Name):
		return errors.New("its name is not letters, digits, - and _")
	case body == "":
		return errors.New("it has no instructions yet, only the header")
	}
	return g.members.ShareSkill(members.SharedSkill{Dir: s.ID, Name: k.Name, Description: about, Text: body, Rev: fileRev(raw), At: time.Now().UTC()})
}

// skillShareChanged takes the change into the members' prompts.
func (g *Gateway) skillShareChanged(s top.Skill, what, by string) {
	if g.agentSystem != nil {
		g.agentSystem.InvalidatePromptCache()
	}
	g.logger.Info("skill "+what+" from conduit top", "component", "top", "skill", s.Name, "by", by)
}

// reloadTopSkills gives the running agent the skills as they are now, and
// says so when that did not work.
func (g *Gateway) reloadTopSkills(ctx context.Context) string {
	if g.tools == nil {
		return ""
	}
	if _, err := g.ReloadSkillTools(ctx); err != nil {
		g.logger.Warn("skills not reloaded", "component", "top", "error", err)
		return "The agent has it after the next restart: " + err.Error() + "."
	}
	return ""
}

func (g *Gateway) topSkillForm() []top.AIField {
	roots := g.skillsManager.Roots()
	// The workspace's own is where the agent is told to read a skill
	// without actions; else the first that is there, or the first.
	root, best := "", 0
	own, _ := filepath.Abs(filepath.Join(g.skillsManager.GetConfig().WorkspaceDir, "skills"))
	for _, r := range roots {
		n := 1
		if st, err := os.Stat(r); err == nil && st.IsDir() {
			n = 2
		}
		if r == own {
			n = 3
		}
		if n > best {
			root, best = r, n
		}
	}
	return []top.AIField{
		{Key: "name", Label: "Name", Hint: "Letters, digits, - and _. The agent's tool is called skill_ and this."},
		{Key: "description", Label: "Used for", Hint: "One sentence: what it does and when to use it. The agent chooses the skill by it."},
		{Key: "root", Label: "Directory", Value: root, Choices: roots, Only: true, Hint: "From skills.search_paths in the config."},
	}
}

// cleanLine is s on one line without control characters.
func cleanLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)), " ")
}

// plainPathError is the reason of a file error without its operation and
// temporary names.
func plainPathError(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err.Error()
	}
	return "see the log"
}

func (g *Gateway) answerTopSkill(req top.SkillRequest, by string) (int, any) {
	s, err := g.TopSkill(req, by)
	switch {
	case errors.Is(err, errTopSkillUnknown):
		return http.StatusConflict, topRefusal{err.Error(), "skill_unknown"}
	case err != nil:
		return http.StatusBadRequest, topRefusal{err.Error(), "refused"}
	}
	return http.StatusOK, s
}
