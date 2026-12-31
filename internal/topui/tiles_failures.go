package topui

import (
	"fmt"
	"strings"

	"conduit/internal/top"
)

// The failed jobs on the System page: a tile that lists what is not
// repaired yet, and a sheet for one of them.

// FailureView is the sheet a row of the failures tile opens.
const FailureView = "failure"

// The plugin tools behind the rows and buttons. MarkFailureTool takes the
// state, or a note, or both.
const (
	RetryFailureTool = "retry_failure"
	MarkFailureTool  = "mark_failure"
)

const (
	failureTileRows = 25
	retryAsk        = "Run this job again now?"
)

func failuresTile(s top.Snapshot) Tile {
	var items []any
	open, seen := 0, 0
	for _, f := range s.Failures {
		switch f.State {
		case top.FailureOpen:
			open++
		case top.FailureSeen:
			seen++
		default:
			continue
		}
		if len(items) < failureTileRows {
			items = append(items, failureItem(s, f))
		}
	}
	if len(items) == 0 {
		t := "Every scheduled job is well."
		if n := len(s.Failures); n > 0 {
			t += fmt.Sprintf(" %s resolved in the last 30 days.", plural(n, "failure was", "failures were"))
		}
		return Tile{Title: "Failed jobs", Column: 3, Root: stack(note(t))}
	}
	act := func(id, label, icon, tone, tool, ask string, more map[string]any) map[string]any {
		args := map[string]any{"failure": "{{item.id}}", "rev": "{{item.ref}}"}
		for k, v := range more {
			args[k] = v
		}
		a := map[string]any{"id": id, "label": label, "icon": icon, "tone": tone, "effect": "keep", "undo": false, "plugin": map[string]any{"tool": tool, "args": args}}
		if ask != "" {
			a["confirm"] = ask
		}
		return a
	}
	kids := []any{node{"type": "list", "id": "failures", "items": items, "max_rows": 8, "actions": []any{
		act("retry", "Retry", "bujo-event", "accent", RetryFailureTool, retryAsk, nil),
		act("seen", "Seen", "mute", "warn", MarkFailureTool, "", map[string]any{"state": top.FailureSeen}),
		act("resolve", "Resolve", "check", "ok", MarkFailureTool, "", map[string]any{"state": top.FailureResolved}),
	}}}
	if more := open + seen - len(items); more > 0 {
		kids = append(kids, note(fmt.Sprintf("%d more.", more)))
	}
	var d []string
	if open > 0 {
		d = append(d, fmt.Sprintf("%d open", open))
	}
	if seen > 0 {
		d = append(d, fmt.Sprintf("%d seen", seen))
	}
	return Tile{Title: "Failed jobs", Detail: strings.Join(d, ", "), Column: 3, Root: stack(kids...)}
}

func failureTone(f top.JobFailure) string {
	switch f.State {
	case top.FailureOpen:
		return "crit"
	case top.FailureSeen:
		return "warn"
	}
	return "ok"
}

func failureItem(s top.Snapshot, f top.JobFailure) map[string]any {
	it := map[string]any{"id": f.ID, "ref": f.Rev, "title": orName(cut(f.Name, 80)), "tone": failureTone(f), "value": strings.TrimSuffix(ago(s.Time, f.Last), " ago"),
		"subtitle": cut(strings.Join([]string{f.Cause, plural(f.Count, "time", "times"), shortError(f)}, ", "), 120),
		"sheet":    map[string]any{"view": FailureView, "args": map[string]any{"failure": f.ID}}}
	lead := []any{"resolve"}
	if f.NoRetry == "" {
		lead = []any{"retry", "resolve"}
	}
	trail := []any{}
	if f.State == top.FailureOpen {
		trail = []any{"seen"}
	}
	it["leading"], it["trailing"] = lead, trail
	it["menu"] = append(append([]any{}, lead...), trail...)
	return it
}

func failureTile(s top.Snapshot, id string) Tile {
	for _, f := range s.Failures {
		if f.ID == id {
			return failureSheet(s, f)
		}
	}
	return Tile{Title: "Failed job", Root: stack(note("This failure is not kept any more."))}
}

func failureSheet(s top.Snapshot, f top.JobFailure) Tile {
	state := small("State", f.State, "")
	state["tone"] = failureTone(f)
	kids := []any{columns(2, state, small("Cause", f.Cause, ""), small("Last", ago(s.Time, f.Last), ""), small("Failed", plural(f.Count, "time", "times"), "")),
		node{"type": "text", "value": cut(f.Error, 2000), "style": "body", "tone": "crit"}}
	if f.Hint != "" {
		kids = append(kids, node{"type": "text", "value": f.Hint, "style": "body"})
	}
	button := func(id, label, tone, tool, ask string, more map[string]any) node {
		args := map[string]any{"failure": f.ID, "rev": f.Rev}
		for k, v := range more {
			args[k] = v
		}
		n := node{"type": "action", "action_id": id, "label": label, "plugin": map[string]any{"tool": tool, "args": args}}
		if tone != "" {
			n["tone"] = tone
		}
		if ask != "" {
			n["confirm"] = ask
		}
		return n
	}
	row := func(list ...any) { kids = append(kids, node{"type": "stack", "axis": "h", "gap": 8, "children": list}) }
	var first []any
	if f.NoRetry == "" {
		first = append(first, button("retry", "Retry now", "", RetryFailureTool, retryAsk, nil))
	}
	switch f.State {
	case top.FailureOpen:
		first = append(first, button("seen", "Seen", "", MarkFailureTool, "", map[string]any{"state": top.FailureSeen}))
	default:
		first = append(first, button("reopen", "Open again", "", MarkFailureTool, "", map[string]any{"state": top.FailureOpen}))
	}
	if f.State != top.FailureResolved {
		first = append(first, button("resolve", "Resolve", "ok", MarkFailureTool, "", map[string]any{"state": top.FailureResolved}))
	}
	row(first...)
	var second []any
	if f.Job != top.JobIsGone {
		second = append(second, node{"type": "action", "action_id": "open-job", "label": "Open the job", "sheet": map[string]any{"view": JobView, "args": map[string]any{"job": JobRef(f.JobID)}}})
	}
	n := button("note", "Note", "", MarkFailureTool, "", map[string]any{"note": "{{form.note}}"})
	field := map[string]any{"name": "note", "label": "What was wrong, what was done", "kind": "text", "multiline": true, "optional": true}
	if f.Note != "" {
		field["default"] = f.Note
	}
	n["form"] = map[string]any{"title": "Note", "submit": "Save", "fields": []any{field}}
	if drawable(n) {
		second = append(second, n)
	}
	if len(second) > 0 {
		row(second...)
	}
	pairs := []any{map[string]any{"k": "First", "v": f.First.Local().Format("Mon Jan 2 15:04")}, map[string]any{"k": "Last", "v": f.Last.Local().Format("Mon Jan 2 15:04")}}
	for _, p := range [][2]string{{"Job now", failureJob(f)}, {"Resolved", failureSettled(f)}, {"Retry", f.NoRetry}} {
		if p[1] != "" {
			pairs = append(pairs, map[string]any{"k": p[0], "v": cut(p[1], 160)})
		}
	}
	kids = append(kids, label("Details"), node{"type": "kv", "pairs": pairs})
	if f.Note != "" {
		kids = append(kids, label("Note"), node{"type": "text", "value": cut(f.Note, 2000), "style": "body"})
	}
	if len(f.Runs) > 1 {
		kids = append(kids, label("Failed runs"))
		var rs []any
		for _, r := range f.Runs {
			rs = append(rs, map[string]any{"k": r.At.Local().Format("Jan 2 15:04"), "v": cut(strings.Join(strings.Fields(r.Error), " "), 160)})
		}
		kids = append(kids, node{"type": "kv", "pairs": rs})
	}
	return Tile{Title: orName(cut(f.Name, 80)), Detail: cut(f.Cause, 40), Root: stack(kids...)}
}
