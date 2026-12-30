package topui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// The form that changes a job or makes a new one. A change sends only what
// was changed, and the gateway judges it: a refusal is shown in the form, with the text kept.

const (
	fieldName = iota
	fieldType // only of a new job
	fieldSchedule
	fieldModel
	fieldTarget // only of a new job
	fieldPrompt
	fieldCount
)

var fieldNames = [fieldCount]string{"Name", "Type", "Schedule", "Model", "Send to", "Prompt"}

// The words of top.Job.Fixed.
var fieldKeys = [fieldCount]string{"name", "", "schedule", "model", "", "prompt"}

// input is a text being typed. The slices are replaced, never written to:
// a Model is copied with its form.
type input struct {
	r []rune
	c int // where the next character goes
}

func (i input) insert(s []rune) input {
	r := make([]rune, 0, len(i.r)+len(s))
	r = append(append(append(r, i.r[:i.c]...), s...), i.r[i.c:]...)
	return input{r, i.c + len(s)}
}

func (i input) remove(from, to int) input {
	from, to = max(from, 0), min(to, len(i.r))
	if from >= to {
		return i
	}
	r := append(append(make([]rune, 0, len(i.r)), i.r[:from]...), i.r[to:]...)
	return input{r, from}
}

func (i input) home() int {
	c := i.c
	for c > 0 && i.r[c-1] != '\n' {
		c--
	}
	return c
}

func (i input) end() int {
	c := i.c
	for c < len(i.r) && i.r[c] != '\n' {
		c++
	}
	return c
}

type jobForm struct {
	job     top.Job
	fresh   bool // a new job
	models  []string
	help    schedHelp
	in, was [fieldCount]input
	at      int
	loading bool
	saving  bool
	leaving bool // Esc was pressed with changes
	err     string
}

func newJobForm(j top.Job, models []string, at int) *jobForm {
	f := &jobForm{job: j, models: append([]string{""}, models...), at: at}
	for i, s := range [fieldCount]string{j.Name, typeTurn, j.Edit, j.Model, j.Target, j.Prompt} {
		r := []rune(s)
		f.in[i] = input{r, len(r)}
	}
	f.in[fieldPrompt].c = 0
	f.was = f.in
	if !f.open(f.at) {
		f.step(1)
	}
	return f
}

func (f *jobForm) field() int { return f.at }
func (f *jobForm) open(i int) bool {
	switch {
	case i == fieldType:
		return f.fresh
	case i == fieldTarget:
		return f.fresh && !f.shell()
	case i == fieldModel && f.shell():
		return false
	}
	return f.job.Can(fieldKeys[i])
}

// The types a new job may have, as the list calls them.
const (
	typeTurn   = "model turn"
	typeScript = "cron script"
)

// shell reports whether the job is a command for the system's cron.
func (f *jobForm) shell() bool {
	if f.fresh {
		return string(f.in[fieldType].r) == typeScript
	}
	return f.job.Kind == top.JobShell
}

// shown reports whether field i is drawn; a job that exists shows what it
// cannot change, too.
func (f *jobForm) shown(i int) bool {
	return f.open(i) || !f.fresh && i != fieldType && i != fieldTarget
}

func (f *jobForm) step(d int) {
	for range fieldCount {
		f.at = (f.at + d + fieldCount) % fieldCount
		if f.open(f.at) {
			return
		}
	}
}

func (f *jobForm) changed(i int) bool { return string(f.in[i].r) != string(f.was[i].r) }

func (f *jobForm) request() (top.JobRequest, bool) {
	r := top.JobRequest{ID: f.job.ID, Rev: f.job.Rev, Action: top.JobSet}
	if f.fresh {
		r.Action, r.Kind = top.JobCreate, f.kind()
	}
	any := false
	for i, to := range [fieldCount]**string{&r.Name, new(*string), &r.Schedule, &r.Model, &r.Target, &r.Prompt} {
		if f.changed(i) {
			any = true
		}
		if f.fresh || f.changed(i) {
			s := string(f.in[i].r)
			if f.fresh && !f.open(i) {
				s = ""
			}
			*to = &s
		}
	}
	return r, any
}

// missing puts the cursor on a field a new job cannot be without.
func (f *jobForm) missing() bool {
	if !f.fresh {
		return false
	}
	why := [fieldCount]string{fieldName: "give the job a name", fieldSchedule: "say when it runs", fieldPrompt: "say what the agent is to do"}
	if f.shell() {
		why[fieldPrompt] = "give the command to run"
	}
	for i, w := range why {
		if w != "" && strings.TrimSpace(string(f.in[i].r)) == "" {
			f.at, f.err = i, w
			return true
		}
	}
	return false
}

// choices are what the arrow keys go through in field i.
func (f *jobForm) choices(i int) []string {
	switch i {
	case fieldModel:
		return f.models
	case fieldType:
		return []string{typeTurn, typeScript}
	case fieldTarget:
		return append(append([]string{}, f.job.Targets...), "")
	}
	return nil
}

func (m Model) formKey(k tea.KeyMsg) (Model, tea.Cmd) {
	next, cmd := m.formEdit(k)
	// A schedule that reads differently now is judged again.
	if f := next.form; f != nil && !f.loading && !f.saving && f.schedKey() != f.help.asked {
		return next, tea.Batch(cmd, next.askCheck())
	}
	return next, cmd
}

func (m Model) formEdit(k tea.KeyMsg) (Model, tea.Cmd) {
	f := *m.form
	s := k.String()
	if f.loading || f.saving {
		if s == "esc" {
			m.form = nil
			if f.saving {
				m.say("The change was sent already.", true)
			}
		}
		return m, nil
	}
	_, dirty := f.request()
	leaving := f.leaving
	f.leaving = false
	m.form = &f
	in := &f.in[f.at]
	long := f.at == fieldPrompt
	switch s {
	case "esc":
		if dirty && !leaving {
			f.leaving = true
			return m, nil
		}
		m.form = nil
		return m, nil
	case "ctrl+s":
		req, any := f.request()
		if !any {
			m.form = nil
			m.say("Nothing was changed.", false)
			return m, nil
		}
		if f.err = ""; f.missing() {
			return m, nil
		}
		f.saving = true
		return m, m.askJob(req, string(f.in[fieldName].r), false)
	case "tab":
		f.step(1)
		return m, nil
	case "shift+tab":
		f.step(-1)
		return m, nil
	case "up", "down":
		d := 1
		if s == "up" {
			d = -1
		}
		if long {
			if c, ok := vertical(in.r, in.c, m.formWidth(), d); ok {
				in.c = c
				return m, nil
			}
		}
		f.step(d)
		return m, nil
	}
	if f.at == fieldSchedule && f.scheduleKey(s) {
		return m, nil
	}
	if list := f.choices(f.at); list != nil && (s == "left" || s == "right") {
		at := -1
		for i, n := range list {
			if n == string(in.r) {
				at = i
			}
		}
		switch {
		case s == "right":
			at = (at + 1) % len(list)
		case at <= 0:
			at = len(list) - 1
		default:
			at--
		}
		r := []rune(list[at])
		*in = input{r, len(r)}
		return m, nil
	}
	if (f.at == fieldTarget || f.at == fieldType) && s != "enter" { // chosen, not typed
		return m, nil
	}
	w := 0
	if long {
		w = m.formWidth()
	}
	if s == "enter" && (!long || f.shell()) { // a crontab line is one line
		f.step(1)
		return m, nil
	}
	*in, _ = in.key(k, w, 10)
	return m, nil
}

// span is one line on the screen: the runes from a up to b.
type span struct{ a, b int }

func cellWidth(r rune) int {
	if r == '\t' {
		return 1
	}
	return runeWidth(r)
}

// flow breaks a text into lines of at most w cells, at a space when there
// is one. The break itself belongs to no line.
func flow(r []rune, w int) []span {
	var out []span
	a, used, space := 0, 0, -1
	for i := 0; i < len(r); i++ {
		if r[i] == '\n' {
			out = append(out, span{a, i})
			a, used, space = i+1, 0, -1
			continue
		}
		n := cellWidth(r[i])
		if used+n > w {
			if space >= a {
				out = append(out, span{a, space + 1})
				a = space + 1
			} else {
				out = append(out, span{a, i})
				a = i
			}
			used, space = 0, -1
			for _, x := range r[a:i] {
				used += cellWidth(x)
			}
		}
		used += n
		if r[i] == ' ' {
			space = i
		}
	}
	return append(out, span{a, len(r)})
}

// lineOf is the line the cursor is on.
func lineOf(ls []span, c int) int {
	for i := len(ls) - 1; i > 0; i-- {
		if c >= ls[i].a {
			return i
		}
	}
	return 0
}

// vertical moves the cursor d lines, or as far as there are any; false =
// there is none.
func vertical(r []rune, c, w, d int) (int, bool) {
	ls := flow(r, w)
	at := lineOf(ls, c)
	to := min(max(at+d, 0), len(ls)-1)
	if to == at {
		return c, false
	}
	last := ls[to].b
	if to+1 < len(ls) && ls[to+1].a == last { // a soft break: its end is the next line's start
		last--
	}
	return min(ls[to].a+c-ls[at].a, max(last, ls[to].a)), true
}

const formLead = 11

func (m Model) formWidth() int { return max(min(96, m.w-2)-6-1, 10) } // one cell for the cursor at the end

func (m Model) formBox(g *grid) {
	f := m.form
	if m.box == boxNone {
		g.dim()
	}
	h := g.h - 3
	title := "Change " + f.job.Name
	if f.fresh {
		title = "New job"
	}
	if f.loading {
		y, x, in := g.frame(96, 5, title, bold(cWhite), bgBox)
		g.put(y, x, cut("Asking the gateway…", in), fg(cMuted))
		return
	}
	y, x, in := g.frame(96, h, title, bold(cWhite), bgBox)
	bottom := g.h - 4 // the last line inside
	for i := range fieldPrompt {
		if !f.shown(i) {
			continue
		}
		k := fg(cLabel)
		if i == f.at {
			k = bold(cWhite)
		}
		g.put(y, x, fieldNames[i], k)
		w := in - formLead
		empty := len(f.in[i].r) == 0
		switch {
		case i == fieldModel && empty && i != f.at:
			g.put(y, x+formLead, "the default", fg(cMuted))
		case i == fieldTarget && empty && i != f.at:
			g.put(y, x+formLead, "nobody", fg(cMuted))
		default:
			f.line(g, y, x+formLead, w, i)
		}
		y++
		if i == fieldSchedule && i == f.at {
			y = m.scheduleHelp(g, y, x+formLead, w, bottom-3)
		}
	}
	hint := ""
	switch f.at {
	case fieldType:
		hint = "← → choose. The agent works on a prompt, with a model"
		if f.shell() {
			hint = "← → choose. The system's cron runs a command, as the gateway's user; no model"
		}
	case fieldModel:
		hint = "empty is the default; ← → go through the known ones, or type provider/model"
	case fieldTarget:
		hint = "← → choose the chat that gets the reply"
		if len(f.in[fieldTarget].r) == 0 {
			hint = "nobody gets the reply; the job can still act through its tools. ← → choose a chat"
		}
	}
	if hint != "" || f.at != fieldSchedule {
		g.put(y, x+formLead, cut(hint, in-formLead), fg(cMuted))
		y++
	}

	foot := []string{}
	k := fg(cMuted)
	switch {
	case f.saving:
		foot = []string{"Saving…"}
	case f.leaving:
		foot, k = []string{"Esc again throws the changes away; Ctrl+S saves them."}, bold(cWarn)
	case f.err != "":
		foot, k = wrap("Not saved: "+f.err, in, 3), bold(cCrit)
	case f.job.Note != "":
		foot = wrap(f.job.Note, in, 3)
	}
	for i, l := range foot {
		g.put(bottom-len(foot)+1+i, x, l, k)
	}
	if len(foot) > 0 {
		bottom -= len(foot) + 1
	}

	pk := fg(cLabel)
	if f.at == fieldPrompt {
		pk = bold(cWhite)
	}
	head := fieldNames[fieldPrompt]
	if f.shell() {
		head = "Command"
	}
	g.put(y, x, head, pk)
	if f.fresh && f.shell() {
		g.put(y, x+formLead, cut("one line; cron's PATH is short, so give full paths; its output reaches no chat", in-formLead), fg(cMuted))
		if barePercent(f.in[fieldPrompt].r) {
			y++
			g.put(y, x+formLead, cut(`cron ends the command at a bare %: write \%, as in date +\%F`, in-formLead), bold(cWarn))
		}
	}
	y++
	if room := bottom - y + 1; room > 0 {
		f.prompt(g, y, x, m.formWidth(), room)
	}
}

// barePercent reports a % that cron would take as the command's end.
func barePercent(r []rune) bool {
	for i, c := range r {
		if c == '%' && (i == 0 || r[i-1] != '\\') {
			return true
		}
	}
	return false
}

// line draws a one-line field.
func (f *jobForm) line(g *grid, y, x, w, i int) {
	k := fg(cText)
	switch {
	case !f.open(i):
		k = fg(cMuted)
	case f.changed(i):
		k = bold(cText)
	}
	g.typed(y, x, w, f.in[i], i == f.at, k)
}

func show(r rune) string {
	if r == '\t' {
		return " "
	}
	return string(r)
}

func (f *jobForm) prompt(g *grid, y, x, w, rows int) {
	k := fg(cText)
	if !f.open(fieldPrompt) {
		k = fg(cMuted)
	}
	g.flowed(y, x, w, rows, f.in[fieldPrompt], f.at == fieldPrompt, -1, func(span) ink { return k })
}
