package topui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// The Failed view: what went wrong with the scheduled jobs, to be looked at
// and repaired (docs/top.md, "Failed jobs"). A retry that succeeds resolves
// its row by itself.

type failureMsg struct {
	req  top.FailureRequest
	name string
	f    top.JobFailure
	err  error
}

func (failureMsg) topMsg() {}

// noteForm is the line in which a failure's note is written.
type noteForm struct {
	f      top.JobFailure
	in     input
	loaded bool
	err    string
}

func (m Model) askFailure(req top.FailureRequest, name string) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		f, err := src.Failure(ctx, req)
		return failureMsg{req, name, f, err}
	}
}

// chosenFailure is the one in the open box, or the one under the cursor.
func (m Model) chosenFailure() (top.JobFailure, bool) {
	id := m.boxID
	if m.box != boxDetail {
		r, _, ok := m.selected()
		if !ok {
			return top.JobFailure{}, false
		}
		id = r.id
	}
	for _, f := range m.snap.Failures {
		if f.ID == id {
			return f, true
		}
	}
	return top.JobFailure{}, false
}

// failureKey handles the keys of the Failed view; false = not one of them.
func (m Model) failureKey(s string) (Model, tea.Cmd, bool) {
	switch s {
	case "n", "e", "v", "w", "r":
	case "x", "f9":
		m.say("Nothing runs here. x stops a job's run under Jobs.", true)
		return m, nil, true
	default:
		return m, nil, false
	}
	if m.o.NoStop != "" {
		m.say(m.o.NoStop, true)
		return m, nil, true
	}
	f, ok := m.chosenFailure()
	if !ok {
		m.say("There is no failure here.", false)
		return m, nil, true
	}
	req := top.FailureRequest{ID: f.ID, Rev: f.Rev}
	switch s {
	case "e":
		for _, j := range m.snap.Jobs {
			if j.ID == f.JobID {
				m.form = &jobForm{job: j, at: fieldPrompt, loading: true}
				return m, m.askJob(top.JobRequest{ID: j.ID, Action: top.JobGet}, j.Name, true), true
			}
		}
		m.say("The job is not there any more. "+strings.TrimPrefix(f.NoRetry, "The job is not there any more."), true)
		return m, nil, true
	case "n":
		if f.NoRetry != "" {
			m.say(f.NoRetry, true)
			return m, nil, true
		}
		req.Action = top.FailureRetry
	case "v":
		req.Action = top.FailureSeen
		if f.State == top.FailureSeen {
			req.Action = top.FailureOpen
		}
	case "r":
		req.Action = top.FailureResolved
		if f.State == top.FailureResolved {
			req.Action = top.FailureOpen
		}
	case "w":
		m.noteForm = &noteForm{f: f}
		return m, m.askFailure(top.FailureRequest{ID: f.ID, Action: top.FailureGet}, f.Name), true
	}
	return m, m.askFailure(req, f.Name), true
}

// failureDone takes the gateway's answer.
func (m Model) failureDone(a failureMsg) Model {
	if n := m.noteForm; n != nil && n.f.ID == a.req.ID {
		next := *n
		m.noteForm = &next
		switch {
		case a.req.Action == top.FailureGet && !n.loaded:
			if a.err != nil {
				m.noteForm = nil
				m.say(a.name+": "+a.err.Error(), true)
				return m
			}
			r := []rune(a.f.Note)
			next.f, next.in, next.loaded = a.f, input{r, len(r)}, true
			return m
		case a.req.Action == top.FailureNote:
			if a.err != nil {
				next.err = a.err.Error()
				return m
			}
			m.noteForm = nil
		}
	}
	if a.err != nil {
		if a.name != "" {
			m.say(a.name+": "+a.err.Error(), true)
		}
		return m
	}
	switch a.req.Action {
	case top.FailureRetry:
		m.say("Started "+a.name+" again. If it succeeds, this is resolved.", false)
	case top.FailureSeen:
		m.say("Marked as seen. It stays here until a run succeeds or r resolves it.", false)
	case top.FailureOpen:
		m.say("Open again.", false)
	case top.FailureResolved:
		m.say("Resolved. It opens again if the same error comes back.", false)
	case top.FailureNote:
		m.say("Saved the note.", false)
	}
	m.failure = a.f
	// Show it before the next reading does, in its new place.
	var before, same, after []top.JobFailure
	rank := func(f top.JobFailure) int {
		return map[string]int{top.FailureOpen: 0, top.FailureSeen: 1, top.FailureResolved: 2}[f.State]
	}
	for _, f := range m.snap.Failures {
		switch {
		case f.ID == a.f.ID:
			same = []top.JobFailure{a.f}
		case rank(f) < rank(a.f) || rank(f) == rank(a.f) && f.Last.After(a.f.Last):
			before = append(before, f)
		default:
			after = append(after, f)
		}
	}
	m.snap.Failures = append(append(before, same...), after...)
	return m
}

func (m Model) noteKey(k tea.KeyMsg) (Model, tea.Cmd) {
	n := *m.noteForm
	m.noteForm = &n
	switch s := k.String(); {
	case s == "esc":
		m.noteForm = nil
	case !n.loaded:
	case s == "enter", s == "ctrl+s":
		text := string(n.in.r)
		return m, m.askFailure(top.FailureRequest{ID: n.f.ID, Action: top.FailureNote, Note: &text}, n.f.Name)
	default:
		n.err = ""
		n.in, _ = n.in.key(k, 0, 0)
	}
	return m, nil
}

func (m Model) noteBox(g *grid) {
	n := m.noteForm
	if m.box == boxNone {
		g.dim()
	}
	y, x, in := g.frame(84, 7, "Note on "+n.f.Name, bold(cWhite), bgBar)
	if !n.loaded {
		g.put(y, x, "Asking the gateway…", fg(cMuted))
		return
	}
	g.typed(y, x, in, n.in, true, fg(cText))
	foot, k := "What was wrong, and what was done about it.", fg(cMuted)
	if n.err != "" {
		foot, k = "Not saved: "+n.err, bold(cCrit)
	}
	g.put(y+2, x, cut(foot, in), k)
}

var allFailureCols = []col{
	{title: "JOB", w: 14, flex: 2}, {title: "STATE", w: 8}, {title: "CAUSE", w: 11}, {title: "TIMES", w: 5, right: true}, {title: "LAST", w: 7, right: true},
	{title: "SINCE", w: 7, right: true}, {title: "ERROR", w: 16, flex: 6}, {title: "TYPE", w: 11}, {title: "JOB ID", w: 8, flex: 2},
}

func (m Model) failureCols() ([]col, []int) {
	pick := []int{0, 1, 2, 4}
	switch {
	case m.w >= 116:
		pick = []int{0, 8, 7, 1, 2, 3, 4, 5, 6}
	case m.w >= 86:
		pick = []int{0, 1, 2, 3, 4, 6}
	case m.w >= 70:
		pick = []int{0, 1, 2, 3, 4}
	}
	var out []col
	for _, i := range pick {
		out = append(out, allFailureCols[i])
	}
	return out, pick
}

func failureState(f top.JobFailure) (string, ink) {
	switch f.State {
	case top.FailureResolved:
		return "resolved", fg(cOK)
	case top.FailureSeen:
		return "seen", fg(cWarn)
	}
	return "open", bold(cCrit)
}

func (m Model) failureRows() []row {
	var out []row
	was := ""
	for _, f := range m.snap.Failures {
		title := "To repair"
		if f.State == top.FailureResolved {
			title = "Resolved"
		}
		if title != was {
			out = append(out, row{divider: title})
			was = title
		}
		st, sk := failureState(f)
		typ, tk := jobType(top.Job{Kind: f.Kind})
		short := func(t time.Time) string { return strings.TrimSuffix(ago(m.snap.Time, t), " ago") }
		out = append(out, row{
			id: f.ID, dim: f.State == top.FailureResolved, find: strings.Join([]string{f.Name, f.JobID, st, f.Cause, typ, f.Error, f.Note}, " "),
			cells: []part{{f.Name, fg(cText)}, {st, sk}, {f.Cause, fg(cText)}, {count(f.Count), fg(cText)}, {short(f.Last), fg(cText)},
				{short(f.First), fg(cMuted)}, {shortError(f), fg(cMuted)}, {typ, tk}, {f.JobID, fg(cMuted)}},
			sort: map[string]float64{"TIMES": float64(f.Count), "LAST": m.snap.Time.Sub(f.Last).Seconds(), "SINCE": m.snap.Time.Sub(f.First).Seconds()},
		})
	}
	return out
}

// shortError leaves out what every error of a model turn begins with.
func shortError(f top.JobFailure) string {
	return strings.TrimPrefix(strings.TrimPrefix(f.Error, "AI execution failed: "), "AI provider error: ")
}

func failureKeys(wide, box bool) [][2]string {
	keys := [][2]string{{"n", "Retry now"}, {"e", "Edit job"}, {"v", "Seen"}, {"w", "Note"}, {"r", "Resolve"}}
	if box {
		return append([][2]string{{"Esc", "Back"}}, keys...)
	}
	if wide {
		return append(append([][2]string{{"Enter", "Details"}}, keys...), [2]string{"s S", "Sort"}, [2]string{"?", "Help"}, [2]string{"q", "Quit"})
	}
	keys[0][1], keys[1][1] = "Retry", "Edit"
	return append(append([][2]string{{"Enter", "Details"}}, keys...), [2]string{"?", "Help"})
}

// failureSettled says how a resolved failure came to be so.
func failureSettled(f top.JobFailure) string {
	if f.State != top.FailureResolved {
		return ""
	}
	how := map[string]string{"run": "by a run that succeeded", "owner": "by you", "agent": "by the agent", "removed": "because the job was removed", "old": "before failures were kept"}[f.By]
	return strings.TrimSpace(f.Changed.Local().Format("Mon Jan 2 15:04") + " " + how)
}

// failureJob says what became of the job.
func failureJob(f top.JobFailure) string {
	switch f.Job {
	case top.JobIsGone:
		if f.NoRetry == "" {
			return "ran once and is gone; a retry brings it back for one run"
		}
		return "not there any more"
	case top.JobIsPaused:
		return "paused"
	case top.JobIsChanged:
		return "changed since this failure"
	case top.JobIsRunning:
		return "running now"
	}
	return ""
}

func (m Model) failureBox(g *grid, f top.JobFailure) {
	st, k := failureState(f)
	if m.failure.ID == f.ID && m.failure.Rev == f.Rev {
		f = m.failure
	}
	y, x, in := g.frame(96, g.h-3, f.Name, bold(cWhite), bgBox)
	end := g.h - 4
	g.put(y-2, x+textWidth(cut(f.Name, 88))+2, " "+st+" ", k)
	day := func(t time.Time) string { return t.Local().Format("Mon Jan 2 15:04") }
	often := plural(f.Count, "time", "times")
	if f.Count > 1 {
		often += ", first " + day(f.First) + ", last " + day(f.Last)
	} else {
		often += ", " + day(f.Last)
	}
	if f.Reopened > 0 {
		often += "; came back " + plural(f.Reopened, "time", "times") + " after it was resolved"
	}
	_, kind := jobRuns(top.Job{Kind: f.Kind})
	for _, p := range []struct {
		name, text string
		k          ink
		most       int
	}{{"Cause", f.Cause, bold(cText), 1}, {"Error", f.Error, fg(cCrit), 8}, {"Repair", f.Hint, fg(cText), 4}, {"Failed", often, fg(cText), 2}, {"Job now", failureJob(f), fg(cText), 1},
		{"Resolved", failureSettled(f), fg(cText), 1}, {"Note", f.Note, fg(cText), 5}, {"Runs", kind, fg(cMuted), 1}, {"Job", f.JobID, fg(cMuted), 1}} {
		if p.text == "" {
			continue
		}
		g.put(y, x, p.name, fg(cLabel))
		for _, l := range wrap(p.text, in-12, p.most) {
			if y > end {
				return
			}
			g.put(y, x+12, l, p.k)
			y++
		}
	}
	if len(f.Runs) == 0 || y+2 > end {
		return
	}
	y++
	g.put(y, x, "Failed runs", bold(cMuted))
	g.right(y, x+in-1, "Took", bold(cMuted))
	y++
	for i, r := range f.Runs {
		if y == end && i < len(f.Runs)-1 {
			g.put(y, x, plural(len(f.Runs)-i, "more run", "more runs"), fg(cMuted))
			return
		}
		if y > end {
			return
		}
		g.put(y, x, day(r.At), fg(cText))
		g.put(y, x+18, cut(strings.Join(strings.Fields(r.Error), " "), in-28), fg(cMuted))
		g.right(y, x+in-1, secs(r.Seconds), fg(cText))
		y++
	}
}

// noFailures is what the empty view says.
func (m Model) noFailures() string {
	silent := 0
	for _, j := range m.snap.Jobs {
		if j.Unreported {
			silent++
		}
	}
	t := "No scheduled job has failed."
	if silent > 0 {
		t += fmt.Sprintf(" The runs of %s are not reported, so not known.", plural(silent, "cron script", "cron scripts"))
	}
	return t
}

// followFailure reads the open failure again once it has changed: the
// snapshot has only its start.
func (m Model) followFailure() tea.Cmd {
	if m.view != viewFailed || m.box != boxDetail || m.failure.ID != m.boxID {
		return nil
	}
	for _, f := range m.snap.Failures {
		if f.ID == m.boxID && f.Rev != m.failure.Rev {
			return m.askFailure(top.FailureRequest{ID: f.ID, Action: top.FailureGet}, "")
		}
	}
	return nil
}
