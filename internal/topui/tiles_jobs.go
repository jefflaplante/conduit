package topui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"conduit/internal/surface"
	"conduit/internal/top"
)

// The scheduled jobs on the System page: a tile that lists them and a sheet
// that changes one. Every button names the state of the job it was drawn
// with (rev), so a tap on an old picture changes nothing.

// JobView is the sheet a row of the jobs tile opens.
const JobView = "job"

// The plugin tools behind the rows and buttons.
const (
	RunJobTool    = "run_job"
	StopJobTool   = "stop_job"
	PauseJobTool  = "pause_job" // or resumes a paused one
	ChangeJobTool = "change_job"
	RemoveJobTool = "remove_job"
)

// DefaultModel stands for "no model of its own" in the change form, where a
// choice cannot be empty.
const DefaultModel = "default"

const (
	stopJobAsk   = "Stop this run? What it has not finished waits until the job comes up again."
	removeJobAsk = "Remove this job and its history? There is no undo; Pause keeps it."
)

// jobTileRows bounds the tile; the terminal shows the rest.
const jobTileRows = 25

func jobsTile(s top.Snapshot) Tile {
	if len(s.Jobs) == 0 {
		return Tile{Title: "Jobs", Column: 3, Root: stack(note("No scheduled jobs."))}
	}
	var items []any
	paused, failing := 0, 0
	for _, j := range s.Jobs {
		if !j.Enabled {
			paused++
		} else if j.Failures > 0 {
			failing++
		}
		if len(items) < jobTileRows {
			items = append(items, jobItem(s, j))
		}
	}
	act := func(id, label, icon, tone, tool, ask string) map[string]any {
		a := map[string]any{"id": id, "label": label, "icon": icon, "effect": "keep", "undo": false,
			"plugin": map[string]any{"tool": tool, "args": map[string]any{"rev": "{{item.ref}}"}}}
		if tone != "" {
			a["tone"] = tone
		}
		if ask != "" {
			a["confirm"] = ask
		}
		return a
	}
	kids := []any{node{"type": "list", "id": "jobs", "items": items, "max_rows": 10, "actions": []any{
		act("run", "Run now", "bujo-event", "accent", RunJobTool, ""),
		act("stop", "Stop", "bujo-struck", "crit", StopJobTool, stopJobAsk),
		act("pause", "Pause", "mute", "warn", PauseJobTool, ""),
		act("resume", "Resume", "undo", "ok", PauseJobTool, ""),
	}}}
	if more := len(s.Jobs) - len(items); more > 0 {
		kids = append(kids, note(fmt.Sprintf("%d more.", more)))
	}
	d := plural(len(s.Jobs), "job", "jobs")
	if failing > 0 {
		d += fmt.Sprintf(", %d failing", failing)
	}
	if paused > 0 {
		d += fmt.Sprintf(", %d paused", paused)
	}
	return Tile{Title: "Jobs", Detail: d, Column: 3, Root: stack(kids...)}
}

// JobRef names a job on the page: the same whatever changes about it, and
// without the characters an id may hold and a scene may not.
func JobRef(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "j" + hex.EncodeToString(sum[:6])
}

func jobTone(j top.Job) (string, string) {
	switch {
	case j.Running:
		return "running", "accent"
	case !j.Enabled:
		return "paused", "muted"
	case j.Failures > 0:
		return "failed", "crit"
	}
	return "ready", "ok"
}

func jobItem(s top.Snapshot, j top.Job) map[string]any {
	st, tone := jobTone(j)
	it := map[string]any{"id": JobRef(j.ID), "ref": j.Rev, "title": orName(cut(j.Name, 80)), "tone": tone, "value": st,
		"sheet": map[string]any{"view": JobView, "args": map[string]any{"job": JobRef(j.ID)}}}
	typ, _ := jobType(j)
	sub := []string{typ, j.When}
	if j.UsesModel && j.Model != "" {
		sub = append(sub, j.Model)
	}
	if st == "failed" {
		sub = append(sub, plural(j.Failures, "failure", "failures"))
	}
	it["subtitle"] = cut(strings.Join(sub, ", "), 120)
	if j.Next != nil && !j.Running {
		it["value"] = when(s.Time, *j.Next)
		if st == "failed" {
			it["value_detail"] = st
		}
	}
	var lead []any
	if j.Running && j.Can("stop") {
		lead = []any{"stop"}
	} else if !j.Running && j.Can("run") {
		lead = []any{"run"}
	}
	trail := []any{"pause"}
	if !j.Enabled {
		trail = []any{"resume"}
	}
	it["leading"], it["trailing"] = append([]any{}, lead...), trail
	it["menu"] = append(append([]any{}, lead...), trail...)
	return it
}

func jobTile(s top.Snapshot, id string) Tile {
	for _, j := range s.Jobs {
		if j.ID == id || JobRef(j.ID) == id {
			return jobSheet(s, j)
		}
	}
	return Tile{Title: "Job", Root: stack(note("This job is not there any more."))}
}

func jobSheet(s top.Snapshot, j top.Job) Tile {
	st, tone := jobTone(j)
	next := ""
	if j.Next != nil {
		next = when(s.Time, *j.Next)
	}
	last := ""
	if j.Last != nil {
		last = ago(s.Time, *j.Last)
	}
	state := small("State", st, "")
	state["tone"] = tone
	kids := []any{columns(2, state, small("Next", next, ""), small("Last run", last, ""), small("Took", secs(j.Seconds), ""))}
	if j.Error != "" {
		kids = append(kids, node{"type": "text", "value": cut(j.Error, 600), "style": "body", "tone": "crit"})
	}

	button := func(id, label, icon, tone, tool, ask string, more map[string]any) node {
		args := map[string]any{"job": JobRef(j.ID), "rev": j.Rev}
		n := node{"type": "action", "action_id": id, "label": label, "plugin": map[string]any{"tool": tool, "args": args}}
		if icon != "" {
			n["icon"] = icon
		}
		if tone != "" {
			n["tone"] = tone
		}
		if ask != "" {
			n["confirm"] = ask
		}
		if more != nil {
			n["form"] = more
			for _, f := range more["fields"].([]any) {
				name := f.(map[string]any)["name"].(string)
				args[name] = "{{form." + name + "}}"
			}
		}
		return n
	}
	var row []any
	switch {
	case j.Running && j.Can("stop"):
		row = append(row, button("stop-job", "Stop", "stop", "crit", StopJobTool, stopJobAsk, nil))
	case !j.Running && j.Can("run"):
		row = append(row, button("run-job", "Run now", "play", "", RunJobTool, "", nil))
	}
	if j.Enabled {
		row = append(row, button("pause-job", "Pause", "pause", "", PauseJobTool, "", nil))
	} else {
		row = append(row, button("pause-job", "Resume", "play", "ok", PauseJobTool, "", nil))
	}
	kids = append(kids, node{"type": "stack", "axis": "h", "gap": 8, "children": row})
	row = nil
	if n := button("change-job", "Change", "", "", ChangeJobTool, "", changeForm(s, j)); drawable(n) {
		row = append(row, n)
	}
	if j.Can("prompt") && !j.Clipped {
		form := map[string]any{"title": "Prompt", "submit": "Save", "fields": []any{
			map[string]any{"name": "prompt", "label": "What the job is told", "kind": "text", "multiline": true, "default": j.Prompt}}}
		// Too long for a form, or with characters one cannot hold: the
		// terminal edits it.
		if n := button("edit-prompt", "Edit prompt", "", "", ChangeJobTool, "", form); drawable(n) {
			row = append(row, n)
		}
	}
	if len(row) > 0 {
		kids = append(kids, node{"type": "stack", "axis": "h", "gap": 8, "children": row})
	}

	pairs := []any{map[string]any{"k": "Schedule", "v": j.When}}
	pair := func(k, v string) {
		if v != "" {
			pairs = append(pairs, map[string]any{"k": k, "v": cut(v, 160)})
		}
	}
	by, what := jobRuns(j)
	pair("Runs", what)
	pair("Started by", by)
	if j.UsesModel {
		pair("Model", or(j.Model, "the default"))
	}
	if j.Kind != top.JobShell {
		pair("Runs so far", count(j.Runs))
	}
	if j.Failures > 0 {
		pair("Failed in a row", count(j.Failures))
	}
	pair("Sent to", j.Target)
	kids = append(kids, label("Details"), node{"type": "kv", "pairs": pairs})
	if j.Prompt != "" {
		head := "Prompt"
		if j.Kind == top.JobShell {
			head = "Command"
		}
		kids = append(kids, label(head), node{"type": "text", "value": cut(j.Prompt, 4000), "style": "body"})
	}
	if j.Note != "" {
		kids = append(kids, note(j.Note))
	}
	kids = append(kids, button("remove-job", "Remove job", "", "crit", RemoveJobTool, removeJobAsk, nil))
	return Tile{Title: orName(cut(j.Name, 80)), Detail: cut(j.When, 40), Root: stack(kids...)}
}

func or(s, other string) string {
	if s == "" {
		return other
	}
	return s
}

// changeForm asks for the fields of a job that may change.
func changeForm(s top.Snapshot, j top.Job) map[string]any {
	var fields []any
	text := func(name, label, def, hint string, optional bool) {
		f := map[string]any{"name": name, "label": label, "kind": "text", "placeholder": hint}
		if def != "" {
			f["default"] = def
		}
		if optional {
			f["optional"] = true
		}
		fields = append(fields, f)
	}
	if j.Can("name") {
		text("name", "Name", j.Name, "Name", false)
	}
	if j.Can("schedule") {
		hint, label := "weekdays 7:30", "When: every 15 min, daily 7:30, mon,thu 18:00, or cron"
		if j.Once {
			hint, label = "tomorrow 9:00", "When: in 20 min, 18:30, tomorrow 9:00, or cron"
		}
		text("schedule", label, j.Edit, hint, false)
	}
	if j.Can("model") {
		names := append([]string{DefaultModel}, s.JobModels...)
		if !contains(names, or(j.Model, DefaultModel)) {
			names = append(names, j.Model)
		}
		fits := len(names) <= surface.FormMaxOptions
		var opts []any
		for _, n := range names {
			fits = fits && len([]rune(n)) <= surface.FormMaxLabel
			l := n
			if n == DefaultModel {
				l = "The default"
			}
			opts = append(opts, map[string]any{"value": n, "label": l})
		}
		if fits {
			fields = append(fields, map[string]any{"name": "model", "label": "Model", "kind": "choice", "options": opts, "default": or(j.Model, DefaultModel)})
		} else {
			text("model", "Model: an alias or provider/model, empty = default", j.Model, "the default", true)
		}
	}
	return map[string]any{"title": "Change the job", "submit": "Save", "fields": fields}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// drawable reports whether the gateway would take the node: a job's own
// text can hold what a form field cannot.
func drawable(n node) bool {
	raw, err := json.Marshal(n)
	if err != nil {
		return false
	}
	var back surface.Node
	if json.Unmarshal(raw, &back) != nil {
		return false
	}
	_, err = surface.Validate(back, surface.DefaultLimits())
	return err == nil
}
