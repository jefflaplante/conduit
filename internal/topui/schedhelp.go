package topui

import (
	"crypto/rand"
	"encoding/hex"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/scheduler"
	"conduit/internal/top"
)

// Help under the Schedule field. What each field of a cron expression says
// is worked out here, with every key; when the job runs comes from the
// gateway, which knows its time zone and the jobs' parser.

type schedHelp struct {
	asked string // the schedKey the gateway was asked about last
	text  string // the schedKey its answer is for
	job   top.Job
	err   string
	own   []rune // what stood there before the examples
	ex    int    // the example shown, 0 = own
}

func newJobID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

var (
	exRepeat = []string{"daily 7:30", "weekdays 7:30", "mon,thu 18:00", "every 15 min", "hourly", "monthly 1 9:00",
		"*/10 8-17 * * 1-5", "0 9 1,15 * *", "30 6 * jun-aug sat,sun"}
	exOnce = []string{"in 20 min", "18:30", "tomorrow 9:00"}
)

// kind is the kind a new job asks for.
func (f *jobForm) kind() string {
	switch {
	case !f.fresh:
		return ""
	case f.shell():
		return top.JobShell
	}
	return top.JobPrompt
}

// schedKey is what the gateway's answer depends on.
func (f *jobForm) schedKey() string { return f.kind() + " " + string(f.in[fieldSchedule].r) }

func (f *jobForm) examples() []string {
	switch {
	case f.fresh && !f.shell():
		return append(append([]string{}, exRepeat...), exOnce...)
	case f.job.Once:
		return exOnce
	}
	return exRepeat
}

// askCheck asks what the schedule means; m.form is replaced, as always.
func (m *Model) askCheck() tea.Cmd {
	f := *m.form
	m.form = &f
	text := string(f.in[fieldSchedule].r)
	f.help.asked = f.schedKey()
	if strings.TrimSpace(text) == "" || !f.open(fieldSchedule) {
		return nil
	}
	req := top.JobRequest{Action: top.JobCheck, Schedule: &text, Kind: f.kind()}
	if !f.fresh {
		req.ID = f.job.ID
	}
	return m.askJob(req, "", true)
}

// checked takes the answer, unless the text has changed since.
func (m *Model) checked(a jobMsg) {
	if m.form == nil || a.req.Schedule == nil || a.req.Kind+" "+*a.req.Schedule != m.form.schedKey() || a.req.ID != "" && a.req.ID != m.form.job.ID {
		return
	}
	f := *m.form
	m.form = &f
	f.help.text, f.help.job, f.help.err = f.schedKey(), a.job, ""
	if a.err != nil {
		f.help.err = a.err.Error()
	}
}

// known is the gateway's answer when it is about the text that stands there.
func (f *jobForm) known() (top.Job, bool) {
	h := f.help
	return h.job, h.err == "" && h.job.Schedule != "" && h.text == f.schedKey()
}

// scheduleKey handles the keys only this field has; f is a copy already.
func (f *jobForm) scheduleKey(s string) bool {
	in := &f.in[fieldSchedule]
	put := func(r []rune) { *in = input{r, len(r)} }
	switch s {
	case "ctrl+n", "ctrl+p":
		list := f.examples()
		if f.help.ex == 0 || string(in.r) != list[f.help.ex-1] {
			f.help.own, f.help.ex = in.r, 0
		}
		d := 1
		if s == "ctrl+p" {
			d = len(list)
		}
		f.help.ex = (f.help.ex + d) % (len(list) + 1)
		if f.help.ex == 0 {
			put(f.help.own)
		} else {
			put([]rune(list[f.help.ex-1]))
		}
	case "ctrl+t":
		j, ok := f.known()
		switch {
		case !ok || j.Once: // as cron, a single time would come every year
		case scheduler.ExplainCron(string(in.r)) == nil:
			put([]rune(j.Schedule))
		default:
			put([]rune(j.Edit))
		}
	default:
		return false
	}
	return true
}

// scheduleHelp draws the help from line y on, none below end.
func (m Model) scheduleHelp(g *grid, y, x, w, end int) int {
	f := m.form
	text := string(f.in[fieldSchedule].r)
	put := func(s string, k ink) {
		if y <= end {
			g.put(y, x, cut(s, w), k)
			y++
		}
	}
	j, ok := f.known()
	typed := scheduler.ExplainCron(text)
	parts := typed
	if parts == nil && ok && !j.Once {
		parts = scheduler.ExplainCron(j.Schedule)
	}
	bad := false
	for _, p := range typed {
		bad = bad || p.Problem != "" || p.Text == ""
	}

	switch {
	case strings.TrimSpace(text) == "":
		if f.fresh || !f.job.Once {
			put("In words: daily 7:30, weekdays 7:30, mon,thu 18:00, every 15 min, hourly", fg(cMuted))
		}
		if f.fresh && !f.shell() || f.job.Once {
			put("Once: in 20 min, 18:30, tomorrow 9:00, 2027-03-04 9:00", fg(cMuted))
		}
		put("Or cron: minute, hour, day of month, month, weekday, as in 30 7 * * 1-5", fg(cMuted))
	case ok && !bad:
		s := j.When
		if !j.Once { // When says "once" itself
			switch {
			case typed == nil:
				s = "as cron: " + j.Schedule
			case scheduler.ExplainCron(s) != nil:
				s = "fine, but too special to say in words"
			}
			if n := j.PerDay; n >= top.MaxPerDay {
				s += "; more than once a minute"
			} else if n > 1 {
				s += "; " + count(n) + " runs in the next 24 hours"
			}
		}
		put(s, bold(cOK))
	case !bad && f.help.err != "" && f.help.text == f.schedKey():
		put(f.help.err, bold(cWarn))
	case typed == nil:
		put("…", fg(cMuted))
	}

	at := -1
	if typed != nil {
		at = cronField(f.in[fieldSchedule], typed)
	}
	for i, p := range parts {
		if y > end {
			break
		}
		name, k := fg(cLabel), fg(cText)
		if i == at {
			name, k = bold(cWhite), bold(cWhite)
		}
		what := p.Means
		switch {
		case p.Text == "":
			what, k = "still missing", fg(cMuted)
		case p.Problem != "":
			what, k = p.Problem, bold(cWarn)
		}
		g.put(y, x, p.Name, name)
		g.put(y, x+14, cut(p.Text, 15), k)
		right := ""
		if i == at {
			right = p.Range + "   * , - /"
			g.right(y, x+w, right, fg(cMuted))
		}
		g.put(y, x+30, cut(what, w-31-textWidth(right)), k)
		y++
	}
	if ok && !bad {
		var next []string
		for _, t := range j.Upcoming {
			next = append(next, t.Format("Mon Jan 2 15:04"))
		}
		s := "Next: " + strings.Join(next, " · ")
		if len(j.Upcoming) > 0 {
			_, here := m.now().Zone()
			if _, there := j.Upcoming[0].Zone(); here != there || strings.Contains(j.Schedule, "TZ=") {
				s += " (" + j.Upcoming[0].Format("UTC-07:00") + ")"
			}
		}
		for _, l := range wrap(s, w, 2) {
			put(l, fg(cText))
		}
		for _, n := range scheduler.CronNotes(parts) {
			for _, l := range wrap(n, w, 2) {
				put(l, fg(cWarn))
			}
		}
	}
	return y + 1
}

// cronField is the part of the expression the cursor is in.
func cronField(in input, parts []scheduler.CronPart) int {
	before := string(in.r[:in.c])
	n := len(strings.Fields(before)) - 1
	if t := strings.TrimLeft(before, " "); strings.HasPrefix(t, "CRON_TZ=") || strings.HasPrefix(t, "TZ=") {
		n--
	}
	if before == "" || strings.HasSuffix(before, " ") {
		n++
	}
	if n < 0 || n >= len(parts) {
		return -1
	}
	return n
}
