package topui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// The form for a provider or an alias. The gateway says which fields there
// are and what may stand in them, and judges what comes back.

type fieldForm struct {
	e       top.AIEntry
	fresh   bool
	in      []input
	at      int
	loading bool
	saving  bool
	leaving bool
	err     string
}

// about reports whether an answer is to this form's question.
func (f *fieldForm) about(r top.AIRequest) bool {
	if r.Action == top.EditRemove || r.Kind != f.e.Kind {
		return false
	}
	return f.fresh && (r.New || r.Action == top.EditNew) || !f.fresh && r.Name == f.e.Name
}

func (f *fieldForm) fill(e top.AIEntry) {
	f.loading, f.e, f.in, f.at = false, e, nil, 0
	for _, v := range e.Fields {
		r := []rune(v.Value)
		f.in = append(f.in, input{r, len(r)})
	}
	if len(f.in) > 0 && e.Fields[0].Fixed {
		f.step(1)
	}
}

func (f *fieldForm) step(d int) {
	n := len(f.in)
	for range n {
		f.at = (f.at + d + n) % n
		if !f.e.Fields[f.at].Fixed {
			return
		}
	}
}

func (f *fieldForm) changed(i int) bool { return string(f.in[i].r) != f.e.Fields[i].Value }

func (f *fieldForm) request() (top.AIRequest, bool) {
	r := top.AIRequest{Action: top.EditSave, Kind: f.e.Kind, Name: f.e.Name, New: f.fresh, Rev: f.e.Rev, Values: map[string]string{}}
	any := false
	for i, v := range f.e.Fields {
		any = any || f.changed(i)
		if f.fresh || f.changed(i) {
			r.Values[v.Key] = string(f.in[i].r)
		}
	}
	return r, any
}

// choose goes d places through the field's choices.
func (f *fieldForm) choose(d int) {
	list := f.e.Fields[f.at].Choices
	if len(list) == 0 {
		return
	}
	at := -1
	for i, c := range list {
		if c == string(f.in[f.at].r) {
			at = i
		}
	}
	if at < 0 && d < 0 {
		at = 0
	}
	r := []rune(list[(at+d+len(list))%len(list)])
	f.in[f.at] = input{r, len(r)}
}

func (m Model) aiFormKey(k tea.KeyMsg) (Model, tea.Cmd) {
	f := *m.aiForm
	f.in = append([]input(nil), f.in...)
	s := k.String()
	if f.loading || f.saving {
		if s == "esc" {
			m.aiForm = nil
			if f.saving {
				m.say("The change was sent already.", true)
			}
		}
		return m, nil
	}
	m.aiForm = &f
	leaving := f.leaving
	f.leaving = false
	req, dirty := f.request()
	switch s {
	case "esc":
		if dirty && !leaving {
			f.leaving = true
		} else {
			m.aiForm = nil
		}
		return m, nil
	case "ctrl+s":
		if !dirty {
			m.aiForm = nil
			m.say("Nothing was changed.", false)
			return m, nil
		}
		f.saving, f.err = true, ""
		if f.e.Kind == formSkill {
			return m, m.askSkill(top.SkillRequest{Action: top.SkillCreate, Values: req.Values}, req.Values["name"])
		}
		return m, m.askAI(req)
	case "tab", "down", "enter":
		f.step(1)
		return m, nil
	case "shift+tab", "up":
		f.step(-1)
		return m, nil
	case "ctrl+n":
		f.choose(1)
		return m, nil
	case "ctrl+p":
		f.choose(-1)
		return m, nil
	}
	if f.e.Fields[f.at].Only {
		switch s {
		case "right", " ":
			f.choose(1)
		case "left":
			f.choose(-1)
		}
		return m, nil
	}
	f.in[f.at], _ = f.in[f.at].key(k, 0, 0)
	return m, nil
}

func (m Model) aiFormBox(g *grid) {
	f := m.aiForm
	if m.box == boxNone {
		g.dim()
	}
	title := "Change " + f.e.Name
	switch {
	case f.e.Kind == formSkill:
		title = "New skill"
	case f.fresh && f.e.Kind == top.AIProvider:
		title = "New provider"
	case f.fresh:
		title = "New alias"
	}
	if f.loading {
		y, x, _ := g.frame(96, 5, title, bold(cWhite), bgBox)
		g.put(y, x, "Asking the gateway…", fg(cMuted))
		return
	}
	in := min(96, g.w-2) - 6
	hint := wrap(f.e.Fields[f.at].Hint, in-formLead, 2)
	foot, k := []string{}, fg(cMuted)
	switch {
	case f.saving:
		foot = []string{"Saving…"}
	case f.leaving:
		foot, k = []string{"Esc again throws the changes away; Ctrl+S saves them."}, bold(cWarn)
	case f.err != "":
		foot, k = wrap("Not saved: "+f.err, in, 3), bold(cCrit)
	case f.e.Kind == formSkill:
		foot = []string{"Ctrl+S makes it and opens its text for the instructions."}
	case f.e.Note != "" || f.e.Kind == top.AIProvider:
		foot = wrap(strings.TrimSpace(f.e.Note+" Everything else a provider can have is under /config and conduit config edit."), in, 2)
	}
	y, x, _ := g.frame(96, len(f.in)+2+3+4, title, bold(cWhite), bgBox)
	for i, v := range f.e.Fields {
		on := i == f.at
		k := fg(cLabel)
		if on {
			k = bold(cWhite)
		}
		g.put(y, x, v.Label, k)
		vk := fg(cText)
		switch {
		case v.Fixed:
			vk = fg(cMuted)
		case f.changed(i):
			vk = bold(cText)
		}
		g.typed(y, x+formLead, in-formLead, f.in[i], on, vk)
		y++
		if on {
			for _, l := range hint {
				g.put(y, x+formLead, l, fg(cMuted))
				y++
			}
		}
	}
	y += 3 - len(hint)
	for _, l := range foot {
		g.put(y, x, l, k)
		y++
	}
}
