package topui

import (
	"context"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// The Files and AI views, and what they share with Skills (skills.go). They are not in a snapshot: nobody else needs
// them, and they change by hand. They are read when their view opens, after
// a change, and every few seconds while it is on the screen.

type filesMsg struct {
	req   top.FileRequest
	files []top.File
	err   error
	skill bool   // the file is a skill's text
	note  string // what the gateway adds to a save
}

// kept is the name that the version before a save is kept under, without
// its ending.
func (a filesMsg) kept() string {
	if a.skill {
		return "SKILL.md"
	}
	return a.req.Name
}

type aiMsg struct {
	req     top.AIRequest
	entries []top.AIEntry
	err     error
}

func (filesMsg) topMsg() {}
func (aiMsg) topMsg()    {}

// fetched is where the reading of one of the lists stands.
type fetched struct {
	at     time.Time // of the last answer
	asking bool
	stale  bool // ask again at once
	err    error
}

const extraEvery = 5 * time.Second

func (m Model) askFile(req top.FileRequest) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		fs, err := src.File(ctx, req)
		return filesMsg{req: req, files: fs, err: err}
	}
}

func (m Model) askAI(req top.AIRequest) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		es, err := src.AI(ctx, req)
		return aiMsg{req, es, err}
	}
}

// extra asks for the current view's list when it is due.
func (m *Model) extra() tea.Cmd {
	var f *fetched
	switch m.view {
	case viewFiles:
		f = &m.filesAt
	case viewAI:
		f = &m.aiAt
	case viewSkills:
		f = &m.skillsAt
	default:
		return nil
	}
	if f.asking || m.done || !f.stale && !f.at.IsZero() && (m.paused || m.now().Sub(f.at) < extraEvery) {
		return nil
	}
	f.asking, f.stale = true, false
	switch m.view {
	case viewFiles:
		return m.askFile(top.FileRequest{Action: top.EditList})
	case viewSkills:
		return m.askSkill(top.SkillRequest{Action: top.EditList}, "")
	}
	return m.askAI(top.AIRequest{Action: top.EditList})
}

func (f *fetched) answered(now time.Time, err error) {
	f.asking, f.at, f.err = false, now, err
}

// extraState says why the current view has no list to show.
func (m Model) extraState() (string, bool) {
	f := m.filesAt
	switch m.view {
	case viewAI:
		f = m.aiAt
	case viewSkills:
		f = m.skillsAt
	}
	switch {
	case f.err != nil:
		return f.err.Error(), true
	case f.at.IsZero():
		return "Asking the gateway…", false
	}
	return "", false
}

// ---- Core files ----

var allFileCols = []col{
	{title: "FILE", w: 14, flex: 1}, {title: "STATE", w: 8}, {title: "SIZE", w: 6, right: true}, {title: "TOKENS", w: 7, right: true}, {title: "CHANGED", w: 8, right: true},
	{title: "READ IN", w: 16, flex: 5},
}

func (m Model) fileCols() ([]col, []int) {
	pick := []int{0, 1, 2, 3, 4, 5}
	if m.w < 76 {
		pick = []int{0, 1, 2, 5}
	}
	var out []col
	for _, i := range pick {
		out = append(out, allFileCols[i])
	}
	return out, pick
}

func (m Model) fileRows() []row {
	out := make([]row, 0, len(m.files))
	for _, f := range m.files {
		st, sk := "ok", fg(cOK)
		use, uk := f.Use, fg(cText)
		order := map[string]float64{}
		sz, tok, when := "", "", ""
		if f.Changed != nil {
			age := m.snap.Time.Sub(*f.Changed)
			sz, tok, when = size(uint64(max(f.Size, 0))), "~"+count(int(f.Size+3)/4), strings.TrimSuffix(ago(m.snap.Time, *f.Changed), " ago")
			order["SIZE"], order["TOKENS"], order["CHANGED"] = float64(f.Size), float64(f.Size), age.Seconds()
		}
		switch {
		case f.Problem != "":
			st, sk, use, uk = "problem", bold(cCrit), f.Problem, fg(cCrit)
		case f.Missing:
			st, sk = "missing", fg(cMuted)
		}
		out = append(out, row{id: f.Name, dim: f.Missing, find: f.Name + " " + st + " " + use, sort: order,
			cells: []part{{f.Name, fg(cText)}, {st, sk}, {sz, fg(cText)}, {tok, fg(cMuted)}, {when, fg(cText)}, {use, uk}}})
	}
	return out
}

// filesKey handles the keys of the Files view; false = not one of them.
func (m Model) filesKey(s string) (Model, tea.Cmd, bool) {
	if s != "enter" && s != "e" {
		return m, nil, false
	}
	r, _, ok := m.selected()
	if !ok {
		return m, nil, true
	}
	if s == "e" && m.o.NoStop != "" {
		m.say(m.o.NoStop, true)
		return m, nil, true
	}
	m.file = &fileEdit{f: top.File{Name: r.id}, loading: true, editing: s == "e"}
	return m, m.askFile(top.FileRequest{Action: top.EditGet, Name: r.id}), true
}

// ---- Providers and aliases ----

var allAICols = []col{
	{title: "NAME", w: 14, flex: 2}, {title: "TYPE", w: 11}, {title: "STATE", w: 8}, {title: "MODEL", w: 18, flex: 4}, {title: "LIMIT", w: 5, right: true},
	{title: "KEY", w: 12, flex: 2}, {title: "DETAIL", w: 16, flex: 4},
}

func (m Model) aiCols() ([]col, []int) {
	pick := []int{0, 1, 2, 3}
	switch {
	case m.w >= 100:
		pick = []int{0, 1, 2, 3, 4, 5, 6}
	case m.w >= 76:
		pick = []int{0, 1, 2, 3, 6}
	}
	var out []col
	for _, i := range pick {
		out = append(out, allAICols[i])
	}
	return out, pick
}

func aiState(e top.AIEntry) (string, ink) {
	switch {
	case e.Problem != "":
		return "problem", bold(cCrit)
	case e.Rev == "":
		return "removed", bold(cWarn)
	case e.Pending:
		return "restart", bold(cWarn)
	case e.Off:
		return "off", fg(cMuted)
	case e.Default:
		return "default", bold(cOK)
	case e.BuiltIn:
		return "built-in", fg(cMuted)
	}
	return "in use", fg(cOK)
}

func aiID(kind, name string) string { return kind + "/" + name }

func (m Model) aiRows() []row {
	var out []row
	was := ""
	for _, e := range m.ai {
		if e.Kind != was {
			title := "Providers"
			if e.Kind == top.AIAlias {
				title = "Model aliases"
			}
			out = append(out, row{divider: title})
			was = e.Kind
		}
		st, sk := aiState(e)
		typ, detail, dk := e.Type, e.Address, fg(cMuted)
		if e.Kind == top.AIAlias {
			typ, detail = "alias", ""
			if e.Type != "" {
				detail = "taken by " + e.Type
			}
		}
		if e.Note != "" {
			detail = e.Note
		}
		if e.Problem != "" {
			detail, dk = e.Problem, fg(cCrit)
		}
		order := map[string]float64{}
		if e.Limit > 0 {
			order["LIMIT"] = float64(e.Limit)
		}
		out = append(out, row{id: aiID(e.Kind, e.Name), dim: e.Off, find: strings.Join([]string{e.Name, typ, st, e.Model, detail, e.Key}, " "), sort: order,
			cells: []part{{e.Name, fg(cText)}, {typ, fg(cMuted)}, {st, sk}, {e.Model, fg(cText)}, {orBlank(e.Limit), fg(cText)}, {e.Key, fg(cMuted)}, {detail, dk}}})
	}
	return out
}

// chosenAI is the entry in the open box, or the one under the cursor.
func (m Model) chosenAI() (top.AIEntry, bool) {
	id := m.boxID
	if m.box != boxDetail {
		r, _, ok := m.selected()
		if !ok {
			return top.AIEntry{}, false
		}
		id = r.id
	}
	for _, e := range m.ai {
		if aiID(e.Kind, e.Name) == id {
			return e, true
		}
	}
	return top.AIEntry{}, false
}

// aiKey handles the keys of the AI view; false = not one of them.
func (m Model) aiKey(s string) (Model, tea.Cmd, bool) {
	if s != "e" && s != "a" && s != "n" && s != "d" {
		return m, nil, false
	}
	if m.o.NoStop != "" {
		m.say(m.o.NoStop, true)
		return m, nil, true
	}
	if s == "a" || s == "n" {
		kind := top.AIAlias
		if s == "n" {
			kind = top.AIProvider
		}
		m.aiForm = &fieldForm{e: top.AIEntry{Kind: kind}, fresh: true, loading: true}
		return m, m.askAI(top.AIRequest{Action: top.EditNew, Kind: kind}), true
	}
	e, ok := m.chosenAI()
	if !ok {
		return m, nil, true
	}
	if e.Rev == "" {
		m.say(e.Name+" is removed already; the restart takes it out.", true)
		return m, nil, true
	}
	if s == "d" {
		switch {
		case e.BuiltIn:
			m.say("Conduit brings this alias itself, so it cannot go. e changes what it stands for.", true)
		case e.Default:
			m.say(e.Name+" is the default provider. Make another one the default first.", true)
		default:
			m.aiAsk = &e
		}
		return m, nil, true
	}
	m.aiForm = &fieldForm{e: e, loading: true}
	return m, m.askAI(top.AIRequest{Action: top.EditGet, Kind: e.Kind, Name: e.Name}), true
}

func (m Model) aiAskKey(s string) (Model, tea.Cmd) {
	switch s {
	case "y", "Y":
		e := *m.aiAsk
		m.aiAsk = nil
		return m, m.askAI(top.AIRequest{Action: top.EditRemove, Kind: e.Kind, Name: e.Name, Rev: e.Rev})
	case "n", "N", "esc", "q":
		m.aiAsk = nil
	}
	return m, nil
}

func (m Model) aiAskBox(g *grid) {
	e := m.aiAsk
	lines := []string{"The alias " + e.Name + " goes; what uses it by name, such as a job, then fails or takes its default."}
	if e.Kind == top.AIProvider {
		lines = []string{"The provider " + e.Name + " and its settings go out of the config. It works until the gateway restarts."}
		var used []string
		for _, a := range m.ai {
			if a.Kind == top.AIAlias && !a.BuiltIn && a.Type == e.Name {
				used = append(used, a.Name)
			}
		}
		if len(used) > 0 {
			lines = append(lines, "Aliases that need it: "+strings.Join(used, ", ")+".")
		}
	}
	m.yesNo(g, "Remove "+e.Name+"?", lines, "Remove")
}

// aiDone takes the gateway's answer.
func (m Model) aiDone(a aiMsg) Model {
	if a.req.Action == top.EditList {
		m.aiAt.answered(m.now(), a.err)
		if a.err == nil {
			m.ai = a.entries
		}
		return m
	}
	if a.err == nil && len(a.entries) != 1 {
		m.say("The gateway's answer is not one this command knows.", true)
		m.aiForm = nil
		return m
	}
	if f := m.aiForm; f != nil && (f.loading || f.saving) && f.about(a.req) {
		next := *f
		m.aiForm = &next
		switch {
		case f.saving && a.err != nil:
			next.saving, next.err = false, a.err.Error()
			return m
		case f.saving:
			m.aiForm = nil
		case a.err != nil:
			m.aiForm = nil
			m.say(f.e.Name+": "+a.err.Error(), true)
			return m
		default:
			next.fill(a.entries[0])
			return m
		}
	}
	switch a.req.Action {
	case top.EditSave, top.EditRemove:
		m.aiAt.stale = true
		if a.err != nil {
			m.say("Not done: "+a.err.Error(), true)
			return m
		}
		e := a.entries[0]
		what := "Saved "
		if a.req.Action == top.EditRemove {
			what, m.box = "Removed ", boxNone
		} else if a.req.New {
			m.filter, m.box = "", boxNone
			m.lists[viewAI].id = aiID(e.Kind, e.Name)
		}
		note := e.Note
		if e.Problem != "" {
			note += " But " + e.Problem + "."
		}
		m.say(what+e.Name+". "+note, e.Problem != "")
	}
	return m
}

func (m Model) aiTrouble() bool {
	for _, e := range m.ai {
		if e.Problem != "" {
			return true
		}
	}
	return false
}
