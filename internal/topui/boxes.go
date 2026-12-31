package topui

import (
	"fmt"
	"strings"

	"conduit/internal/top"
)

// frame dims the screen and draws a box of w by h cells in its middle. It
// returns the first cell inside and the inner width.
func (g *grid) frame(w, h int, title string, k ink, bg uint8) (y, x, in int) {
	w, h = min(w, g.w-2), min(h, g.h-3)
	y0, x0 := max((g.h-1-h)/2, 1), (g.w-w)/2
	g.box(y0, x0, y0+h-1, x0+w-1, ink{k.fg, bg, false})
	g.put(y0, x0+3, " "+cut(title, w-8)+" ", k)
	return y0 + 2, x0 + 3, w - 6
}

// wrap breaks s into lines of at most w cells, at spaces where it can.
func wrap(s string, w, most int) []string {
	var out []string
	line := ""
	flush := func() { out = append(out, strings.TrimRight(line, " ")); line = "" }
	for _, word := range strings.Fields(s) {
		for textWidth(word) > w {
			if line != "" {
				flush()
			}
			head := cut(word, w+1)
			head = strings.TrimSuffix(head, "…")
			if head == "" {
				break
			}
			line = head
			word = word[len(head):]
			flush()
		}
		if line != "" && textWidth(line)+1+textWidth(word) > w {
			flush()
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		flush()
	}
	if len(out) > most {
		out = out[:most]
		out[most-1] = cut(out[most-1]+" …", w)
	}
	return out
}

type fact struct{ name, text string }

// facts writes name and text pairs, the text wrapped.
func (g *grid) facts(y, x, in, end int, list []fact) int {
	const lead = 12
	for _, f := range list {
		if f.text == "" {
			continue
		}
		g.put(y, x, f.name, fg(cLabel))
		for _, l := range wrap(f.text, in-lead, 6) {
			if y > end {
				return y
			}
			g.put(y, x+lead, l, fg(cText))
			y++
		}
	}
	return y
}

// detail shows everything about the row that was opened.
func (m Model) detail(g *grid) {
	if m.view == viewTurns {
		for _, l := range [][]top.Turn{m.snap.Turns, m.snap.Finished} {
			for _, t := range l {
				if t.ID == m.boxID {
					g.dim()
					m.turnBox(g, t)
					return
				}
			}
		}
	}
	if m.view == viewJobs {
		for _, j := range m.snap.Jobs {
			if j.ID == m.boxID {
				g.dim()
				m.jobBox(g, j)
				return
			}
		}
	}
	if m.view == viewFailed {
		for _, f := range m.snap.Failures {
			if f.ID == m.boxID {
				g.dim()
				m.failureBox(g, f)
				return
			}
		}
		g.dim()
		y, x, _ := g.frame(60, 5, "Failure", bold(cWhite), bgBox)
		g.put(y, x, "It is not there any more.", fg(cText))
		return
	}
	title, list := m.boxID, []fact{{"", "It is not there any more."}}
	switch m.view {
	case viewProcs:
		for _, p := range m.snap.Procs {
			if fmt.Sprint(p.PID) == m.boxID {
				title = "Process " + m.boxID
				list = []fact{{"Command", p.Command}, {"Owner", p.Owner}, {"Session", p.SessionTag}, {"Parent", fmt.Sprint(p.PPID)},
					{"CPU", fmt.Sprintf("%.1f%% now, %s used", p.CPUPercent, clock(p.Seconds))}, {"Memory", size(p.RSSBytes) + " resident"},
					{"Running", clock(p.Age)}, {"Threads", count(p.Threads)}, {"Open files", count(p.OpenFiles)}}
			}
		}
	case viewModels:
		for _, s := range m.snap.Models {
			if s.Provider+"/"+s.Model == m.boxID {
				in := s.PromptTokens + s.CachedTokens
				first := secs(s.FirstTokenP50)
				if first != "" {
					first += " p50, " + secs(s.FirstTokenP95) + " p95"
				}
				list = []fact{{"Running", fmt.Sprintf("%d, %d waiting for a slot", s.Active, s.Waiting)}, {"Last hour", fmt.Sprintf("%s calls, %s failed", count(s.Calls), count(s.Errors))},
					{"Input", fmt.Sprintf("%s tokens, %s of them from the cache", count(in), count(s.CachedTokens))}, {"Output", count(s.OutputTokens) + " tokens"},
					{"Speed", strings.TrimSpace(speed(s.TokensPerSecond, false) + " tok/s a reply")}, {"First token", first}, {"In memory", m.loaded(s)}}
				if s.CostUSD > 0 {
					list = append(list, fact{"Cost", fmt.Sprintf("$%.4f in the last hour", s.CostUSD)})
				}
			}
		}
	case viewPlugins:
		for _, p := range m.snap.Plugins {
			if p.Name == m.boxID {
				list = []fact{{"State", p.State}, {"Detail", p.Detail}, {"Version", p.Version}, {"Offers", plural(p.Tools, "tool", "tools") + ", " + plural(p.Tiles, "tile", "tiles")},
					{"Runs", fmt.Sprintf("%s since the gateway started, %s failed", count(p.Runs.Runs), count(p.Runs.Errors))}, {"Last run", ago(m.snap.Time, p.Runs.LastAt)},
					{"Took", secs(p.Runs.LastSeconds)}, {"P95", secs(p.Runs.SlowSeconds)}}
				if p.Every > 0 {
					list = append(list, fact{"Timer", fmt.Sprintf("every %d s", p.Every)})
				}
			}
		}
	case viewAI:
		if e, ok := m.chosenAI(); ok {
			title = e.Name
			st, _ := aiState(e)
			if e.Kind == top.AIAlias {
				list = []fact{{"Stands for", e.Model}, {"Taken by", e.Type}, {"State", st}, {"Problem", e.Problem}}
				if e.BuiltIn {
					list = append(list, fact{"Note", "Conduit brings this alias itself; e changes what it stands for."})
				}
				break
			}
			lim := "no limit"
			if e.Limit > 0 {
				lim = count(e.Limit) + " calls"
			}
			list = []fact{{"Type", e.Type}, {"Model", e.Model}, {"Address", e.Address}, {"API key", e.Key}, {"At a time", lim}, {"State", st}, {"Problem", e.Problem}, {"Note", e.Note}}
		}
	case viewServices:
		for _, s := range m.snap.Services {
			if s.Name == m.boxID {
				list = []fact{{"State", s.State}, {"Detail", s.Detail}}
			}
		}
	}
	g.dim()
	y, x, in := g.frame(96, 18, title, bold(cWhite), bgBox)
	g.facts(y, x, in, y+13, list)
}

func (m Model) turnBox(g *grid, t top.Turn) {
	st, c := stateText(t)
	n := len(t.Steps) + len(t.Stats.ToolsActive) + 18
	if t.Private {
		n = 13
	}
	h := min(g.h-3, n)
	y, x, in := g.frame(96, h, t.Name, bold(cWhite), bgBox)
	end := y + h - 4
	g.put(y-2, x+textWidth(cut(t.Name, 88))+2, " "+t.Kind+", "+clock(t.Seconds)+", "+st+" ", fg(c))
	ctx := ""
	if n := turnCtx(t); n > 0 {
		ctx = count(n) + " tokens"
		if t.ContextWindow > 0 {
			ctx += " of " + count(t.ContextWindow) + ", " + percent(float64(n), float64(t.ContextWindow))
		}
	}
	req := t.Request
	if t.Private {
		req = "hidden: another member's turn"
	}
	model := t.Stats.Model
	if t.Stats.Provider != "" {
		model = t.Stats.Provider + "/" + model
	}
	used := ""
	if s := t.Stats; s.Calls > 0 || t.Call != nil {
		used = fmt.Sprintf("%s in (%s from the cache), %s out, %s", count(s.PromptTokens+s.CachedTokens), count(s.CachedTokens), count(turnOut(t)), plural(s.Calls, "finished call", "finished calls"))
		if s.CostUSD > 0 {
			used += fmt.Sprintf(", $%.4f", s.CostUSD)
		}
	}
	y = g.facts(y, x, in, end, []fact{{"Request", req}, {"Model", model}, {"Context", ctx}, {"Tokens", used},
		{"Started", t.StartedAt.Local().Format("15:04:05")}, {"Session", t.Session}, {"Turn", t.ID}})
	var subs []string
	for _, k := range m.below(t.Session) {
		s, _ := stateText(k)
		subs = append(subs, k.Name+" ("+s+", "+clock(k.Seconds)+")")
	}
	y = g.facts(y, x, in, end, []fact{{"Sub-agents", strings.Join(subs, ", ")}})
	if t.Private || y+3 > end {
		return
	}
	y++
	g.put(y, x, "Step", bold(cMuted))
	r1, r2, r3 := x+in-22, x+in-11, x+in-1
	g.right(y, r1, "Tokens", bold(cMuted))
	g.right(y, r2, "Tok/s", bold(cMuted))
	g.right(y, r3, "Time", bold(cMuted))
	y++
	type line struct {
		text, tok, sp, time string
		k                   ink
	}
	var ls []line
	for _, s := range t.Steps {
		l := line{text: s.Name, time: secs(s.Seconds), k: fg(cMuted)}
		if s.Kind == "call" {
			l.tok, l.sp, l.k = orBlank(s.OutputTokens), speed(s.TokensPerSecond, false), fg(cText)
			if s.Phase != "" && !strings.HasPrefix(s.Phase, "depth") {
				l.text += ", " + s.Phase
			}
		} else {
			l.text = "  " + l.text
		}
		if s.Failed {
			l.text, l.k = l.text+", failed", fg(cCrit)
		}
		ls = append(ls, l)
	}
	if cl := t.Call; cl != nil {
		v, est := turnSpeed(t, true)
		ls = append(ls, line{t.Stats.Model + ", " + string(cl.Stage) + " now", orBlank(cl.OutputTokens), speed(v, est), secs(cl.Seconds), fg(cMain)})
	}
	for _, tl := range t.Stats.ToolsActive {
		ls = append(ls, line{"  " + tl.Name + ", running", "", "", secs(tl.Seconds), fg(cLabel)})
	}
	if len(ls) == 0 {
		g.put(y, x, "None.", fg(cMuted))
		return
	}
	if room := end - y + 1; len(ls) > room { // the latest are at the end
		ls = ls[len(ls)-room:]
	}
	for _, l := range ls {
		g.put(y, x, cut(l.text, in-34), l.k)
		g.right(y, r1, l.tok, fg(cText))
		g.right(y, r2, l.sp, fg(cMain))
		g.right(y, r3, l.time, fg(cText))
		y++
	}
}

func (m Model) stopBox(g *grid) {
	a := m.stop
	if m.box == boxNone {
		g.dim()
	}
	h := 8
	if a.queued > 0 {
		h++
	}
	y, x, in := g.frame(76, h, "Stop this turn?", bold(cWarn), bgBar)
	who := a.name + " stops now."
	yes := " y  Stop "
	if a.subs > 0 {
		who = a.name + " and " + plural(a.subs, "sub-agent", "sub-agents") + " stop now."
		yes = " y  Stop all "
	}
	g.put(y, x, cut(who, in), fg(cText))
	g.put(y+1, x, cut("The part of the reply already written is not saved.", in), fg(cText))
	if a.queued > 0 {
		g.put(y+2, x, cut(plural(a.queued, "message", "messages")+" waiting behind it will not run either.", in), fg(cText))
		y++
	}
	nx := g.put(y+3, x, yes, bold(cWhite).on(bgStop))
	g.put(y+3, nx+3, " n  Keep running ", bold(cWhite).on(bgSel))
}

var helpText = [][2]string{
	{"0 to 9, Tab", "choose a view"},
	{"↑ ↓ PgUp PgDn", "move; Home and End go to the ends"},
	{"Enter", "everything about the row"},
	{"/", "show only rows that hold a text; Esc clears it"},
	{"s", "sort by the next column; after the last, the list's own order"},
	{"S", "turn the sorting round; ▲ is low to high, ▼ high to low"},
	{"t", "sub-agents and child processes under their parent, or flat"},
	{"x", "stop a turn, after a question; its sub-agents stop with it; or a job's run"},
	{"e r m", "Jobs: change a job, its schedule, its model"},
	{"a", "Jobs: add a job, with help for its schedule"},
	{"Enter e", "Files, Skills: read the text, change it"},
	{"a d m u", "Skills: add, remove, share with members, stop sharing"},
	{"e a n d", "AI: change, add an alias, add a provider, remove"},
	{"o n d", "Jobs: pause or resume, run now, remove after a question"},
	{"n e v w r", "Failed: retry now, edit the job, seen, note, resolve or open again"},
	{"p", "hold the screen still"},
	{"q", "leave"},
	{"", ""},
	{"WRITE THINK", "the model writes its answer, or thinks"},
	{"READ 62%", "the model reads the prompt; the share comes from oMLX"},
	{"WAIT slot", "every slot of the provider is taken"},
	{"TOOL Bash", "a tool runs, no model call does"},
	{"BUSY", "between those"},
	{"~41.8", "worked out from the bytes received; the exact count comes at the end"},
}

func (m Model) help(g *grid) {
	g.dim()
	y, x, in := g.frame(92, len(helpText)+4, "Keys and words", bold(cWhite), bgBox)
	for i, h := range helpText {
		if y+i >= g.h-3 {
			break
		}
		g.put(y+i, x, h[0], bold(cLabel))
		g.put(y+i, x+16, cut(h[1], in-16), fg(cText))
	}
}
