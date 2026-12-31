package topui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/surface"
	"conduit/internal/top"
)

// drawn is a tile as the gateway receives it: through JSON.
func drawn(t *testing.T, name string, args map[string]any, s top.Snapshot) (Tile, surface.Node) {
	t.Helper()
	tile, ok := DrawTile(name, args, s)
	if !ok {
		t.Fatalf("no view %s", name)
	}
	raw, err := json.Marshal(tile.Root)
	if err != nil {
		t.Fatal(err)
	}
	var n surface.Node
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatal(err)
	}
	if _, err := surface.Validate(n, surface.DefaultLimits()); err != nil {
		t.Errorf("%s: %v\n%s", name, err, raw)
	}
	if len([]rune(tile.Detail)) > 40 {
		t.Errorf("%s: detail %q is too long", name, tile.Detail)
	}
	return tile, n
}

func TestTilesAreValidScenes(t *testing.T) {
	full := sample()
	id := TurnRef(full.Turns[0])
	private := full
	private.Turns = append([]top.Turn(nil), full.Turns...)
	private.Turns[0].Private, private.Turns[0].Request = true, ""
	odd := full
	odd.Turns = append([]top.Turn(nil), full.Turns...)
	for i := range odd.Turns {
		odd.Turns[i].Name = strings.Repeat("name\n", 80)
		odd.Turns[i].Request = strings.Repeat("ünï \x00", 200)
	}
	odd.Jobs = append([]top.Job(nil), full.Jobs...)
	for i := range odd.Jobs {
		odd.Jobs[i].ID = "ünï {{x}} " + odd.Jobs[i].ID
		odd.Jobs[i].Name = strings.Repeat("name\n", 80)
		odd.Jobs[i].Prompt, odd.Jobs[i].Clipped = strings.Repeat("ünï \x00{{form.x}}", 2000), false
	}
	odd.Failures = append([]top.JobFailure(nil), full.Failures...)
	for i := range odd.Failures {
		odd.Failures[i].Error = strings.Repeat("ünï \x00{{form.x}}\n", 400)
		odd.Failures[i].Note, odd.Failures[i].Name = odd.Failures[i].Error, odd.Failures[i].Error
	}
	for what, s := range map[string]top.Snapshot{"full": full, "empty": {Time: time.Now()}, "private": private, "odd": odd} {
		out := map[string]any{}
		for _, v := range TileViews {
			t.Run(what+"/"+v.Name, func(t *testing.T) {
				tile, n := drawn(t, v.Name, map[string]any{"turn": id, "job": "job-a", "failure": "0a11b2c3"}, s)
				out[v.Name] = map[string]any{"title": tile.Title, "detail": tile.Detail, "column": tile.Column, "root": n}
			})
		}
		if what != "full" {
			continue
		}
		got, _ := json.MarshalIndent(out, "", " ")
		path := filepath.Join("testdata", "tiles.json")
		if *update {
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("tiles changed; look at them and run with -update\n%s", got)
		}
	}
}

func TestTurnSheet(t *testing.T) {
	s := sample()
	text := func(id string, s top.Snapshot) string {
		_, n := drawn(t, TurnView, map[string]any{"turn": id}, s)
		raw, _ := json.Marshal(n)
		return string(raw)
	}
	if got := text(TurnRef(s.Turns[0]), s); !strings.Contains(got, `"tool":"stop_turn"`) || !strings.Contains(got, `"confirm"`) {
		t.Errorf("a running turn has no stop button that asks: %s", got)
	}
	if got := text(TurnRef(s.Finished[0]), s); strings.Contains(got, "stop_turn") {
		t.Error("a finished turn has a stop button")
	}
	if got := text("gone", s); !strings.Contains(got, "no longer kept") {
		t.Errorf("gone turn: %s", got)
	}
	secret := s.Turns[0]
	secret.Private, secret.Request = true, "SECRET"
	s.Turns = []top.Turn{secret}
	for _, v := range []string{TurnView, "running"} {
		_, n := drawn(t, v, map[string]any{"turn": TurnRef(secret)}, s)
		if raw, _ := json.Marshal(n); strings.Contains(string(raw), "SECRET") {
			t.Errorf("%s shows another member's request", v)
		}
	}
}

func TestJobSheet(t *testing.T) {
	s := sample()
	s.Jobs[1].Clipped, s.Jobs[1].Prompt = false, samplePrompt
	sheet := func(id string) string {
		_, n := drawn(t, JobView, map[string]any{"job": id}, s)
		raw, _ := json.Marshal(n)
		return string(raw)
	}
	for id, c := range map[string]struct{ has, hasNot []string }{
		"job-a":                {[]string{RunJobTool, PauseJobTool, ChangeJobTool, RemoveJobTool, "edit-prompt", "{{form.prompt}}", `"rev":"r2"`, `"value":"default"`}, []string{StopJobTool}},
		"system-tile":          {[]string{StopJobTool}, []string{RunJobTool}},
		"copy":                 {[]string{"{{form.schedule}}", PauseJobTool, RemoveJobTool, "/opt/acme/copy"}, []string{RunJobTool, StopJobTool, "form.model", "edit-prompt"}},
		"agent_heartbeat_main": {[]string{"{{form.model}}"}, []string{"form.name", "edit-prompt"}},
		"old":                  {[]string{"Resume"}, nil},
		"gone":                 {[]string{"not there any more"}, []string{RemoveJobTool}},
	} {
		got := sheet(id)
		for _, w := range c.has {
			if !strings.Contains(got, w) {
				t.Errorf("%s: no %s", id, w)
			}
		}
		for _, w := range c.hasNot {
			if strings.Contains(got, w) {
				t.Errorf("%s: has %s", id, w)
			}
		}
	}
	// More models than a choice holds make it a text field.
	for i := range 10 {
		s.JobModels = append(s.JobModels, strings.Repeat("m", i+1))
	}
	if got := sheet("job-a"); !strings.Contains(got, "{{form.model}}") || strings.Contains(got, `"options"`) {
		t.Error("many models: no text field")
	}
	// A prompt no form holds is left to the terminal.
	s.Jobs[1].Prompt = strings.Repeat("x", 10_001)
	if got := sheet("job-a"); strings.Contains(got, "edit-prompt") || !strings.Contains(got, ChangeJobTool) {
		t.Error("too long a prompt is offered in a form")
	}
}
