package topui

import (
	"fmt"
	"sort"
	"strings"

	"conduit/internal/surface"
	"conduit/internal/top"
)

// The same snapshot as tiles for Aegis (docs/top.md, "The System page"):
// what the plugin `conduit top plugin` draws. A tile is redrawn every few
// seconds at best, so its headline numbers also name a live sensor
// (SensorPrefix) that the gateway keeps current between redraws; without
// home devices the numbers drawn here stand.

// SensorPrefix starts the ids of the gateway's own sensors
// (internal/gateway/top_sensors.go).
const SensorPrefix = "sensor.conduit_"

// The sensors, without the prefix.
const (
	SensorSpeed      = "tokens_per_second"
	SensorCPU        = "host_cpu"
	SensorHostMemory = "host_memory"
	SensorMemory     = "memory"
	SensorRunning    = "turns_running"
	SensorWaiting    = "turns_waiting"
)

// StopTool is the plugin tool behind the stop buttons.
const StopTool = "stop_turn"

// TurnView is the sheet a row of the running tile opens.
const TurnView = "turn"

// Tile is one drawn view.
type Tile struct {
	Title, Detail string
	Column        int
	Root          surface.Node
}

type node = surface.Node

// TileView names a view and says what it is.
type TileView struct {
	Name, Title, Description string
	Sheet                    bool
	draw                     func(top.Snapshot) Tile
}

// TileViews are the plugin's views, in page order.
var TileViews = []TileView{
	{Name: "speed", Title: "Speed", Description: "Tokens a second now and over the last hour.", draw: speedTile},
	{Name: "gateway", Title: "Gateway", Description: "CPU, memory and disk of the host and the gateway.", draw: gatewayTile},
	{Name: "running", Title: "Running now", Description: "The turns in flight; a tap opens one.", draw: runningTile},
	{Name: "processes", Title: "Processes", Description: "The gateway's processes with CPU and memory.", draw: processTile},
	{Name: "models", Title: "Models", Description: "Speed per model and what the model servers hold.", draw: modelsTile},
	{Name: "services", Title: "Services", Description: "Health of the gateway's parts and plugins.", draw: servicesTile},
	{Name: "jobs", Title: "Jobs", Description: "The scheduled jobs; a tap opens one to change it.", draw: jobsTile},
	{Name: "failures", Title: "Failed jobs", Description: "What went wrong with the scheduled jobs and is not repaired yet; a tap opens one.", draw: failuresTile},
	{Name: TurnView, Title: "Turn", Description: "One turn with its steps and a stop button.", Sheet: true},
	{Name: JobView, Title: "Job", Description: "One scheduled job with what can be done to it.", Sheet: true},
	{Name: FailureView, Title: "Failed job", Description: "One failure of a scheduled job: what happened, what may repair it, retry.", Sheet: true},
}

// DrawTile draws a view; false = no such view.
func DrawTile(name string, args map[string]any, s top.Snapshot) (Tile, bool) {
	if name == JobView {
		id, _ := args["job"].(string)
		return jobTile(s, id), true
	}
	if name == FailureView {
		id, _ := args["failure"].(string)
		return failureTile(s, id), true
	}
	if name == TurnView {
		id, _ := args["turn"].(string)
		return turnTile(s, id), true
	}
	for _, v := range TileViews {
		if v.Name == name {
			return v.draw(s), true
		}
	}
	return Tile{}, false
}

func stack(kids ...any) node { return node{"type": "stack", "gap": 10, "children": kids} }

func columns(n int, kids ...any) node {
	return node{"type": "grid", "columns": n, "children": kids}
}

func note(s string) node {
	return node{"type": "text", "value": s, "style": "caption", "tone": "muted"}
}

func label(s string) node { return node{"type": "text", "value": s, "style": "label"} }

func small(name, value, unit string) node {
	if value == "" {
		value, unit = "–", ""
	}
	n := node{"type": "metric", "size": "s", "label": name, "value": value}
	if unit != "" {
		n["unit"] = unit
	}
	return n
}

// live binds n to one of the gateway's sensors.
func live(n node, sensor string) node {
	n["source"] = map[string]any{"entity": SensorPrefix + sensor}
	return n
}

// bar is a value of a whole; it turns amber and red when little is left.
func bar(name string, v, most float64, unit string) node {
	n := node{"type": "gauge", "style": "bar", "label": name, "value": round1(v), "min": 0, "max": max(round1(most), 0.1), "unit": unit, "sig_digits": 3}
	if most > 0 {
		switch f := v / most; {
		case f >= 0.95:
			n["tone"] = "crit"
		case f >= 0.85:
			n["tone"] = "warn"
		}
	}
	return n
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

const gib = 1 << 30

func speedTile(s top.Snapshot) Tile {
	l := s.LLM
	now := live(node{"type": "metric", "label": "Now", "value": fmt.Sprintf("%.1f", l.TokensPerSecond), "unit": "tok/s", "sig_digits": 3}, SensorSpeed)
	kids := []any{now}
	if h := s.History.Tokens.Hour; anyAbove(h) {
		kids = append(kids, node{"type": "chart", "kind": "area", "axis": false, "legend": false, "title": "Last hour",
			"series": []any{map[string]any{"name": "tok/s", "tone": "accent", "values": rounded(h)}}})
	}
	cache := ""
	if v, ok := l.CacheShare(); ok {
		cache = fmt.Sprintf("%.0f", 100*v)
	}
	kids = append(kids, columns(2,
		small("A reply", speed(l.ReplySpeed, false), "tok/s"), small("First token", secs(l.FirstP50), ""),
		small("From cache", cache, "%"), small("Calls", count(l.Calls), "")))
	if l.Calls == 0 {
		kids = append(kids, note("No model calls in the last hour."))
	}
	d := ""
	if l.Active > 0 {
		d = plural(l.Active, "reply", "replies") + " under way"
	}
	return Tile{Title: "Speed", Detail: d, Column: 1, Root: stack(kids...)}
}

func anyAbove(vs []float64) bool {
	for _, v := range vs {
		if v > 0 {
			return len(vs) > 1
		}
	}
	return false
}

func rounded(vs []float64) []float64 {
	out := make([]float64, len(vs))
	for i, v := range vs {
		out[i] = round1(v)
	}
	return out
}

func gatewayTile(s top.Snapshot) Tile {
	h, p := s.Host, s.Process
	var kids []any
	if h.Supported {
		kids = append(kids,
			live(bar(fmt.Sprintf("Host CPU, %d cores", h.CPUs), h.CPUPercent, 100, "%"), SensorCPU),
			live(bar(fmt.Sprintf("Host memory, %.1f GB", float64(h.MemTotalBytes)/gib), percentOf(h.MemUsedBytes, h.MemTotalBytes), 100, "%"), SensorHostMemory))
		if h.DiskTotalBytes > 0 {
			kids = append(kids, bar(fmt.Sprintf("Disk, %.0f GB", float64(h.DiskTotalBytes)/gib), percentOf(h.DiskUsedBytes, h.DiskTotalBytes), 100, "%"))
		}
	} else {
		kids = append(kids, note("The host's figures are read on Linux only."))
	}
	rss := ""
	if p.RSSBytes > 0 {
		rss = fmt.Sprintf("%.0f", float64(p.RSSBytes)/(1<<20))
	}
	errs := small("Failed calls, 1 h", count(s.LLM.Errors), "")
	if s.LLM.Errors > 0 {
		errs["tone"] = "warn"
	}
	kids = append(kids, columns(2,
		live(small("Conduit", rss, "MB"), SensorMemory), small("Children", megabytes(p.ChildRSSBytes), "MB"),
		small("Connections", count(s.Gateway.Clients), ""), errs))
	d := strings.TrimSpace(s.Gateway.Version + ", up " + upFor(s.Gateway.UptimeSeconds))
	if s.Gateway.Draining {
		d = "stopping"
	}
	return Tile{Title: "Gateway", Detail: cut(d, 40), Column: 1, Root: stack(kids...)}
}

func percentOf(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return 100 * float64(part) / float64(whole)
}

func megabytes(b uint64) string {
	if b == 0 {
		return "0"
	}
	return fmt.Sprintf("%.0f", max(float64(b)/(1<<20), 1))
}

func upFor(n int64) string {
	switch {
	case n < 3600:
		return fmt.Sprintf("%d min", n/60)
	case n < 2*86400:
		return fmt.Sprintf("%d h", n/3600)
	}
	return fmt.Sprintf("%d days", n/86400)
}

// tileRows bounds the rows of a tile: the terminal shows the rest.
const tileRows = 12

func runningTile(s top.Snapshot) Tile {
	var items []any
	waiting := 0
	for _, t := range tree(s.Turns) {
		if t.State == top.StateQueued || t.State == top.StateWaiting {
			waiting++
		}
		if len(items) < tileRows {
			items = append(items, turnItem(t.Turn, true, t.depth))
		}
	}
	var kids []any
	if len(items) > 0 {
		kids = append(kids, node{"type": "list", "id": "turns", "items": items,
			"trailing": []any{"stop"}, "menu": []any{"stop"},
			"actions": []any{map[string]any{"id": "stop", "label": "Stop", "icon": "bujo-struck", "tone": "crit", "effect": "keep", "undo": false,
				"confirm": "Stop this turn and its sub-agents? The part already written is not saved.",
				"plugin":  map[string]any{"tool": StopTool, "args": map[string]any{"turn": "{{item.ref}}"}}}}})
		if more := len(s.Turns) - len(items); more > 0 {
			kids = append(kids, note(fmt.Sprintf("%d more.", more)))
		}
	} else {
		kids = append(kids, note("Nothing is running."))
	}
	if done := s.Finished[:min(len(s.Finished), 4)]; len(done) > 0 && len(items) < 5 {
		var last []any
		for _, t := range done {
			last = append(last, turnItem(t, false, 0))
		}
		kids = append(kids, label("Finished"), node{"type": "list", "id": "finished", "items": last})
	}
	d := ""
	if n := len(s.Turns); n > 0 {
		d = fmt.Sprintf("%d running", n-waiting)
		if waiting > 0 {
			d += fmt.Sprintf(", %d waiting", waiting)
		}
	}
	return Tile{Title: "Running now", Detail: d, Column: 2, Root: stack(kids...)}
}

type leaf struct {
	top.Turn
	depth int
}

// tree puts sub-agents after the turn that started them.
func tree(turns []top.Turn) []leaf {
	kids, here := map[string][]top.Turn{}, map[string]bool{}
	for _, t := range turns {
		here[t.Session] = true
	}
	var out []leaf
	done := map[string]bool{}
	var add func(t top.Turn, d int)
	add = func(t top.Turn, d int) {
		out = append(out, leaf{t, min(d, surface.ListMaxIndent)})
		if !done[t.Session] {
			done[t.Session] = true
			for _, k := range kids[t.Session] {
				add(k, d+1)
			}
		}
	}
	var roots []top.Turn
	for _, t := range turns {
		if t.Parent != "" && t.Parent != t.Session && here[t.Parent] {
			kids[t.Parent] = append(kids[t.Parent], t)
		} else {
			roots = append(roots, t)
		}
	}
	for _, t := range roots {
		add(t, 0)
	}
	if len(out) < len(turns) { // sub-agents that name each other
		out = out[:0]
		for _, t := range turns {
			out = append(out, leaf{t, 0})
		}
	}
	return out
}

// tileState is a turn's state in words, with its tone.
func tileState(t top.Turn) (string, string) {
	switch t.State {
	case top.StateWriting:
		if t.Call != nil && t.Call.Thinking {
			return "thinking", "accent"
		}
		return "writing", "accent"
	case top.StateReading:
		if c := t.Call; c != nil && c.PromptTotal > 0 {
			return fmt.Sprintf("reading %.0f%%", 100*float64(c.PromptDone)/float64(c.PromptTotal)), "info"
		}
		return "reading", "info"
	case top.StateWaiting:
		return "waiting for a slot", "warn"
	case top.StateTool:
		return "running " + t.Tool, "ok"
	case top.StateQueued:
		return "queued", "muted"
	case top.StateFailed:
		return "failed", "crit"
	case top.StateStopped:
		return "stopped", "warn"
	case top.StateDone:
		return "done", "muted"
	}
	return "busy", "neutral"
}

// TurnRef names a turn on a tile. Turn ids start again with the gateway, so
// a row somebody still sees after a restart must not name a new turn.
func TurnRef(t top.Turn) string { return fmt.Sprintf("%s-%d", t.ID, t.StartedAt.Unix()) }

func turnItem(t top.Turn, running bool, depth int) map[string]any {
	st, tone := tileState(t)
	it := map[string]any{"id": TurnRef(t), "title": orName(t.Name), "tone": tone, "value_detail": st,
		"sheet": map[string]any{"view": TurnView, "args": map[string]any{"turn": TurnRef(t)}}}
	switch {
	case t.Private:
		it["subtitle"] = "Request hidden"
	case t.Request != "":
		it["subtitle"] = cut(t.Request, 120)
	}
	if depth > 0 {
		it["indent"] = depth
	}
	if v, est := turnSpeed(t, running); v > 0 {
		it["value"] = speed(v, est) + " tok/s"
	} else {
		it["value"] = clock(t.Seconds)
	}
	if running {
		it["ref"] = TurnRef(t)
	}
	return it
}

func orName(s string) string {
	if strings.TrimSpace(s) == "" {
		return "Unnamed"
	}
	return s
}

func processTile(s top.Snapshot) Tile {
	var rows []any
	list := append([]top.Proc(nil), s.Procs...)
	sort.SliceStable(list, func(i, j int) bool {
		if (list[i].Depth == 0) != (list[j].Depth == 0) {
			return list[i].Depth == 0
		}
		return list[i].RSSBytes > list[j].RSSBytes
	})
	for _, p := range list {
		if len(rows) == tileRows {
			break
		}
		rows = append(rows, []any{procName(p), fmt.Sprintf("%.1f%%", p.CPUPercent), size(p.RSSBytes)})
	}
	root := stack(note("Processes are read on Linux only."))
	if len(rows) > 0 {
		root = stack(node{"type": "table", "columns": []any{"Process", "CPU", "Memory"}, "rows": rows})
	}
	return Tile{Title: "Processes", Detail: plural(len(s.Procs), "process", "processes"), Column: 2, Root: root}
}

// procName is who a process belongs to and what it is.
func procName(p top.Proc) string {
	cmd := "?"
	if f := strings.Fields(p.Command); len(f) > 0 {
		cmd = f[0][strings.LastIndexByte(f[0], '/')+1:]
	}
	switch {
	case p.Depth == 0:
		return "Conduit"
	case strings.HasPrefix(p.Owner, "plugin "):
		return strings.TrimPrefix(p.Owner, "plugin ") + " (plugin)"
	case p.SessionTag != "":
		return cut(cmd+" for "+p.SessionTag, 48)
	}
	return cut(cmd, 48)
}

func modelsTile(s top.Snapshot) Tile {
	var kids []any
	used, limit := 0, 0
	for _, sl := range s.Slots {
		used, limit = used+sl.Used, limit+sl.Limit
	}
	for _, sv := range s.Servers {
		if sv.Error != "" {
			kids = append(kids, note(sv.Name+": "+sv.Error))
			continue
		}
		if sv.MemoryMaxBytes > 0 {
			kids = append(kids, bar(fmt.Sprintf("Model memory, %s", sv.Name), float64(sv.MemoryUsedBytes)/gib, float64(sv.MemoryMaxBytes)/gib, "GB"))
		}
	}
	var rows []any
	for _, m := range s.Models {
		if len(rows) == 8 {
			break
		}
		rows = append(rows, []any{cut(m.Model, 40), dash(speed(m.TokensPerSecond, false)), dash(secs(m.FirstTokenP50)), count(m.Calls)})
	}
	if len(rows) > 0 {
		kids = append(kids, node{"type": "table", "columns": []any{"Model", "Tok/s", "First", "Calls"}, "rows": rows}, note("The last hour, per reply."))
	} else {
		kids = append(kids, note("No model calls in the last hour."))
	}
	d := ""
	if limit > 0 {
		d = fmt.Sprintf("%d of %d slots", used, limit)
	}
	return Tile{Title: "Models", Detail: d, Column: 3, Root: stack(kids...)}
}

func dash(s string) string {
	if s == "" {
		return "–"
	}
	return s
}

func servicesTile(s top.Snapshot) Tile {
	var items []any
	bad := 0
	add := func(name, state, detail string) {
		switch state {
		case "off", "disabled":
			return
		case "error":
			state = "crit"
		}
		if state == "warn" || state == "crit" {
			bad++
		}
		if state != "ok" && state != "warn" && state != "crit" {
			state = "unknown"
		}
		it := map[string]any{"label": name, "state": state}
		if detail != "" {
			it["detail"] = cut(detail, 160)
		}
		items = append(items, it)
	}
	for _, v := range s.Services {
		add(v.Name, v.State, v.Detail)
	}
	for _, p := range s.Plugins {
		if p.State != "ok" { // the healthy ones are counted in Services
			add(p.Name+" (plugin)", p.State, p.Detail)
		}
	}
	root := stack(note("Nothing is reported."))
	if len(items) > 0 {
		root = stack(node{"type": "status_list", "items": items})
	}
	d := "all well"
	if bad > 0 {
		d = plural(bad, "warning", "warnings")
	}
	return Tile{Title: "Services", Detail: d, Column: 3, Root: root}
}

// turnTile is the sheet of one turn.
func turnTile(s top.Snapshot, id string) Tile {
	for i, l := range [][]top.Turn{s.Turns, s.Finished} {
		for _, t := range l {
			if TurnRef(t) == id {
				return turnSheet(s, t, i == 0)
			}
		}
	}
	return Tile{Title: "Turn", Root: stack(note("This turn ended a while ago and is no longer kept."))}
}

func turnSheet(s top.Snapshot, t top.Turn, running bool) Tile {
	st, tone := tileState(t)
	v, est := turnSpeed(t, running)
	ctx, unit := "", ""
	if n := turnCtx(t); n > 0 {
		ctx = count(n)
		if t.ContextWindow > 0 {
			ctx, unit = strings.TrimSuffix(percent(float64(n), float64(t.ContextWindow)), "%"), "% of "+count(t.ContextWindow)
		}
	}
	req := t.Request
	if t.Private {
		req = "The request is hidden: this is another member's turn."
	}
	var kids []any
	if req != "" {
		kids = append(kids, node{"type": "text", "value": req, "style": "body"})
	}
	state := small("State", st, "")
	state["tone"] = tone
	kids = append(kids, columns(2, state, small("Time", clock(t.Seconds), ""), small("Speed", speed(v, est), "tok/s"), small("Context", ctx, unit)))

	var steps []any
	for _, p := range t.Steps {
		what := p.Name
		if p.Failed {
			what += ", failed"
		}
		steps = append(steps, []any{what, dash(orBlank(p.OutputTokens)), dash(speed(p.TokensPerSecond, false)), secs(p.Seconds)})
	}
	if c := t.Call; c != nil && !t.Private {
		steps = append(steps, []any{c.Model + ", " + st, dash(orBlank(c.OutputTokens)), dash(speed(v, est)), secs(c.Seconds)})
	}
	for _, tl := range t.Stats.ToolsActive {
		steps = append(steps, []any{tl.Name + ", running", "–", "–", secs(tl.Seconds)})
	}
	if n := len(steps); n > 20 {
		steps = steps[n-20:]
	}
	if len(steps) > 0 && !t.Private {
		kids = append(kids, label("Steps"), node{"type": "table", "columns": []any{"Step", "Tokens", "Tok/s", "Time"}, "rows": steps})
	}

	pairs := []any{map[string]any{"k": "Started", "v": t.StartedAt.Local().Format("15:04:05")}, map[string]any{"k": "Kind", "v": t.Kind}}
	pair := func(k, v string) {
		if v != "" {
			pairs = append(pairs, map[string]any{"k": k, "v": v})
		}
	}
	if t.Stats.Model != "" {
		pair("Model", t.Stats.Model+" on "+t.Stats.Provider)
	}
	if in := t.Stats.PromptTokens + t.Stats.CachedTokens; in > 0 {
		pair("Input", count(in)+" tokens, "+count(t.Stats.CachedTokens)+" from the cache")
	}
	pair("Output", orBlank(turnOut(t)))
	if t.Stats.CostUSD > 0 {
		pair("Cost", fmt.Sprintf("$%.4f", t.Stats.CostUSD))
	}
	var subs []string
	for _, k := range s.Turns {
		if k.Parent == t.Session && k.ID != t.ID {
			subs = append(subs, orName(k.Name))
		}
	}
	pair("Sub-agents", cut(strings.Join(subs, ", "), 160))
	kids = append(kids, label("Details"), node{"type": "kv", "pairs": pairs})

	if running {
		ask := "Stop this turn? The part already written is not saved."
		if len(subs) > 0 {
			ask = "Stop this turn and " + plural(len(subs), "sub-agent", "sub-agents") + "? The part already written is not saved."
		}
		kids = append(kids, node{"type": "action", "action_id": "stop-turn", "label": "Stop turn", "icon": "stop", "tone": "crit", "confirm": ask,
			"plugin": map[string]any{"tool": StopTool, "args": map[string]any{"turn": TurnRef(t)}}})
	}
	return Tile{Title: orName(t.Name), Detail: cut(st, 40), Root: stack(kids...)}
}

// Summary says in a few lines what the gateway is doing, for the agent and
// the command line. Another member's turn is counted, never described.
func Summary(s top.Snapshot) string {
	var b strings.Builder
	line := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	line("Conduit %s, up %s, %.0f MB resident, %d child processes with %s.", s.Gateway.Version, upFor(s.Gateway.UptimeSeconds),
		float64(s.Process.RSSBytes)/(1<<20), s.Process.Children, size(s.Process.ChildRSSBytes))
	if h := s.Host; h.Supported {
		line("Host: CPU %.0f%% of %d cores, memory %.1f of %.1f GB, disk %.0f of %.0f GB.", h.CPUPercent, h.CPUs,
			float64(h.MemUsedBytes)/gib, float64(h.MemTotalBytes)/gib, float64(h.DiskUsedBytes)/gib, float64(h.DiskTotalBytes)/gib)
	}
	l := s.LLM
	line("Models: %.1f tokens a second now over %d calls, %d waiting for a slot. Last hour: %d calls, %d failed, %s output tokens.",
		l.TokensPerSecond, l.Active, l.Waiting, l.Calls, l.Errors, count(l.OutputTokens))
	for _, m := range s.Models {
		line("- %s on %s: %s tok/s a reply, first token %s, %d calls.", m.Model, m.Provider, dash(speed(m.TokensPerSecond, false)), dash(secs(m.FirstTokenP50)), m.Calls)
	}
	line("Turns in flight: %d.", len(s.Turns))
	for i, t := range s.Turns {
		if i == 20 {
			line("- and %d more", len(s.Turns)-i)
			break
		}
		st, _ := tileState(t)
		text := TurnRef(t) + ", " + t.Name + " (" + t.Kind + "): " + st + ", " + clock(t.Seconds)
		if v, est := turnSpeed(t, true); v > 0 {
			text += ", " + speed(v, est) + " tok/s"
		}
		line("- %s", text)
	}
	paused, failing := 0, 0
	for _, j := range s.Jobs {
		if !j.Enabled {
			paused++
		} else if j.Failures > 0 {
			failing++
		}
	}
	if len(s.Jobs) > 0 {
		line("Scheduled jobs: %d, %d paused, %d whose last run failed.", len(s.Jobs), paused, failing)
	}
	for i, f := range s.Failures {
		if f.State == top.FailureResolved || i == 10 {
			break
		}
		// Not the text itself: a script may print anybody's words.
		line("Job %s failed %d times (%s, %s), last %s; the Cron tool's action failures has the error.", f.Name, f.Count, f.Cause, f.State, ago(s.Time, f.Last))
	}
	for _, v := range s.Services {
		if v.State == "warn" || v.State == "crit" {
			line("%s: %s, %s.", v.Name, v.State, v.Detail)
		}
	}
	return strings.TrimSpace(b.String())
}
