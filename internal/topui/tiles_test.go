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
	for what, s := range map[string]top.Snapshot{"full": full, "empty": {Time: time.Now()}, "private": private, "odd": odd} {
		out := map[string]any{}
		for _, v := range TileViews {
			t.Run(what+"/"+v.Name, func(t *testing.T) {
				tile, n := drawn(t, v.Name, map[string]any{"turn": id}, s)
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
