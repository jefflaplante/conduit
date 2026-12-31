package topui

import (
	"fmt"
	"strings"
)

// wide is the full layout; less room gets the short header and fewer
// columns.
func (m Model) wide() bool { return m.w >= 110 && m.h >= 28 }

const minW, minH = 60, 14

func (m Model) draw() *grid {
	g := newGrid(m.w, m.h)
	if m.w < minW || m.h < minH {
		g.put(0, 0, fmt.Sprintf("conduit top needs %d by %d; this is %d by %d.", minW, minH, m.w, m.h), fg(cText))
		return g
	}
	m.titleBar(g)
	if !m.have {
		t, k := "Asking the gateway…", fg(cMuted)
		if m.err != nil {
			t, k = m.err.Error(), fg(cCrit)
		}
		g.put(2, 1, cut(t, m.w-2), k)
		m.keyBar(g)
		return g
	}
	y := 0
	if m.wide() {
		y = m.meters(g)
	} else {
		y = m.shortMeters(g)
	}
	m.tabs(g, y)
	m.body(g, y+1, m.h-2)
	m.noteLine(g)
	switch m.box {
	case boxDetail:
		m.detail(g)
	case boxHelp:
		m.help(g)
	}
	switch {
	case m.stop != nil:
		m.stopBox(g)
	case m.jobAsk != nil:
		m.jobAskBox(g)
	case m.form != nil:
		m.formBox(g)
	case m.noteForm != nil:
		m.noteBox(g)
	case m.file != nil:
		m.fileBox(g)
		if m.note != "" && m.now().Before(m.noteEnd) {
			m.noteLine(g) // not dimmed
		}
	case m.skillAsk != nil:
		m.yesNo(g, m.skillAsk.title, m.skillAsk.lines, m.skillAsk.yes)
	case m.fixAsk != nil:
		m.yesNo(g, m.fixAsk.fix.Label+"?", []string{m.fixAsk.fix.Ask}, "Do it")
	case m.aiAsk != nil:
		m.aiAskBox(g)
	case m.aiForm != nil:
		m.aiFormBox(g)
	}
	m.keyBar(g)
	return g
}

func (m Model) titleBar(g *grid) {
	g.fill(0, 0, g.w, bgBar)
	x := g.put(0, 1, "conduit top", bold(cMain))
	if m.have {
		gw := m.snap.Gateway
		up := "  up " + clock(float64(gw.UptimeSeconds))
		if m.wide() {
			x = g.seq(0, x, part{"  gateway", fg(cText)}, part{"  " + gw.Version, fg(cMuted)}, part{up, fg(cMuted)})
		} else {
			x = g.put(0, x, "  gateway"+up, fg(cMuted))
		}
		if gw.Draining {
			g.put(0, x, "  stopping", bold(cWarn))
		}
	}
	state, k := "live", bold(cOK)
	switch {
	case m.err != nil && m.have:
		state, k = "no answer for "+secs(max(m.now().Sub(m.at).Seconds(), 0.1)), bold(cCrit)
	case m.err != nil:
		state, k = "no gateway", bold(cCrit)
	case m.paused:
		state, k = "paused", bold(cWarn)
	case !m.have:
		state, k = "…", fg(cMuted)
	}
	lead := ""
	if m.have {
		lead = m.snap.Time.Local().Format("15:04:05") + "  "
	}
	if m.wide() {
		lead += "every " + m.o.Interval.String() + "  "
	}
	g.right(0, g.w-2, state, k)
	g.right(0, g.w-2-textWidth(state), lead, fg(cMuted))
}

// hostSegs splits a meter into the gateway's own part and the rest.
func hostSegs(own, all, whole float64) []seg {
	if whole <= 0 {
		return nil
	}
	return []seg{{own / whole, cOK}, {max(all-own, 0) / whole, cMuted}}
}

func (m Model) hostMeters() (cpu, mem, disk []seg, cpuT, memT, diskT string) {
	h, p := m.snap.Host, m.snap.Process
	if !h.Supported {
		return nil, nil, nil, "Linux only", "Linux only", "Linux only"
	}
	own := (p.CPUPercent + p.ChildCPUPercent) / float64(max(h.CPUs, 1))
	cpu = hostSegs(own, h.CPUPercent, 100)
	cpuT = fmt.Sprintf("%.1f%%", h.CPUPercent)
	mem = hostSegs(float64(p.RSSBytes+p.ChildRSSBytes), float64(h.MemUsedBytes), float64(h.MemTotalBytes))
	memT = size(h.MemUsedBytes) + "/" + size(h.MemTotalBytes)
	if h.DiskTotalBytes > 0 {
		c := cMuted
		if float64(h.DiskUsedBytes) > 0.9*float64(h.DiskTotalBytes) {
			c = cWarn
		}
		disk = []seg{{float64(h.DiskUsedBytes) / float64(h.DiskTotalBytes), c}}
		diskT = size(h.DiskUsedBytes) + "/" + size(h.DiskTotalBytes)
	}
	return
}

func (m Model) llmMeters(g *grid, y, x, w int) {
	l := m.snap.LLM
	now := speed(l.TokensPerSecond, l.Estimated)
	if now == "" {
		now = "0"
	}
	text := now
	if w > 40 && l.Peak > 0 {
		text += "  peak " + speed(l.Peak, false)
	}
	frac := 0.0
	if l.Peak > 0 {
		frac = l.TokensPerSecond / l.Peak
	}
	g.meter(y, x, "Tok/s", []seg{{frac, cMain}}, text, w)

	text, frac = "none in use", 0
	c := cMain
	if l.SlotLimit > 0 {
		text = fmt.Sprintf("%d/%d", l.SlotsUsed, l.SlotLimit)
		frac = float64(l.SlotsUsed) / float64(l.SlotLimit)
	} else if l.Active > 0 {
		text = plural(l.Active, "call", "calls") + ", no limit"
	}
	if l.Waiting > 0 {
		text += fmt.Sprintf("  %d waiting", l.Waiting)
		c = cWarn
	}
	g.meter(y+1, x, "Slots", []seg{{frac, c}}, text, w)

	var used, most uint64
	for _, s := range m.snap.Servers {
		used, most = used+s.MemoryUsedBytes, most+s.MemoryMaxBytes
	}
	if most > 0 {
		g.meter(y+2, x, "Model", []seg{{float64(used) / float64(most), cRead}}, size(used)+"/"+size(most), w)
		return
	}
	g.put(y+2, x, "Reply", fg(cLabel))
	t := "no reply in the last hour"
	if l.ReplySpeed > 0 {
		t = speed(l.ReplySpeed, false) + " tok/s on average, 1h"
	}
	g.put(y+2, x+6, cut(t, w), fg(cText))
}

// meters draws the wide header and returns the line for the tabs.
func (m Model) meters(g *grid) int {
	s := m.snap
	w := (g.w-4)/2 - 7
	x2 := g.w/2 + 2
	cpu, mem, disk, cpuT, memT, diskT := m.hostMeters()
	if s.Host.Supported {
		cpuT += " of " + plural(s.Host.CPUs, "core", "cores")
	}
	g.meter(2, 1, "CPU", cpu, cpuT, w)
	g.meter(3, 1, "Mem", mem, memT, w)
	g.meter(4, 1, "Disk", disk, diskT, w)
	own := []part{{"Conduit ", fg(cOK)}}
	if p := s.Process; p.RSSBytes > 0 {
		own = append(own, part{size(p.RSSBytes), bold(cText)}, part{" resident", fg(cMuted)})
		if p.Children > 0 {
			own = append(own, part{", ", fg(cMuted)}, part{"+" + size(p.ChildRSSBytes), bold(cText)}, part{" in " + plural(p.Children, "child process", "child processes"), fg(cMuted)})
		}
	} else {
		own = append(own, part{size(p.HeapBytes), bold(cText)}, part{" of Go heap", fg(cMuted)})
	}
	g.seq(5, 1, own...)
	load := "unknown"
	if s.Host.Supported {
		load = fmt.Sprintf("%.2f %.2f %.2f", s.Host.Load1, s.Host.Load5, s.Host.Load15)
	}
	g.seq(6, 1, part{"Load    ", fg(cLabel)}, part{load, bold(cText)}, part{"   Clients ", fg(cLabel)}, part{count(s.Gateway.Clients), bold(cText)})

	m.llmMeters(g, 2, x2, w)
	l := s.LLM
	first := []part{{"First token ", fg(cLabel)}}
	if l.FirstP50 > 0 {
		first = append(first, part{secs(l.FirstP50), bold(cText)}, part{" p50  ", fg(cMuted)}, part{secs(l.FirstP95), bold(cText)}, part{" p95", fg(cMuted)})
	} else {
		first = append(first, part{"not measured yet", fg(cMuted)})
	}
	g.seq(5, x2, first...)
	cache := part{"none", bold(cText)}
	if v, ok := l.CacheShare(); ok {
		cache = part{fmt.Sprintf("%.0f%%", 100*v), bold(cText)}
	}
	bad := bold(cText)
	if l.Errors > 0 {
		bad = bold(cWarn)
	}
	g.seq(6, x2, part{"Cache       ", fg(cLabel)}, cache, part{" of input, 1h   ", fg(cMuted)}, part{"Errors ", fg(cLabel)}, part{count(l.Errors), bad}, part{" of " + count(l.Calls) + " calls, 1h", fg(cMuted)})
	if m.view != viewTurns {
		return 8
	}
	g.put(8, 1, "Output", fg(cLabel))
	g.put(9, 1, "tok/s", fg(cLabel))
	vals := tail(s.History.Tokens.Live, g.w-30)
	g.chart(8, 9, 2, vals, peak(vals, 10), cMain)
	x := 9 + len(vals) + 2
	g.put(8, x, fmt.Sprintf("last %d s", len(vals)), fg(cMuted))
	now := speed(l.TokensPerSecond, l.Estimated)
	if now == "" {
		now = "0"
	}
	g.put(9, x, "now "+now, bold(cText))
	return 11
}

// shortMeters draws the header of a small terminal.
func (m Model) shortMeters(g *grid) int {
	w := g.w/2 - 8
	x2 := g.w/2 + 1
	cpu, mem, _, cpuT, memT, _ := m.hostMeters()
	g.meter(1, 1, "CPU", cpu, cpuT, w)
	g.meter(2, 1, "Mem", mem, memT, w)
	p, h := m.snap.Process, m.snap.Host
	own := size(p.RSSBytes)
	if p.RSSBytes == 0 {
		own = size(p.HeapBytes) + " heap"
	}
	if p.Children > 0 {
		own += "+" + size(p.ChildRSSBytes)
	}
	var segs []seg
	if h.MemTotalBytes > 0 {
		segs = []seg{{float64(p.RSSBytes) / float64(h.MemTotalBytes), cOK}, {float64(p.ChildRSSBytes) / float64(h.MemTotalBytes), cLabel}}
	}
	g.meter(3, 1, "Self", segs, own, w)
	m.llmMeters(g, 1, x2, w)
	if m.h < 22 {
		return 4
	}
	vals := tail(m.snap.History.Tokens.Live, g.w-2)
	g.chart(4, 1, 2, vals, peak(vals, 10), cMain)
	return 7
}

// tail is the last n values.
func tail(v []float64, n int) []float64 { return v[max(len(v)-max(n, 0), 0):] }

// peak is the largest value, at least low.
func peak(v []float64, low float64) float64 {
	for _, x := range v {
		low = max(low, x)
	}
	return low
}

func (m Model) tabs(g *grid, y int) {
	s := m.snap
	procs := "Processes"
	if !m.wide() {
		procs = "Procs"
	}
	names := [viewCount]string{"Turns", procs, "Models", "Plugins", "Services", "Jobs", "Files", "AI", "Failed", "Skills"}
	if g.w < 86 {
		names[viewServices] = "Svcs"
	}
	counts := [viewCount]string{count(len(s.Turns)), count(len(s.Procs)), count(len(s.Models)), count(len(s.Plugins)), "", count(len(s.Jobs)), "", "", "", ""}
	if n := s.OpenFailures(); n > 0 {
		counts[viewFailed] = count(n)
	}
	// What does not fit goes: first the counts, then the names of the
	// views that are not open.
	texts := [viewCount]string{}
	for level := range 3 {
		used := 1
		for i, n := range names {
			t := fmt.Sprintf(" %d %s ", (i+1)%10, n)
			if level == 0 && counts[i] != "" {
				t += counts[i] + " "
			} else if level == 2 && i != m.view {
				t = fmt.Sprintf(" %d ", (i+1)%10)
			}
			texts[i] = t
			used += textWidth(t) + 1
		}
		if used <= g.w+1 {
			break
		}
	}
	x := 1
	for i, text := range texts {
		k := fg(cMuted)
		switch {
		case i == m.view:
			k = bold(cWhite).on(bgSel)
		case i == viewServices && m.trouble(), i == viewPlugins && m.pluginTrouble(), i == viewJobs && m.jobTrouble(), i == viewAI && m.aiTrouble(), i == viewFailed && s.OpenFailures() > 0, i == viewSkills && m.skillTrouble():
			k = fg(cWarn)
		}
		x = g.put(y, x, text, k) + 1
	}
	if x > g.w-32 && (m.typing || m.filter != "") { // over the last tabs
		x = g.w - 32
		for i := x; i < g.w; i++ {
			g.cells[y*g.w+i] = cell{' ', fg(cText)}
		}
	}
	switch {
	case m.typing:
		g.put(y, x+1, cut("Filter: "+m.filter+"█", g.w-x-2), bold(cText))
	case m.filter != "":
		g.put(y, x+1, cut("Filter: "+m.filter+"  Esc clears", g.w-x-2), fg(cWarn))
	}
}

// trouble reports a service that is not well.
func (m Model) trouble() bool {
	for _, s := range m.snap.Services {
		if s.State == "warn" || s.State == "crit" {
			return true
		}
	}
	return false
}

// pluginTrouble reports a plugin that does not do what it should.
func (m Model) pluginTrouble() bool {
	for _, p := range m.snap.Plugins {
		if p.State == "warn" || p.State == "error" {
			return true
		}
	}
	return false
}

// noteLine shows an answer to a key, or what the view means.
func (m Model) noteLine(g *grid) {
	y := g.h - 2
	if m.note != "" && m.now().Before(m.noteEnd) {
		k := bold(cOK)
		if m.noteBad {
			k = bold(cWarn)
		}
		g.fill(y, 0, g.w, 0)
		g.put(y, 1, cut(m.note, g.w-2)+strings.Repeat(" ", g.w), k)
		return
	}
	if !m.wide() {
		return
	}
	g.put(y, 1, cut(hints[m.view], g.w-2), fg(cMuted))
}

var hints = [viewCount]string{
	viewTurns:    "TOK/S is one request's speed now, ~ when worked out from bytes received; on finished rows, the average.",
	viewProcs:    "Only the gateway and what it started. x stops the turn that a process belongs to.",
	viewModels:   "NOW adds up the running requests, AVG 1H is one request's speed. LOADED shows memory and the time until it is freed.",
	viewPlugins:  "RUNS counts the plugin's program starts since the gateway started. Enter says what is wrong and what can be done.",
	viewServices: "The gateway's own checks, read every five seconds. Enter says what is wrong and what can be done; f does the first.",
	viewFailed:   "One row for each error of a job. A run that succeeds resolves it; the same error later opens it again.",
	viewFiles:    "What the agent's prompt is built from. TOKENS is a rough figure: a quarter of the bytes.",
	viewAI:       "RESTART waits for the gateway's next start. LIMIT is how many calls may run at once. Keys show as references.",
	viewSkills:   "SHARED is what household members can read. OLDER: they have the text from before the last change; m gives them this one.",
	viewJobs:     "Only a model turn uses a model; the system's crontab starts a cron script. FAIL counts failed runs in a row.",
}

func (m Model) keyBar(g *grid) {
	keys := [][2]string{{"0-9", "View"}, {"/", "Filter"}, {"s S", "Sort"}, {"t", "Tree"}, {"Enter", "Details"}, {"x", "Stop turn"}, {"p", "Hold"}, {"?", "Help"}, {"q", "Quit"}}
	if !m.wide() {
		keys = [][2]string{{"0-9", "View"}, {"s S", "Sort"}, {"Enter", "Details"}, {"x", "Stop"}, {"?", "Help"}, {"q", "Quit"}}
	}
	if m.view == viewJobs {
		keys = jobKeys(m.wide(), m.box == boxDetail)
	}
	switch m.view {
	case viewFailed:
		keys = failureKeys(m.wide(), m.box == boxDetail)
	case viewFiles:
		keys = [][2]string{{"Enter", "Read"}, {"e", "Edit"}, {"/", "Filter"}, {"s S", "Sort"}, {"0-9", "View"}, {"?", "Help"}, {"q", "Quit"}}
	case viewSkills:
		keys = skillKeys(m.wide())
	case viewServices, viewPlugins:
		keys = m.healthKeys()
	case viewAI:
		keys = [][2]string{{"Enter", "Details"}, {"e", "Edit"}, {"a", "Add alias"}, {"n", "New provider"}, {"d", "Remove"}, {"s S", "Sort"}, {"?", "Help"}, {"q", "Quit"}}
		if m.box == boxDetail {
			keys = [][2]string{{"Esc", "Back"}, {"e", "Edit"}, {"d", "Remove"}}
		}
	}
	switch {
	case m.noteForm != nil:
		keys = [][2]string{{"Enter", "Save"}, {"Esc", "Cancel"}}
	case m.file != nil && m.file.editing:
		keys = [][2]string{{"Ctrl+S", "Save"}, {"Esc", "Leave"}, {"Ctrl+Z", "Undo"}, {"Ctrl+K", "Cut line's end"}}
	case m.file != nil:
		keys = [][2]string{{"e", "Edit"}, {"↑ ↓ PgUp PgDn", "Move"}, {"Esc", "Back"}}
	case m.skillAsk != nil:
		keys = [][2]string{{"y", m.skillAsk.yes}, {"n", "Leave it"}}
	case m.fixAsk != nil:
		keys = [][2]string{{"y", "Do it"}, {"n", "Leave it"}}
	case m.aiAsk != nil:
		keys = [][2]string{{"y", "Remove"}, {"n", "Leave it"}}
	case m.aiForm != nil:
		keys = [][2]string{{"Ctrl+S", "Save"}, {"Tab", "Next field"}, {"Esc", "Cancel"}}
		if f := m.aiForm; !f.loading && len(f.e.Fields[f.at].Choices) > 0 {
			k := "Ctrl+N"
			if f.e.Fields[f.at].Only {
				k = "← →"
			}
			keys = append(keys, [2]string{k, "Choose"})
		}
	case m.form != nil:
		keys = [][2]string{{"Ctrl+S", "Save"}, {"Tab", "Next field"}, {"Esc", "Cancel"}}
		switch m.form.field() {
		case fieldType, fieldModel, fieldTarget:
			keys = append(keys, [2]string{"← →", "Choose"})
		case fieldSchedule:
			keys = append(keys, [2]string{"Ctrl+N", "Next example"}, [2]string{"Ctrl+T", "Cron or words"})
		}
	case m.jobAsk != nil:
		keys = [][2]string{{"y", m.jobAsk.yes()}, {"n", "Leave it"}}
	case m.stop != nil:
		keys = [][2]string{{"y", "Stop"}, {"n", "Keep running"}}
	case m.typing:
		keys = [][2]string{{"Enter", "Keep filter"}, {"Esc", "Clear"}}
	case m.box == boxDetail && m.view == viewTurns:
		keys = [][2]string{{"x", "Stop turn"}, {"Esc", "Back"}}
	case m.box != boxNone && (m.box == boxHelp || m.view != viewJobs && m.view != viewAI && m.view != viewFailed && m.view != viewServices && m.view != viewPlugins):
		keys = [][2]string{{"Esc", "Back"}}
	}
	y := g.h - 1
	for x := range g.w {
		g.cells[y*g.w+x] = cell{' ', fg(cText).on(bgBar)}
	}
	x := 0
	for _, k := range keys {
		x = g.put(y, x, " "+k[0]+" ", bold(cWhite).on(bgSel))
		x = g.put(y, x, " "+k[1]+" ", fg(cText))
	}
}
