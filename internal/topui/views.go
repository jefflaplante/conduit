package topui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"conduit/internal/activity"
	"conduit/internal/top"
)

// body draws the current view into the lines y to end (not included).
func (m Model) body(g *grid, y, end int) {
	rows := m.rows()
	h := end - y
	switch m.view {
	case viewProcs:
		use := h
		if h >= 18 && m.wide() {
			use = min(max(len(rows)+1, 4), h-13)
			m.inside(g, y+use+1, end)
		}
		h = use
	case viewModels:
		use := h
		if h >= 12 && m.wide() {
			use = min(max(len(rows)+1, 3), h/3)
			m.servers(g, y+use+1, end)
		}
		h = use
	case viewFiles, viewAI, viewSkills:
		if t, bad := m.extraState(); t != "" {
			k := fg(cMuted)
			if bad {
				k = fg(cCrit)
			}
			g.put(y, 1, cut(t, g.w-2), k)
			return
		}
	}
	cols, pick := m.cols()
	for i := range rows {
		var cells []part
		for _, c := range pick {
			if c < len(rows[i].cells) {
				cells = append(cells, rows[i].cells[c])
			}
		}
		rows[i].cells = cells
	}
	m.list(g, y, h, cols, rows)
}

// ---- Turns ----

var turnCols = []col{
	{title: "SESSION", w: 17, flex: 1}, {title: "KIND", w: 4}, {title: "MODEL", w: 14, flex: 1}, {title: "STATE", w: 11},
	{title: "TOK/S", w: 6, right: true}, {title: "IN", w: 5, right: true}, {title: "OUT", w: 5, right: true}, {title: "CTX", w: 4, right: true},
	{title: "TIME", w: 7, right: true}, {title: "REQUEST", w: 25, flex: 5},
}

var turnColsShort = []col{
	{title: "SESSION", w: 15, flex: 1}, {title: "STATE", w: 11}, {title: "TOK/S", w: 6, right: true}, {title: "CTX", w: 4, right: true},
	{title: "TIME", w: 7, right: true}, {title: "REQUEST", w: 6, flex: 2},
}

// stateText is a turn's state in the list, with its colour.
func stateText(t top.Turn) (string, uint8) {
	switch t.State {
	case top.StateWriting:
		if t.Call != nil && t.Call.Thinking {
			return "THINK", cMain
		}
		return "WRITE", cMain
	case top.StateReading:
		if c := t.Call; c != nil && c.PromptTotal > 0 {
			return fmt.Sprintf("READ %.0f%%", 100*float64(c.PromptDone)/float64(c.PromptTotal)), cRead
		}
		return "READ", cRead
	case top.StateWaiting:
		return "WAIT slot", cWarn
	case top.StateTool:
		return "TOOL " + t.Tool, cLabel
	case top.StateQueued:
		return "queued", cMuted
	case top.StateFailed:
		return "failed", cCrit
	case top.StateStopped:
		return "stopped", cWarn
	case top.StateDone:
		return "done", cMuted
	}
	return "BUSY", cText
}

// turnSpeed is the running call's speed, or the whole turn's.
func turnSpeed(t top.Turn, live bool) (float64, bool) {
	if live {
		if t.Call == nil || t.State != top.StateWriting {
			return 0, false
		}
		return t.Call.TokensPerSecond, !t.Call.Measured
	}
	return t.Stats.TokensPerSecond, false
}

func turnOut(t top.Turn) int {
	n := t.Stats.OutputTokens
	if t.Call != nil {
		n += t.Call.OutputTokens
	}
	return n
}

func turnCtx(t top.Turn) int {
	if t.Call != nil && t.Call.PromptTotal > t.ContextTokens {
		return t.Call.PromptTotal
	}
	return t.ContextTokens
}

func share(a, whole float64) float64 {
	if whole <= 0 {
		return 0
	}
	return a / whole
}

func turnRow(t top.Turn, live bool) row {
	st, c := stateText(t)
	v, est := turnSpeed(t, live)
	name, req := part{t.Name, fg(cText)}, part{t.Request, fg(cText)}
	if t.Private {
		name.k, req = fg(cMuted), part{"hidden: another member's turn", fg(cMuted)}
	}
	sk := bold(c)
	if !live {
		sk = fg(c)
	}
	ctx := turnCtx(t)
	return row{
		id: t.ID, dim: !live, turn: t.ID,
		find: strings.Join([]string{t.Name, t.Kind, t.Stats.Model, st, req.s}, " "),
		cells: []part{
			name, {t.Kind, fg(cMuted)}, {t.Stats.Model, fg(cText)}, {st, sk}, {speed(v, est), bold(cWhite)},
			{orBlank(t.Stats.PromptTokens + t.Stats.CachedTokens), fg(cText)}, {orBlank(turnOut(t)), fg(cText)},
			{percent(float64(ctx), float64(t.ContextWindow)), fg(cText)}, {clock(t.Seconds), fg(cText)}, req,
		},
		sort: map[string]float64{"TOK/S": v, "IN": float64(t.Stats.PromptTokens + t.Stats.CachedTokens), "OUT": float64(turnOut(t)), "CTX": share(float64(ctx), float64(t.ContextWindow)), "TIME": t.Seconds},
	}
}

func (m Model) turnRows() []row {
	var out []row
	live := m.snap.Turns
	if m.flat {
		for _, t := range live {
			out = append(out, turnRow(t, true))
		}
	} else {
		here := map[string]bool{}
		for _, t := range live {
			here[t.Session] = true
		}
		kids := map[string][]top.Turn{}
		var roots []top.Turn
		for _, t := range live {
			if t.Parent != "" && t.Parent != t.Session && here[t.Parent] {
				kids[t.Parent] = append(kids[t.Parent], t)
			} else {
				roots = append(roots, t)
			}
		}
		done := map[string]bool{}
		var add func(t top.Turn, depth int, last bool)
		add = func(t top.Turn, depth int, last bool) {
			r := turnRow(t, true)
			r.indent, r.last = depth, last
			out = append(out, r)
			if done[t.Session] || depth > 8 {
				return // the children stand under the session's first turn
			}
			done[t.Session] = true
			for i, k := range kids[t.Session] {
				add(k, depth+1, i == len(kids[t.Session])-1)
			}
		}
		for _, t := range roots {
			add(t, 0, true)
		}
	}
	if len(m.snap.Finished) > 0 {
		out = append(out, row{divider: "Finished"})
		for _, t := range m.snap.Finished {
			out = append(out, turnRow(t, false))
		}
	}
	return out
}

// ---- Processes ----

var procCols = []col{
	{title: "PID", w: 7, right: true}, {title: "OWNER", w: 14, flex: 2}, {title: "CPU%", w: 5, right: true}, {title: "RSS", w: 5, right: true},
	{title: "THR", w: 3, right: true}, {title: "FDS", w: 4, right: true}, {title: "TIME", w: 7, right: true}, {title: "COMMAND", w: 12, flex: 5},
}

func (m Model) procRows() []row {
	out := make([]row, 0, len(m.snap.Procs))
	ps := m.snap.Procs
	for i, p := range ps {
		owner := p.Owner
		if p.SessionTag != "" {
			owner += ", " + p.SessionTag
		}
		last := true
		for _, q := range ps[i+1:] {
			if q.Depth < p.Depth {
				break
			}
			if q.Depth == p.Depth {
				last = false
				break
			}
		}
		r := row{
			id: fmt.Sprint(p.PID), indent: p.Depth, last: last, turn: p.TurnID, find: owner + " " + p.Command,
			cells: []part{
				{fmt.Sprint(p.PID), fg(cText)}, {owner, fg(cRead)}, {fmt.Sprintf("%.1f", p.CPUPercent), fg(cText)}, {size(p.RSSBytes), fg(cText)},
				{fmt.Sprint(p.Threads), fg(cText)}, {fmt.Sprint(p.OpenFiles), fg(cText)}, {clock(p.Seconds), fg(cText)}, {p.Command, fg(cText)},
			},
			sort: map[string]float64{"PID": float64(p.PID), "CPU%": p.CPUPercent, "RSS": float64(p.RSSBytes), "THR": float64(p.Threads), "FDS": float64(p.OpenFiles), "TIME": p.Seconds},
		}
		if m.flat {
			r.indent = 0
		}
		out = append(out, r)
	}
	return out
}

// inside is what no process list shows: the heap, the databases, and the
// memory over the day.
func (m Model) inside(g *grid, y, end int) {
	x := g.put(y, 1, "Inside the gateway", bold(cMuted))
	g.rule(y, x+1)
	y++
	s, p := m.snap, m.snap.Process
	pair := func(y, x int, name, v string) {
		g.put(y, x, name, fg(cLabel))
		g.put(y, x+14, cut(v, g.w/2-16), fg(cText))
	}
	gc := "none yet"
	if p.GCPerMinute > 0 || p.GCPauseSeconds > 0 {
		gc = fmt.Sprintf("%.1f ms p95 pause, %.0f runs a minute", 1000*p.GCPauseSeconds, p.GCPerMinute)
	}
	left := [][2]string{
		{"Go heap", size(p.HeapBytes) + " live, " + size(p.HeapSysBytes) + " held from the system"},
		{"Goroutines", count(p.Goroutines)},
		{"GC", gc},
	}
	for i, d := range s.Databases {
		if i == 3 {
			break
		}
		left = append(left, [2]string{d.Name, size(uint64(max(d.Bytes, 0))) + ", WAL " + size(uint64(max(d.WALBytes, 0)))})
	}
	run, wait := 0, 0
	for _, t := range s.Turns {
		if t.State == top.StateQueued || t.State == top.StateWaiting {
			wait++
		} else {
			run++
		}
	}
	files := count(p.OpenFiles)
	if p.OpenFilesAllowed > 0 {
		files += " of " + count(p.OpenFilesAllowed) + " allowed"
	}
	right := [][2]string{
		{"Turns", fmt.Sprintf("%d running, %d waiting", run, wait)},
		{"App clients", count(s.Gateway.Clients) + " connected"},
		{"Threads", count(p.Threads)},
		{"Open files", files},
	}
	for _, sv := range s.Services {
		if sv.Name == "scheduler" {
			right = append(right, [2]string{"Scheduler", sv.Detail})
		}
	}
	for i := range max(len(left), len(right)) {
		if i < len(left) {
			pair(y+i, 1, left[i][0], left[i][1])
		}
		if i < len(right) {
			pair(y+i, g.w/2+2, right[i][0], right[i][1])
		}
	}
	y += max(len(left), len(right)) + 1
	if end-y < 3 {
		return
	}
	x = g.put(y, 1, "Resident memory, 24 h", bold(cMuted))
	g.rule(y, x+1)
	vals := tail(s.History.Memory.Day, g.w-20)
	g.chart(y+1, 1, 2, vals, 1.15*peak(vals, 1), cOK)
	x = 1 + len(vals) + 2
	g.put(y+1, x, "high "+size(p.PeakRSSBytes), fg(cMuted))
	g.put(y+2, x, "now  "+size(p.RSSBytes), bold(cText))
}

// ---- Models ----

var modelCols = []col{
	{title: "MODEL", w: 15, flex: 2}, {title: "SERVER", w: 8, flex: 1}, {title: "NOW", w: 6, right: true}, {title: "AVG 1H", w: 6, right: true},
	{title: "PREFILL", w: 7, right: true}, {title: "TTFT", w: 5, right: true}, {title: "SLOTS", w: 5, right: true}, {title: "CALLS", w: 5, right: true},
	{title: "IN 1H", w: 5, right: true}, {title: "OUT 1H", w: 6, right: true}, {title: "CACHE", w: 5, right: true}, {title: "ERR", w: 3, right: true},
	{title: "LOADED", w: 10, flex: 1},
}

func (m Model) modelRows() []row {
	out := make([]row, 0, len(m.snap.Models))
	for _, s := range m.snap.Models {
		slots := ""
		for _, sl := range m.snap.Slots {
			if sl.Provider == s.Provider && (sl.Model == s.Model || sl.Model == "") && sl.Limit > 0 {
				slots = fmt.Sprintf("%d/%d", sl.Used, sl.Limit)
				if sl.Model != "" {
					break
				}
			}
		}
		ek := fg(cMuted)
		if s.Errors > 0 {
			ek = fg(cCrit)
		}
		in := s.PromptTokens + s.CachedTokens
		out = append(out, row{
			id: s.Provider + "/" + s.Model, find: s.Provider + " " + s.Model,
			cells: []part{
				{s.Model, fg(cText)}, {s.Provider, fg(cText)}, {speed(s.LiveTokensPerSecond, false), bold(cWhite)}, {speed(s.TokensPerSecond, false), fg(cText)},
				{speed(s.PromptTokensPerSecond, false), fg(cText)}, {secs(s.FirstTokenP50), fg(cText)}, {slots, fg(cText)}, {count(s.Calls), fg(cText)},
				{orBlank(in), fg(cText)}, {orBlank(s.OutputTokens), fg(cText)}, {percent(float64(s.CachedTokens), float64(in)), fg(cText)}, {count(s.Errors), ek},
				{m.loaded(s), fg(cMuted)},
			},
			sort: map[string]float64{"NOW": s.LiveTokensPerSecond, "AVG 1H": s.TokensPerSecond, "PREFILL": s.PromptTokensPerSecond, "TTFT": s.FirstTokenP50,
				"CALLS": float64(s.Calls), "IN 1H": float64(in), "OUT 1H": float64(s.OutputTokens), "CACHE": share(float64(s.CachedTokens), float64(in)), "ERR": float64(s.Errors)},
		})
	}
	return out
}

// loaded says where the model's memory is.
func (m Model) loaded(s activity.ModelStats) string {
	for _, sv := range m.snap.Servers {
		if sv.Name != s.Provider {
			continue
		}
		for _, lm := range sv.Models {
			if lm.ID != s.Model {
				continue
			}
			t := size(lm.SizeBytes)
			if lm.Loading {
				t += ", loading"
			} else if lm.UnloadSeconds > 0 && !lm.Pinned {
				t += ", " + clock(lm.UnloadSeconds)
			}
			return t
		}
		if len(sv.Models) > 0 {
			return "not loaded"
		}
		return ""
	}
	return ""
}

var reqCols = []col{
	{title: "REQUEST", w: 10}, {title: "SESSION", w: 14, flex: 1}, {title: "STAGE", w: 7}, {title: "PROGRESS", w: 30},
	{title: "TOKENS", w: 16, right: true}, {title: "TOK/S", w: 7, right: true}, {title: "ELAPSED", w: 7, right: true},
}

// servers lists each model server's own view of its requests, and the
// hour's output.
func (m Model) servers(g *grid, y, end int) {
	chartH := 0
	if end-y >= 14 {
		chartH = 8
	}
	for _, sv := range m.snap.Servers {
		if y+2 > end-chartH {
			break
		}
		x := g.put(y, 1, sv.Name, bold(cMuted))
		about := sv.Kind
		if sv.Version != "" {
			about += " " + sv.Version
		}
		if sv.Pressure != "" && sv.Pressure != "ok" && sv.Pressure != "normal" {
			about += ", memory pressure " + sv.Pressure
		}
		x = g.put(y, x+1, about, fg(cMuted))
		g.rule(y, x+1)
		y++
		switch {
		case sv.Error != "":
			g.put(y, 1, sv.Error+". Asked again every 30 s.", fg(cWarn))
			y += 2
			continue
		case sv.Limited:
			g.put(y, 1, cut(fmt.Sprintf("%d active, %d waiting. Single requests are listed only with the server's main key.", sv.Active, sv.Waiting), g.w-2), fg(cText))
			y += 2
			continue
		case len(sv.Requests) == 0:
			g.put(y, 1, "No request running.", fg(cMuted))
			y += 2
			continue
		}
		xs, ws := place(reqCols, g.w)
		g.fill(y, 0, g.w, bgHead)
		for i, c := range reqCols {
			if c.right {
				g.right(y, xs[i]+ws[i]-1, c.title, bold(250))
			} else {
				g.put(y, xs[i], c.title, bold(250))
			}
		}
		y++
		for i, r := range sv.Requests {
			if y >= end-chartH-1 {
				g.put(y, 1, plural(len(sv.Requests)-i, "more request", "more requests"), fg(cMuted))
				y++
				break
			}
			g.request(y, xs, ws, r)
			y++
		}
		y++
	}
	if end-y >= 7 {
		m.hourChart(g, y, min(end-y-2, 7))
	}
}

func (g *grid) request(y int, xs, ws []int, r top.ServerRequest) {
	name, nk := r.Name, fg(cText)
	switch {
	case r.Private:
		nk = fg(cMuted)
	case name == "" && r.Session == "":
		name, nk = "not Conduit's", fg(cMuted)
	case name == "":
		name = r.Session
	}
	stage, c := "write", cMain
	switch r.Stage {
	case top.StateReading:
		stage, c = "read", cRead
	case top.StateWaiting:
		stage, c = "wait", cWarn
	}
	id := r.ID
	if len(id) > ws[0] {
		id = id[:ws[0]] // hexadecimal ids: the start tells them apart
	}
	g.put(y, xs[0], id, fg(cMuted))
	g.put(y, xs[1], cut(name, ws[1]), nk)
	g.put(y, xs[2], stage, bold(c))
	tokens := count(r.Done)
	if r.Total > 0 {
		n := ws[3] - 2
		g.put(y, xs[3], "[", fg(c))
		g.put(y, xs[3]+1, strings.Repeat("|", min(max(int(float64(n)*float64(r.Done)/float64(r.Total)+0.5), 0), n)), fg(c))
		g.put(y, xs[3]+n+1, "]", fg(c))
		if r.Stage != top.StateWriting {
			tokens += " of " + count(r.Total)
		}
	}
	g.right(y, xs[4]+ws[4]-1, tokens, fg(cText))
	g.right(y, xs[5]+ws[5]-1, speed(r.Speed, false), bold(cWhite))
	g.right(y, xs[6]+ws[6]-1, clock(r.Seconds), fg(cText))
}

func (m Model) hourChart(g *grid, y, rows int) {
	x := g.put(y, 1, "Output tok/s, last hour, all models", bold(cMuted))
	g.rule(y, x+1)
	h := rows - 1
	vals := tail(m.snap.History.Tokens.Hour, g.w-9)
	if len(vals) < 12 {
		g.put(y+1, 1, "Nothing recorded yet.", fg(cMuted))
		return
	}
	top1 := peak(vals, 10)
	g.chart(y+1, 7, h, vals, top1, cMain)
	g.right(y+1, 5, speed(top1, false), fg(cMuted))
	g.right(y+h, 5, "0", fg(cMuted))
	from := m.snap.Time.Local().Add(-time.Duration(len(vals)) * top.HourStep)
	g.put(y+h+1, 7, from.Format("15:04"), fg(cMuted))
	g.right(y+h+1, 6+len(vals), m.snap.Time.Local().Format("15:04"), fg(cMuted))
}

// ---- Plugins and services ----

var pluginCols = []col{
	{title: "PLUGIN", w: 12, flex: 1}, {title: "VERSION", w: 9}, {title: "STATE", w: 8}, {title: "TOOLS", w: 5, right: true}, {title: "TILES", w: 5, right: true},
	{title: "TIMER", w: 5, right: true}, {title: "RUNS", w: 5, right: true}, {title: "ERR", w: 3, right: true}, {title: "LAST", w: 5, right: true}, {title: "P95", w: 5, right: true},
	{title: "DETAIL", w: 5, flex: 3},
}

func stateInk(s string) ink {
	switch s {
	case "ok":
		return bold(cOK)
	case "warn":
		return bold(cWarn)
	case "crit", "error":
		return bold(cCrit)
	}
	return fg(cMuted)
}

func (m Model) pluginRows() []row {
	out := make([]row, 0, len(m.snap.Plugins))
	for _, p := range m.snap.Plugins {
		every, detail := "", p.Detail
		if p.Every > 0 {
			every = fmt.Sprintf("%ds", p.Every)
		}
		if p.Running {
			detail = strings.TrimSpace("running now  " + detail)
		} else if detail == "" {
			detail = ago(m.snap.Time, p.Runs.LastAt)
		}
		ek := fg(cMuted)
		if p.Runs.Errors > 0 {
			ek = fg(cCrit)
		}
		out = append(out, row{
			id: p.Name, find: p.Name + " " + p.State + " " + p.Detail, dim: p.State == "disabled",
			cells: []part{
				{p.Name, fg(cText)}, {p.Version, fg(cMuted)}, {p.State, stateInk(p.State)}, {orBlank(p.Tools), fg(cText)}, {orBlank(p.Tiles), fg(cText)},
				{every, fg(cText)}, {count(p.Runs.Runs), fg(cText)}, {count(p.Runs.Errors), ek}, {secs(p.Runs.LastSeconds), fg(cText)}, {secs(p.Runs.SlowSeconds), fg(cText)},
				{detail, fg(cMuted)},
			},
			sort: map[string]float64{"TOOLS": float64(p.Tools), "TILES": float64(p.Tiles), "TIMER": float64(p.Every), "RUNS": float64(p.Runs.Runs), "LAST": p.Runs.LastSeconds, "P95": p.Runs.SlowSeconds, "ERR": float64(p.Runs.Errors)},
		})
	}
	return out
}

var serviceCols = []col{{title: "SERVICE", w: 14}, {title: "STATE", w: 6}, {title: "DETAIL", w: 20, flex: 1}, {title: "F DOES", w: 34}}

// firstFix is what f does on a row of the list.
func firstFix(h top.Health) string {
	if h.Last != nil && h.Last.State == top.FixRunning {
		return h.Last.Label + "…"
	}
	f, _ := h.Help()
	return f.Label
}

func (m Model) serviceRows() []row {
	list := append([]top.Service(nil), m.snap.Services...)
	rank := map[string]int{"crit": 0, "warn": 1}
	of := func(s string) int {
		if r, ok := rank[s]; ok {
			return r
		}
		return 2
	}
	sort.SliceStable(list, func(i, j int) bool { return of(list[i].State) < of(list[j].State) })
	out := make([]row, 0, len(list))
	for _, s := range list {
		out = append(out, row{id: s.Name, find: s.Name + " " + s.State + " " + s.Detail,
			cells: []part{{s.Name, fg(cText)}, {s.State, stateInk(s.State)}, {s.Detail, fg(cText)}, {firstFix(s.Health), fg(cMain)}}})
	}
	return out
}
