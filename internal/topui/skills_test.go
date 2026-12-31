package topui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

func sampleSkills() []top.Skill {
	at := func(d time.Duration) *time.Time { t := sampleNow.Add(-d); return &t }
	return []top.Skill{
		{ID: "/srv/acme/skills/baking", Root: "/srv/acme/skills", Name: "baking", Description: "Plan a bake backwards from when it has to be ready", Size: 2100, Changed: at(50 * time.Hour), Shared: at(49 * time.Hour), Rev: "r1"},
		{ID: "/srv/acme/skills/packing", Root: "/srv/acme/skills", Name: "packing", Description: "Make a packing list for a trip", Size: 900, Changed: at(time.Hour), Shared: at(30 * time.Hour), Older: true, Rev: "r2"},
		{ID: "/srv/acme/skills/report", Root: "/srv/acme/skills", Name: "report", Description: "Write the weekly report", Actions: []string{"draft", "send"}, Scripts: 2, Size: 5200, Changed: at(3 * time.Hour), Rev: "r3"},
		{ID: "/srv/acme/skills/scan", Root: "/srv/acme/skills", Name: "scan", Description: "Scan a page", Problem: "skill scan: none of the required binaries found: scanimage", Size: 700, Changed: at(3 * time.Hour), Rev: "r4"},
		{ID: "/opt/conduit/skills/old", Name: "old", Gone: true, Shared: at(500 * time.Hour)},
	}
}

func skillScreen(f *fakeSource) Model { return typeKeys(screen(f, 120, 32), "0") }

func TestSkillKeys(t *testing.T) {
	const doc = "---\nname: baking\ndescription: Bake\n---\n\n# baking\n"
	f := &fakeSource{snap: sample()}
	f.onSkill = func(r top.SkillRequest) ([]top.Skill, error) {
		s := sampleSkills()[0]
		switch r.Action {
		case top.EditList:
			return sampleSkills(), nil
		case top.EditNew:
			return []top.Skill{{Fields: []top.AIField{{Key: "name", Label: "Name"}, {Key: "description", Label: "Used for"},
				{Key: "root", Label: "Directory", Value: "/srv/acme/skills", Choices: []string{"/srv/acme/skills", "/opt"}, Only: true}}}}, nil
		case top.SkillCreate:
			if r.Values["name"] == "" {
				return nil, errors.New("the name is missing")
			}
			return []top.Skill{{ID: "/srv/acme/skills/new", Name: r.Values["name"], Rev: "n1"}}, nil
		case top.EditGet:
			s.ID, s.Text = r.ID, doc
		case top.EditSave:
			s.Conflict = r.Rev == "r1" && strings.Contains(r.Text, "clash")
		}
		return []top.Skill{s}, nil
	}
	last := func() top.SkillRequest {
		for i := len(f.skillAsks) - 1; i >= 0; i-- {
			if f.skillAsks[i].Action != top.EditList {
				return f.skillAsks[i]
			}
		}
		return top.SkillRequest{}
	}
	m := skillScreen(f)
	if !strings.Contains(m.draw().text(), "packing list") {
		t.Fatal("the skills are not listed")
	}

	// Read, change, save.
	m = typeKeys(m, tea.KeyEnter)
	if m.file == nil || !strings.Contains(m.draw().text(), "Shared with members since") {
		t.Fatalf("not opened:\n%s", m.draw().text())
	}
	m = typeKeys(m, "e", "X", tea.KeyCtrlS)
	if r := last(); r.Action != top.EditSave || r.ID != "/srv/acme/skills/baking" || r.Rev != "r1" || r.Text != "X"+doc {
		t.Errorf("save: %+v", r)
	}
	if m.file == nil || m.file.editing || !strings.Contains(m.note, "Saved baking") {
		t.Errorf("after the save: %+v %q", m.file, m.note)
	}
	m = typeKeys(m, "e", "clash", tea.KeyCtrlS)
	if m.file == nil || !m.file.editing || !strings.Contains(m.file.err, "SKILL.md.bak") {
		t.Errorf("a conflict must keep the text: %+v", m.file)
	}
	m = typeKeys(m, tea.KeyEsc, tea.KeyEsc, tea.KeyEsc)

	// Sharing asks first, and is ended without giving the newer text.
	m = typeKeys(m, "m")
	if m.skillAsk != nil || !strings.Contains(m.note, "shared already") {
		t.Errorf("baking is shared: %q", m.note)
	}
	m = typeKeys(m, "down", "m")
	if m.skillAsk == nil || !strings.Contains(m.draw().text(), "present text") {
		t.Fatal("no question for the newer text")
	}
	n := len(f.skillAsks)
	m = typeKeys(m, "n")
	if len(f.skillAsks) != n {
		t.Error("n asked the gateway")
	}
	m = typeKeys(m, "u", "y")
	if r := last(); r.Action != top.SkillUnshare || r.ID != "/srv/acme/skills/packing" {
		t.Errorf("unshare: %+v", r)
	}
	m = typeKeys(m, "down", "m", "y")
	if r := last(); r.Action != top.SkillShare || r.ID != "/srv/acme/skills/report" || r.Rev != "r3" {
		t.Errorf("share: %+v", r)
	}
	m = typeKeys(m, "down", "m")
	if m.skillAsk != nil || !strings.Contains(m.note, "cannot be shared") {
		t.Error("a skill that does not work was offered for sharing")
	}
	m = typeKeys(m, "d", "y")
	if r := last(); r.Action != top.EditRemove || r.Rev != "r4" {
		t.Errorf("remove: %+v", r)
	}
	m = typeKeys(m, "down", "d")
	if m.skillAsk != nil {
		t.Error("a skill that is gone was offered for removal")
	}

	// A new one: the form, then its text with the cursor at the end.
	m = typeKeys(m, "a", tea.KeyTab, "x", tea.KeyCtrlS)
	if m.aiForm == nil || !strings.Contains(m.aiForm.err, "name is missing") {
		t.Fatalf("form: %+v", m.aiForm)
	}
	m = typeKeys(m, tea.KeyShiftTab, "new", tea.KeyCtrlS)
	if m.aiForm != nil || m.file == nil || !m.file.editing || m.file.in.c != len(m.file.in.r) {
		t.Fatalf("after adding: %+v %+v", m.aiForm, m.file)
	}
	if r := last(); r.ID != "/srv/acme/skills/new" {
		t.Errorf("opened %+v", r)
	}
	for _, r := range f.aiAsks {
		if r.Action != top.EditList {
			t.Errorf("the providers were asked: %+v", r)
		}
	}
}

func TestSkillsReadOnlyAndOff(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := skillScreen(f)
	m.o.NoStop = "Not from here."
	for _, k := range []string{"e", "a", "d", "m", "u"} {
		m = typeKeys(m, k)
		if m.file != nil || m.aiForm != nil || m.skillAsk != nil || m.note != "Not from here." {
			t.Errorf("%s was not refused", k)
		}
	}
	f.onSkill = func(top.SkillRequest) ([]top.Skill, error) { return nil, errors.New("skills are off") }
	m = skillScreen(f)
	if !strings.Contains(m.draw().text(), "skills are off") {
		t.Error("the reason is not shown")
	}
	if m = typeKeys(m, "a"); m.aiForm != nil {
		t.Error("a form while skills are off")
	}
}
