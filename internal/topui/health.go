package topui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// The open row of the Plugins and Services views: what is known, what is
// wrong, and the fixes the gateway offers (docs/top.md, "Services" and
// "Plugins").

// fixTimeout is longer than the gateway waits before it answers that a fix
// still runs.
const fixTimeout = 15 * time.Second

type fixMsg struct {
	req   top.FixRequest
	label string
	res   top.FixResult
	err   error
}

func (fixMsg) topMsg() {}

// fixAsk is a fix waiting for its yes.
type fixAsk struct {
	req top.FixRequest
	fix top.Fix
}

func (m Model) askFix(req top.FixRequest, label string) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fixTimeout)
		defer cancel()
		res, err := src.Fix(ctx, req)
		return fixMsg{req, label, res, err}
	}
}

// healthRow is what both kinds of row have in the box.
type healthRow struct {
	kind, name, state, detail string
	facts                     []top.Fact
	top.Health
}

// chosenHealth is the row in the open box, or the one under the cursor.
func (m Model) chosenHealth() (healthRow, bool) {
	id := m.boxID
	if m.box != boxDetail {
		r, _, ok := m.selected()
		if !ok {
			return healthRow{}, false
		}
		id = r.id
	}
	if m.view == viewServices {
		for _, s := range m.snap.Services {
			if s.Name == id {
				return healthRow{top.KindService, s.Name, s.State, s.Detail, s.Facts, s.Health}, true
			}
		}
		return healthRow{}, false
	}
	for _, p := range m.snap.Plugins {
		if p.Name != id {
			continue
		}
		add := []top.Fact{{Name: "Version", Text: p.Version}}
		if p.Tools+p.Tiles > 0 {
			add = append(add, top.Fact{Name: "Offers", Text: plural(p.Tools, "tool", "tools") + ", " + plural(p.Tiles, "tile", "tiles")})
		}
		if r := p.Runs; r.Runs > 0 {
			add = append(add, top.Fact{Name: "Runs", Text: fmt.Sprintf("%s since the gateway started, %s failed", count(r.Runs), count(r.Errors))},
				top.Fact{Name: "Last run", Text: fmt.Sprintf("%s, took %s; 95 of 100 take %s at most", ago(m.snap.Time, r.LastAt), secs(r.LastSeconds), secs(r.SlowSeconds))})
		}
		return healthRow{top.KindPlugin, p.Name, p.State, p.Detail, append(add, p.Facts...), p.Health}, true
	}
	return healthRow{}, false
}

// healthKey handles the keys of the two views; false = not one of them.
func (m Model) healthKey(s string) (Model, tea.Cmd, bool) {
	if m.box == boxDetail {
		step := map[string]int{"up": -1, "k": -1, "down": 1, "j": 1, "pgup": -10, "ctrl+b": -10, "pgdown": 10, "ctrl+f": 10, " ": 10,
			"home": -1 << 20, "g": -1 << 20, "end": 1 << 20, "G": 1 << 20}[s]
		if step != 0 {
			_, room := m.healthSize()
			m.scroll = max(min(m.scroll+step, len(m.healthLines())-room), 0)
			return m, nil, true
		}
	}
	n := -1
	switch {
	case s == "f":
	case m.box == boxDetail && len(s) == 1 && s[0] >= '1' && s[0] <= '9':
		n = int(s[0] - '1')
	default:
		return m, nil, false
	}
	if m.o.NoStop != "" {
		m.say(m.o.NoStop, true)
		return m, nil, true
	}
	h, ok := m.chosenHealth()
	f, helps := h.Help()
	if n >= 0 {
		if n >= len(h.Fixes) {
			return m, nil, true
		}
		f = h.Fixes[n]
	} else if !ok || !helps {
		t := "The gateway has no fix for this."
		if h.state == "ok" {
			t = "Nothing is wrong here."
		}
		if m.box == boxNone {
			t += " Enter shows the details."
		}
		m.say(t, false)
		return m, nil, true
	}
	if h.Last != nil && h.Last.State == top.FixRunning {
		m.say(h.Last.Label+": still at it.", false)
		return m, nil, true
	}
	req := top.FixRequest{Kind: h.kind, Name: h.name, Fix: f.ID}
	if f.Ask != "" {
		m.fixAsk = &fixAsk{req, f}
		return m, nil, true
	}
	m.startFix(req, f.Label)
	return m, m.askFix(req, f.Label), true
}

func (m Model) fixAskKey(s string) (Model, tea.Cmd) {
	a := *m.fixAsk
	switch s {
	case "y", "Y":
		m.fixAsk = nil
		m.startFix(a.req, a.fix.Label)
		return m, m.askFix(a.req, a.fix.Label)
	case "n", "N", "esc", "q":
		m.fixAsk = nil
	}
	return m, nil
}

// startFix shows that it runs before the next snapshot does.
func (m *Model) startFix(req top.FixRequest, label string) {
	m.setFix(req, top.FixResult{Label: label, State: top.FixRunning, At: m.snap.Time})
	m.say(req.Name+": "+label+"…", false)
}

func (m *Model) setFix(req top.FixRequest, r top.FixResult) {
	// The lists are the snapshot's: a copy of the Model shares them.
	if req.Kind == top.KindService {
		m.snap.Services = append([]top.Service(nil), m.snap.Services...)
		for i := range m.snap.Services {
			if m.snap.Services[i].Name == req.Name {
				m.snap.Services[i].Last = &r
			}
		}
		return
	}
	m.snap.Plugins = append([]top.Plugin(nil), m.snap.Plugins...)
	for i := range m.snap.Plugins {
		if m.snap.Plugins[i].Name == req.Name {
			m.snap.Plugins[i].Last = &r
		}
	}
}

func (m Model) fixDone(a fixMsg) Model {
	if a.err != nil {
		a.res = top.FixResult{Label: a.label, State: top.FixFailed, Text: a.err.Error(), At: m.snap.Time}
	}
	m.setFix(a.req, a.res)
	switch a.res.State {
	case top.FixFailed:
		m.say(a.req.Name+": "+a.res.Text, true)
	case top.FixRunning:
		m.say(a.req.Name+": still at it. The details show how it ends.", false)
	default:
		m.say(strings.TrimSpace(a.req.Name+": done. "+a.res.Text), false)
	}
	return m
}

// ---- the box ----

// hline is a line of the box: a label in its column, and a text.
type hline struct {
	label string
	lk    ink
	text  string
	k     ink
}

const healthW, healthLead = 100, 14

func (m Model) healthSize() (in, room int) {
	w := min(healthW, m.w-2)
	return w - 6, min(m.h-3, 60) - 4
}

func (m Model) healthLines() []hline {
	h, ok := m.chosenHealth()
	if !ok {
		return []hline{{text: "It is not there any more.", k: fg(cText)}}
	}
	in, _ := m.healthSize()
	var out []hline
	add := func(label string, lk ink, text string, k ink) {
		for i, l := range wrap(text, in-healthLead, 12) {
			if i > 0 {
				label = ""
			}
			out = append(out, hline{label, lk, l, k})
		}
	}
	gap := func() {
		if len(out) > 0 {
			out = append(out, hline{})
		}
	}
	st := h.state
	if h.Since != nil && m.snap.Time.Sub(*h.Since) > time.Minute {
		st += " since " + dayTime(m.snap.Time, *h.Since)
	}
	add("State", fg(cLabel), st, stateInk(h.state))
	if len(h.Problems) == 0 {
		add("Detail", fg(cLabel), h.detail, fg(cText))
	}
	for _, p := range h.Problems {
		gap()
		add("Problem", stateInk(p.State), p.Text, fg(cText))
		add("To do", fg(cLabel), p.Do, fg(cMain))
	}
	if len(h.Fixes) > 0 || h.Last != nil {
		gap()
	}
	for i, f := range h.Fixes {
		if i == 9 {
			break
		}
		t := f.Label
		if f.Ask != "" {
			t += " (asks first)"
		}
		k := fg(cText)
		if f.Helps {
			k = fg(cMain)
		}
		add(fmt.Sprintf("Press %d", i+1), bold(cWhite), t, k)
	}
	if l := h.Last; l != nil {
		k, how := fg(cOK), "done"
		switch l.State {
		case top.FixFailed:
			k, how = fg(cCrit), "failed"
		case top.FixRunning:
			k, how = fg(cWarn), "running"
		}
		t := l.Label + ": " + how
		if l.State != top.FixRunning {
			t += " at " + dayTime(m.snap.Time, l.At)
		}
		if l.Text != "" {
			t += ". " + l.Text
		}
		add("Last try", fg(cLabel), t, k)
	}
	if len(h.facts) > 0 {
		gap()
	}
	was := ""
	for _, f := range h.facts {
		name := f.Name
		if name == was { // several of a kind
			name = ""
		}
		was = f.Name
		add(name, fg(cLabel), f.Text, fg(cText))
	}
	if len(h.Changes) > 0 {
		gap()
	}
	for i, c := range h.Changes {
		label := ""
		if i == 0 {
			label = "Before"
		}
		add(label, fg(cLabel), strings.TrimSpace(dayTime(m.snap.Time, c.At)+"  "+c.State+"  "+c.Detail), fg(cMuted))
	}
	return out
}

// dayTime is a time of day, with the day when it was not today.
func dayTime(now, t time.Time) string {
	now, t = now.Local(), t.Local()
	if now.YearDay() == t.YearDay() && now.Year() == t.Year() {
		return t.Format("15:04:05")
	}
	return t.Format("Jan 2 15:04")
}

func (m Model) healthBox(g *grid) {
	lines := m.healthLines()
	_, room := m.healthSize()
	from := max(min(m.scroll, len(lines)-room), 0)
	shown := lines[from:min(from+room, len(lines))]
	title := m.boxID
	if m.view == viewPlugins {
		title = "Plugin " + title
	}
	g.dim()
	y, x, in := g.frame(healthW, len(shown)+4, title, bold(cWhite), bgBox)
	for i, l := range shown {
		g.put(y+i, x, l.label, l.lk)
		g.put(y+i, x+healthLead, l.text, l.k)
	}
	more := ""
	if rest := len(lines) - from - len(shown); rest > 0 {
		more = fmt.Sprintf(" ↓ %d more lines ", rest)
	} else if from > 0 {
		more = " ↑ more above "
	}
	if more != "" {
		g.right(y+len(shown)+1, x+in, more, bold(cLabel))
	}
}

func (m Model) healthKeys() [][2]string {
	h, ok := m.chosenHealth()
	if m.box == boxDetail {
		keys := [][2]string{{"Esc", "Back"}, {"↑ ↓", "Scroll"}}
		if ok && len(h.Fixes) > 0 {
			n := "1"
			if len(h.Fixes) > 1 {
				n = fmt.Sprintf("1-%d", min(len(h.Fixes), 9))
			}
			keys = append(keys, [2]string{n, "Do it"})
		}
		return keys
	}
	keys := [][2]string{{"0-9", "View"}, {"Enter", "Details"}}
	if f, helps := h.Help(); ok && helps {
		w := 34
		if !m.wide() {
			w = 22
		}
		keys = append(keys, [2]string{"f", cut(f.Label, w)})
	}
	if m.wide() {
		keys = append(keys, [2]string{"/", "Filter"})
	}
	return append(keys, [2]string{"s S", "Sort"}, [2]string{"?", "Help"}, [2]string{"q", "Quit"})
}
