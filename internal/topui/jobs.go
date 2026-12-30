package topui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// The Jobs view: the scheduled jobs and what can be done to them
// (docs/top.md, "Cron jobs"). A change names the state of the job that was
// on the screen, so it never lands on a job that has changed since.

type jobMsg struct {
	req  top.JobRequest
	name string
	job  top.Job
	err  error
	form bool // the job was fetched to be edited
}

func (jobMsg) topMsg() {}

// jobAsk is a stop or removal waiting for its yes.
type jobAsk struct {
	job    top.Job
	action string
}

func (a jobAsk) yes() string {
	if a.action == top.JobRemove {
		return "Remove"
	}
	return "Stop"
}

func (m Model) askJob(req top.JobRequest, name string, form bool) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		j, err := src.Job(ctx, req)
		return jobMsg{req, name, j, err, form}
	}
}

// chosenJob is the job in the open box, or the one under the cursor.
func (m Model) chosenJob() (top.Job, bool) {
	id := m.boxID
	if m.box != boxDetail {
		r, _, ok := m.selected()
		if !ok {
			return top.Job{}, false
		}
		id = r.id
	}
	for _, j := range m.snap.Jobs {
		if j.ID == id {
			return j, true
		}
	}
	return top.Job{}, false
}

// jobKey handles the keys of the Jobs view; false = not one of them.
func (m Model) jobKey(s string) (Model, tea.Cmd, bool) {
	what := map[string]string{"e": "", "r": "schedule", "m": "model", "o": "", "a": "", "n": "run", "x": "stop", "f9": "stop", "d": ""}
	need, ok := what[s]
	if !ok {
		return m, nil, false
	}
	if m.o.NoStop != "" {
		m.say(m.o.NoStop, true)
		return m, nil, true
	}
	if s == "a" {
		id := newJobID()
		m.form = &jobForm{job: top.Job{ID: id}, fresh: true, loading: true}
		return m, m.askJob(top.JobRequest{ID: id, Action: top.JobNew}, "A new job", true), true
	}
	j, ok := m.chosenJob()
	if !ok {
		m.say("There is no job here.", true)
		return m, nil, true
	}
	if need != "" && !j.Can(need) {
		m.say("Not for this job. "+j.Note, true)
		return m, nil, true
	}
	req := top.JobRequest{ID: j.ID, Rev: j.Rev}
	switch s {
	case "e", "r", "m":
		at := map[string]int{"e": fieldName, "r": fieldSchedule, "m": fieldModel}[s]
		m.form = &jobForm{job: j, at: at, loading: true}
		return m, m.askJob(top.JobRequest{ID: j.ID, Action: top.JobGet}, j.Name, true), true
	case "o":
		req.Action = top.JobPause
		if !j.Enabled {
			req.Action = top.JobResume
		}
	case "n":
		if j.Running {
			m.say(j.Name+" is running already.", true)
			return m, nil, true
		}
		req.Action = top.JobRun
	case "x", "f9":
		if !j.Running {
			m.say(j.Name+" is not running. o pauses it, d removes it.", true)
			return m, nil, true
		}
		m.jobAsk = &jobAsk{j, top.JobStop}
		return m, nil, true
	case "d":
		m.jobAsk = &jobAsk{j, top.JobRemove}
		return m, nil, true
	}
	return m, m.askJob(req, j.Name, false), true
}

func (m Model) jobAskKey(s string) (Model, tea.Cmd) {
	switch s {
	case "y", "Y":
		a := *m.jobAsk
		m.jobAsk = nil
		return m, m.askJob(top.JobRequest{ID: a.job.ID, Rev: a.job.Rev, Action: a.action}, a.job.Name, false)
	case "n", "N", "esc", "q":
		m.jobAsk = nil
	}
	return m, nil
}

// jobDone takes the gateway's answer.
func (m Model) jobDone(a jobMsg) (Model, tea.Cmd) {
	if a.req.Action == top.JobCheck {
		m.checked(a)
		return m, nil
	}
	if a.req.Action == top.JobGet || a.req.Action == top.JobNew {
		switch f := m.form; {
		case !a.form:
			if a.err == nil {
				m.whole = a.job
			}
		case f == nil || !f.loading || f.job.ID != a.req.ID: // closed meanwhile
		case a.err != nil:
			m.form = nil
			m.say(a.name+": "+a.err.Error(), true)
		default:
			a.job.ID = a.req.ID
			next := newJobForm(a.job, m.snap.JobModels, f.at)
			next.fresh = f.fresh
			m.form = next
			if !f.fresh {
				return m, m.askCheck()
			}
		}
		return m, nil
	}
	if f := m.form; f != nil && f.saving && f.job.ID == a.req.ID && (a.req.Action == top.JobSet || a.req.Action == top.JobCreate) {
		if a.err != nil {
			next := *f
			next.saving, next.err = false, a.err.Error()
			m.form = &next
			return m, nil
		}
		m.form = nil
	}
	if a.err != nil {
		m.say(a.name+": "+a.err.Error(), true)
		return m, nil
	}
	switch j := a.job; a.req.Action {
	case top.JobRun:
		m.say("Started "+a.name+".", false)
	case top.JobStop:
		m.say("Stopped the run of "+a.name+". It comes up again as scheduled.", false)
	case top.JobPause:
		m.say("Paused "+a.name+". o resumes it.", false)
	case top.JobResume:
		m.say("Resumed "+a.name+nextWords(m.snap.Time, j)+".", false)
	case top.JobRemove:
		m.say("Removed "+a.name+".", false)
		m.box = boxNone
	case top.JobSet:
		m.say("Saved "+j.Name+nextWords(m.snap.Time, j)+".", false)
	}
	if a.req.Action == top.JobCreate {
		m.say("Created "+a.job.Name+nextWords(m.snap.Time, a.job)+".", false)
		m.box, m.whole = boxNone, a.job
		m.filter = ""
		m.lists[viewJobs].id = a.job.ID
		for _, j := range m.snap.Jobs {
			if j.ID == a.job.ID {
				return m, nil
			}
		}
		m.snap.Jobs = append(append([]top.Job{}, m.snap.Jobs...), a.job)
		return m, nil
	}
	// Show it before the next reading does.
	list := make([]top.Job, 0, len(m.snap.Jobs))
	for _, j := range m.snap.Jobs {
		if j.ID == a.req.ID {
			if a.req.Action == top.JobRemove {
				continue
			}
			j = a.job
			m.whole = j
		}
		list = append(list, j)
	}
	m.snap.Jobs = list
	return m, nil
}

func nextWords(now time.Time, j top.Job) string {
	if j.Next == nil {
		return ""
	}
	return ", next " + when(now, *j.Next)
}

// when writes a time to come, in that time's own zone: the gateway's.
func when(now, t time.Time) string {
	now = now.In(t.Location())
	d := t.Sub(now)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 24*time.Hour && t.Day() == now.Day():
		return t.Format("15:04")
	case d < 6*24*time.Hour:
		return t.Format("Mon 15:04")
	case t.Year() == now.Year() || d < 180*24*time.Hour:
		return t.Format("Jan 2")
	}
	return t.Format("Jan 2006")
}

var allJobCols = []col{
	{title: "JOB", w: 14, flex: 2}, {title: "STATE", w: 7}, {title: "SCHEDULE", w: 15, flex: 1}, {title: "NEXT", w: 9, right: true}, {title: "LAST", w: 7, right: true},
	{title: "TOOK", w: 5, right: true}, {title: "RUNS", w: 5, right: true}, {title: "FAIL", w: 4, right: true}, {title: "MODEL", w: 11, flex: 1}, {title: "DETAIL", w: 10, flex: 3},
	{title: "TYPE", w: 11}, {title: "ID", w: 8, flex: 4},
}

// jobCols are the columns that fit, and their places in a row.
func (m Model) jobCols() ([]col, []int) {
	pick := []int{0, 10, 1, 3} // STATE tells a failing job
	switch {
	case m.w >= 145:
		pick = []int{0, 11, 10, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	case m.w >= 126:
		pick = []int{0, 11, 10, 1, 2, 3, 4, 5, 6, 7, 8}
	case m.w >= 116: // without TOOK, so that ids are not cut
		pick = []int{0, 11, 10, 1, 2, 3, 4, 6, 7, 8}
	case m.w >= 96:
		pick = []int{0, 11, 10, 1, 2, 3, 7, 8}
	case m.w >= 76:
		pick = []int{0, 11, 10, 1, 2, 3}
	}
	var out []col
	for _, i := range pick {
		out = append(out, allJobCols[i])
	}
	return out, pick
}

// jobType says what a job is: who starts it and whether it takes a model.
func jobType(j top.Job) (string, ink) {
	switch j.Kind {
	case top.JobShell:
		return "cron script", fg(cWarn)
	case top.JobBuiltin:
		return "built-in", fg(cMuted)
	}
	return "model turn", fg(cMain)
}

// jobRuns says the same in full.
func jobRuns(j top.Job) (by, what string) {
	switch j.Kind {
	case top.JobShell:
		return "the system's crontab", "a shell command; Conduit runs no model for it"
	case top.JobBuiltin:
		return "Conduit", "Conduit's own code, without a model"
	}
	return "Conduit", "a turn of the agent, with a model"
}

func jobState(j top.Job) (string, ink) {
	switch {
	case j.Running:
		return "running", bold(cMain)
	case !j.Enabled:
		return "paused", fg(cWarn)
	case j.Failures > 0:
		return "failed", fg(cCrit)
	}
	return "ready", fg(cOK)
}

func (m Model) jobRows() []row {
	out := make([]row, 0, len(m.snap.Jobs))
	for _, j := range m.snap.Jobs {
		st, sk := jobState(j)
		next, last := "", "never"
		if j.Next != nil {
			next = when(m.snap.Time, *j.Next)
		}
		if j.Last != nil {
			last = ago(m.snap.Time, *j.Last)
		} else if j.Kind == top.JobShell {
			last = "–"
		}
		model, mk := j.Model, fg(cText)
		switch {
		case !j.UsesModel:
			model, mk = "none", fg(cMuted)
		case model == "":
			model, mk = "default", fg(cMuted)
		}
		typ, tk := jobType(j)
		runs, fails := count(j.Runs), count(j.Failures)
		if j.Kind == top.JobShell { // nobody tells the gateway
			runs, fails = "–", "–"
		}
		detail, dk := j.Prompt, fg(cMuted)
		if j.Error != "" && j.Failures > 0 {
			detail, dk = j.Error, fg(cCrit)
		}
		fk := fg(cMuted)
		if j.Failures > 0 {
			fk = fg(cCrit)
		}
		order := map[string]float64{}
		if j.Next != nil {
			order["NEXT"] = float64(j.Next.Unix())
		}
		if j.Last != nil {
			order["LAST"] = m.snap.Time.Sub(*j.Last).Seconds()
		}
		if j.Kind != top.JobShell {
			order["TOOK"], order["RUNS"], order["FAIL"] = j.Seconds, float64(j.Runs), float64(j.Failures)
		}
		out = append(out, row{
			id: j.ID, dim: !j.Enabled, find: strings.Join([]string{j.Name, j.ID, st, typ, j.When, j.Model, j.Prompt}, " "),
			cells: []part{{j.Name, fg(cText)}, {st, sk}, {j.When, fg(cText)}, {next, fg(cText)}, {strings.TrimSuffix(last, " ago"), fg(cText)},
				{secs(j.Seconds), fg(cText)}, {runs, fg(cText)}, {fails, fk}, {model, mk}, {detail, dk}, {typ, tk}, {j.ID, fg(cMuted)}},
			sort: order,
		})
	}
	return out
}

func (m Model) jobTrouble() bool {
	for _, j := range m.snap.Jobs {
		if j.Enabled && j.Failures > 0 {
			return true
		}
	}
	return false
}

func jobKeys(wide, box bool) [][2]string {
	keys := [][2]string{{"a", "Add"}, {"e", "Edit"}, {"r", "Reschedule"}, {"m", "Model"}, {"o", "Pause"}, {"n", "Run now"}, {"x", "Stop"}, {"d", "Remove"}}
	switch {
	case box:
		return append([][2]string{{"Esc", "Back"}}, keys[1:]...)
	case wide:
		return append(append([][2]string{{"Enter", "Details"}}, keys...), [2]string{"?", "Help"}, [2]string{"q", "Quit"})
	}
	return append(keys, [2]string{"?", "Help"})
}

// jobBox shows everything about a job.
func (m Model) jobBox(g *grid, j top.Job) {
	st, k := jobState(j)
	y, x, in := g.frame(96, g.h-3, j.Name, bold(cWhite), bgBox)
	end := g.h - 4
	g.put(y-2, x+textWidth(cut(j.Name, 88))+2, " "+st+" ", k)
	sched := j.When
	if j.Schedule != j.When {
		sched += "  (" + j.Schedule + ")"
	}
	next, last := "", ""
	if j.Next != nil {
		next = j.Next.Format("Mon Jan 2 15:04 MST")
		if j.Next.Sub(m.snap.Time) < time.Hour {
			next += ", " + when(m.snap.Time, *j.Next)
		}
	}
	if j.Last != nil {
		last = j.Last.In(zoneOf(j)).Format("Mon Jan 2 15:04")
		if j.Seconds > 0 {
			last += ", took " + secs(j.Seconds)
		}
	}
	by, kind := jobRuns(j)
	model := j.Model
	if !j.UsesModel {
		model = ""
	} else if model == "" {
		model = "the default"
	}
	if j.Once {
		kind += ", once"
	}
	runs := count(j.Runs)
	if j.Failures > 0 {
		runs += ", the last " + count(j.Failures) + " failed"
	}
	if j.Kind == top.JobShell {
		runs = ""
	}
	y = g.facts(y, x, in, end, []fact{{"Runs", kind}, {"Started by", by}, {"Schedule", sched}, {"Next", next}, {"Last", last}, {"So far", runs}, {"Error", j.Error},
		{"Model", model}, {"Sent to", j.Target}, {"Job", j.ID}, {"Note", j.Note}})
	if y+2 > end {
		return
	}
	text := j.Prompt
	if m.whole.ID == j.ID && m.whole.Rev == j.Rev {
		text = m.whole.Prompt
	}
	y++
	head := "Prompt"
	if j.Kind == top.JobShell {
		head = "Command"
	}
	g.put(y, x, head, bold(cMuted))
	y++
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if w := wrap(l, in, 50); len(w) > 0 {
			lines = append(lines, w...)
		} else {
			lines = append(lines, "")
		}
	}
	if room := end - y + 1; len(lines) > room {
		more := len(lines) - room + 1
		lines = append(lines[:room-1:room-1], plural(more, "more line", "more lines"))
	}
	for _, l := range lines {
		g.put(y, x, l, fg(cText))
		y++
	}
}

// zoneOf is the gateway's zone as far as the job's times tell it.
func zoneOf(j top.Job) *time.Location {
	if j.Next != nil {
		return j.Next.Location()
	}
	return j.Last.Location()
}

func (m Model) jobAskBox(g *grid) {
	a := m.jobAsk
	title, lines := "Stop this run?", []string{a.job.Name + " stops now and keeps its schedule.", "What it has not finished is not done until it comes up again."}
	if a.action == top.JobRemove {
		title, lines = "Remove this job?", []string{a.job.Name + " and its history are removed. There is no undo; o pauses it instead."}
		if a.job.Running {
			lines = append(lines, "The run in progress goes on to its end.")
		}
		if a.job.Note != "" {
			lines = append(lines, a.job.Note)
		}
	}
	m.yesNo(g, title, lines, a.yes())
}

// yesNo draws a question over the screen.
func (m Model) yesNo(g *grid, title string, lines []string, yes string) {
	if m.box == boxNone {
		g.dim()
	}
	in := min(76, g.w-2) - 6
	var text []string
	for _, l := range lines {
		text = append(text, wrap(l, in, 4)...)
	}
	y, x, _ := g.frame(76, len(text)+6, title, bold(cWarn), bgBar)
	for _, l := range text {
		g.put(y, x, l, fg(cText))
		y++
	}
	nx := g.put(y+1, x, " y  "+yes+" ", bold(cWhite).on(bgStop))
	g.put(y+1, nx+3, " n  Leave it ", bold(cWhite).on(bgSel))
}
