package topui

import (
	"context"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// The Skills view (docs/top.md, "Skills"). A skill's text is read and
// changed in the file editor (edit.go), a new one starts in the form of the
// AI view (fieldform.go).

type skillMsg struct {
	req    top.SkillRequest
	name   string
	skills []top.Skill
	err    error
}

func (skillMsg) topMsg() {}

// formSkill is the Kind of a fieldForm for a new skill.
const formSkill = "skill"

// skillAsk is a change waiting for its yes.
type skillAsk struct {
	req              top.SkillRequest
	name, title, yes string
	lines            []string
}

func (m Model) askSkill(req top.SkillRequest, name string) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		s, err := src.Skill(ctx, req)
		return skillMsg{req, name, s, err}
	}
}

var allSkillCols = []col{
	{title: "SKILL", w: 14, flex: 2}, {title: "STATE", w: 8}, {title: "SHARED", w: 7}, {title: "ACTIONS", w: 7, right: true}, {title: "SCRIPTS", w: 7, right: true},
	{title: "SIZE", w: 6, right: true}, {title: "CHANGED", w: 8, right: true}, {title: "USED FOR", w: 16, flex: 6},
}

func (m Model) skillCols() ([]col, []int) {
	pick := []int{0, 1, 2, 7}
	switch {
	case m.w >= 100:
		pick = []int{0, 1, 2, 3, 4, 5, 6, 7}
	case m.w >= 76:
		pick = []int{0, 1, 2, 3, 6, 7}
	}
	var out []col
	for _, i := range pick {
		out = append(out, allSkillCols[i])
	}
	return out, pick
}

func skillState(s top.Skill) (string, ink) {
	switch {
	case s.Gone:
		return "gone", bold(cWarn)
	case s.Problem != "":
		return "problem", bold(cCrit)
	}
	return "in use", fg(cOK)
}

func skillShared(s top.Skill) (string, ink) {
	switch {
	case s.Shared == nil:
		return "no", fg(cMuted)
	case s.Older || s.Gone:
		return "older", bold(cWarn)
	}
	return "yes", fg(cOK)
}

func (m Model) skillRows() []row {
	var out []row
	was := ""
	for _, s := range m.skills {
		root := s.Root
		if s.Gone {
			root = "Not there any more"
		}
		if root != was {
			out = append(out, row{divider: root})
			was = root
		}
		st, sk := skillState(s)
		sh, hk := skillShared(s)
		use, uk := s.Description, fg(cText)
		if s.Problem != "" {
			use, uk = s.Problem, fg(cCrit)
		}
		if s.Gone {
			use = "members still have the copy you shared; u ends that"
		}
		order := map[string]float64{"ACTIONS": float64(len(s.Actions)), "SCRIPTS": float64(s.Scripts)}
		sz, when := "", ""
		if s.Changed != nil {
			sz, when = size(uint64(max(s.Size, 0))), strings.TrimSuffix(ago(m.snap.Time, *s.Changed), " ago")
			order["SIZE"], order["CHANGED"] = float64(s.Size), m.snap.Time.Sub(*s.Changed).Seconds()
		}
		out = append(out, row{id: s.ID, dim: s.Gone, sort: order, find: strings.Join([]string{s.Name, st, use, s.Description, strings.Join(s.Actions, " ")}, " "),
			cells: []part{{s.Name, fg(cText)}, {st, sk}, {sh, hk}, {orBlank(len(s.Actions)), fg(cText)}, {orBlank(s.Scripts), fg(cText)}, {sz, fg(cText)}, {when, fg(cText)}, {use, uk}}})
	}
	return out
}

func (m Model) skillTrouble() bool {
	for _, s := range m.skills {
		if s.Problem != "" || s.Older {
			return true
		}
	}
	return false
}

// skillNow is the list's newest word on s.
func (m Model) skillNow(s top.Skill) top.Skill {
	for _, n := range m.skills {
		if n.ID == s.ID {
			return n
		}
	}
	return s
}

// skillFoot is what the open text says about its skill.
func skillFoot(s top.Skill) (string, ink) {
	if s.Problem != "" {
		return "The agent does not have it as it stands: " + s.Problem, bold(cCrit)
	}
	t := s.ID + ". "
	switch {
	case len(s.Actions) > 0:
		t += "Actions: " + strings.Join(s.Actions, ", ") + ". "
	default:
		t += "Instructions only. "
	}
	if s.Scripts > 0 {
		t += plural(s.Scripts, "script", "scripts") + ". "
	}
	switch {
	case s.Shared == nil:
		t += "Not shared with members."
	case s.Older:
		t += "Members have an older text; m in the list gives them this one."
	default:
		t += "Shared with members since " + s.Shared.Local().Format("Mon Jan 2 15:04") + "."
	}
	return t, fg(cMuted)
}

func skillKeys(wide bool) [][2]string {
	keys := [][2]string{{"Enter", "Read"}, {"e", "Edit"}, {"a", "Add"}, {"d", "Remove"}, {"m", "Share"}, {"u", "Unshare"}}
	if wide {
		keys[4][1], keys[5][1] = "Share with members", "Stop sharing"
		keys = append(keys, [2]string{"/", "Filter"}, [2]string{"s S", "Sort"})
	}
	return append(keys, [2]string{"?", "Help"}, [2]string{"q", "Quit"})
}

// skillKey handles the keys of the Skills view; false = not one of them.
func (m Model) skillKey(s string) (Model, tea.Cmd, bool) {
	switch s {
	case "enter", "e", "a", "d", "m", "u":
	default:
		return m, nil, false
	}
	if s != "enter" && m.o.NoStop != "" {
		m.say(m.o.NoStop, true)
		return m, nil, true
	}
	if s == "a" {
		if m.skillsAt.err != nil {
			return m, nil, true // the list says why there are none
		}
		m.aiForm = &fieldForm{e: top.AIEntry{Kind: formSkill}, fresh: true, loading: true}
		return m, m.askSkill(top.SkillRequest{Action: top.EditNew}, ""), true
	}
	r, _, ok := m.selected()
	if !ok {
		return m, nil, true
	}
	k := m.skillNow(top.Skill{ID: r.id})
	if k.Gone && s != "u" {
		m.say(k.Name+" is not there any more. u ends the sharing of its copy.", true)
		return m, nil, true
	}
	req := top.SkillRequest{ID: k.ID, Rev: k.Rev}
	switch s {
	case "enter", "e":
		next, cmd := m.openSkill(k, s == "e")
		return next, cmd, true
	case "d":
		req.Action = top.EditRemove
		m.skillAsk = &skillAsk{req: req, name: k.Name, title: "Remove " + k.Name + "?", yes: "Remove", lines: []string{
			"The agent does not have it from the next message on; a job that names it fails or goes without. " + ends(k, "Members lose it too."),
			"Its directory, with the scripts, is kept under .removed in " + k.Root + "."}}
	case "m":
		req.Action = top.SkillShare
		a := &skillAsk{name: k.Name, title: "Share " + k.Name + " with the household?", yes: "Share", lines: []string{
			"Every member but guests can then read these instructions, and their assistant follows them with the member's own tools. Look for anything private in the text first: Enter shows it.",
			"Its scripts, actions and other files stay yours. A later change by the agent reaches nobody until you press m again."}}
		switch {
		case k.Shared != nil && !k.Older:
			m.say(k.Name+" is shared already. u stops that.", false)
			return m, nil, true
		case k.Problem != "":
			m.say("It cannot be shared: "+k.Problem, true)
			return m, nil, true
		case k.Shared != nil:
			a.title = "Give members the present text of " + k.Name + "?"
			a.lines = []string{"The file has changed since you shared it, and members have the text from before. Enter shows the present one."}
		}
		a.req = req
		m.skillAsk = a
	case "u":
		if k.Shared == nil {
			m.say(k.Name+" is not shared.", false)
			return m, nil, true
		}
		req.Action = top.SkillUnshare
		m.skillAsk = &skillAsk{req: req, name: k.Name, title: "Stop sharing " + k.Name + "?", yes: "Stop sharing",
			lines: []string{"Members do not have it from their next message on. It stays yours."}}
	}
	return m, nil, true
}

func ends(k top.Skill, s string) string {
	if k.Shared == nil {
		return ""
	}
	return s
}

func (m Model) openSkill(k top.Skill, edit bool) (Model, tea.Cmd) {
	m.file = &fileEdit{f: top.File{Name: k.Name}, skill: &k, loading: true, editing: edit}
	return m, m.askSkill(top.SkillRequest{Action: top.EditGet, ID: k.ID}, k.Name)
}

func (m Model) skillAskKey(s string) (Model, tea.Cmd) {
	switch s {
	case "y", "Y":
		a := *m.skillAsk
		m.skillAsk = nil
		return m, m.askSkill(a.req, a.name)
	case "n", "N", "esc", "q":
		m.skillAsk = nil
	}
	return m, nil
}

// skillDone takes the gateway's answer.
func (m Model) skillDone(a skillMsg) (Model, tea.Cmd) {
	if a.req.Action == top.EditList {
		m.skillsAt.answered(m.now(), a.err)
		if a.err == nil {
			m.skills = a.skills
		}
		return m, nil
	}
	if a.err == nil && len(a.skills) != 1 {
		m.say("The gateway's answer is not one this command knows.", true)
		m.aiForm, m.file = nil, nil
		return m, nil
	}
	var s top.Skill
	if a.err == nil {
		s = a.skills[0]
	}
	if a.req.Changes() {
		m.skillsAt.stale = true
	}
	form := m.aiForm
	if form != nil && form.e.Kind != formSkill {
		form = nil
	}
	switch a.req.Action {
	case top.EditGet, top.EditSave:
		f := filesMsg{req: top.FileRequest{Action: a.req.Action, Name: a.name}, err: a.err, skill: true, note: s.Note}
		if a.err == nil {
			f.files = []top.File{{Name: a.name, Size: s.Size, Changed: s.Changed, Text: s.Text, Rev: s.Rev, Conflict: s.Conflict}}
			if !s.Conflict {
				for i := range m.skills {
					if m.skills[i].ID == s.ID {
						s.Text = ""
						m.skills[i] = s
					}
				}
			}
		}
		return m.fileDone(f), nil
	case top.EditNew:
		if form == nil || !form.loading {
			return m, nil
		}
		if a.err != nil {
			m.aiForm = nil
			m.say(a.err.Error(), true)
			return m, nil
		}
		next := *form
		next.fill(top.AIEntry{Kind: formSkill, Fields: s.Fields})
		m.aiForm = &next
		return m, nil
	case top.SkillCreate:
		if a.err != nil {
			if form != nil {
				next := *form
				next.saving, next.err = false, a.err.Error()
				m.aiForm = &next
			} else {
				m.say("Not added: "+a.err.Error(), true)
			}
			return m, nil
		}
		m.filter = ""
		m.lists[viewSkills].id = s.ID
		if s.Note != "" {
			m.say("Added "+s.Name+". "+s.Note, true)
		}
		if form == nil {
			return m, nil
		}
		m.aiForm = nil
		m, cmd := m.openSkill(s, true)
		m.file.atEnd = true
		return m, cmd
	}
	switch {
	case a.err != nil:
		m.say(a.name+": "+a.err.Error(), true)
	case s.Conflict:
		m.say(a.name+" has just changed. Look at it again first.", true)
	case a.req.Action == top.EditRemove:
		m.say("Removed "+a.name+". "+s.Note, false)
	case a.req.Action == top.SkillShare:
		m.say("Shared "+a.name+". "+s.Note, false)
	default:
		m.say("Stopped sharing "+a.name+". "+s.Note, false)
	}
	return m, nil
}
