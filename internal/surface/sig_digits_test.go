package surface

import (
	"context"
	"strings"
	"testing"
)

// `sig_digits` is a whole number from 1 to 15 on metric, gauge, spark and
// entity, and nowhere else.
func TestSigDigitsValidation(t *testing.T) {
	for _, tc := range []struct {
		name, node, err string
	}{
		{"metric", `{"type":"metric","label":"Flow","value":"1.2345","sig_digits":3}`, ""},
		{"metric with source", `{"type":"metric","label":"Flow","sig_digits":3,"source":{"entity":"sensor.water_flow"}}`, ""},
		{"gauge", `{"type":"gauge","value":17.4375,"sig_digits":3}`, ""},
		{"gauge with source", `{"type":"gauge","sig_digits":2,"source":{"entity":"climate.hallway","attribute":"temperature"}}`, ""},
		{"spark", `{"type":"spark","values":[1,2],"sig_digits":4}`, ""},
		{"spark with source", `{"type":"spark","sig_digits":4,"source":{"entity":"sensor.desk_plug_power"}}`, ""},
		{"entity", `{"type":"entity","entity":"sensor.attic_temperature","sig_digits":3}`, ""},
		{"lowest", `{"type":"metric","label":"x","value":"1","sig_digits":1}`, ""},
		{"highest", `{"type":"metric","label":"x","value":"1","sig_digits":15}`, ""},
		{"whole float", `{"type":"metric","label":"x","value":"1","sig_digits":3.0}`, ""},
		{"absent is unchanged", `{"type":"metric","label":"x","value":"1"}`, ""},

		{"zero", `{"type":"metric","label":"x","value":"1","sig_digits":0}`, "root.sig_digits"},
		{"negative", `{"type":"gauge","value":1,"sig_digits":-2}`, "root.sig_digits"},
		{"sixteen", `{"type":"spark","values":[1],"sig_digits":16}`, "root.sig_digits"},
		{"fraction", `{"type":"metric","label":"x","value":"1","sig_digits":2.5}`, "root.sig_digits"},
		{"string", `{"type":"metric","label":"x","value":"1","sig_digits":"3"}`, "root.sig_digits"},
		{"bool", `{"type":"gauge","value":1,"sig_digits":true}`, "root.sig_digits"},
		{"null", `{"type":"entity","entity":"sensor.a","sig_digits":null}`, "root.sig_digits"},
		{"array", `{"type":"spark","values":[1],"sig_digits":[3]}`, "root.sig_digits"},
		{"entity fraction", `{"type":"entity","entity":"sensor.a","sig_digits":1.5}`, "root.sig_digits"},
		{"not on progress", `{"type":"progress","value":0.5,"sig_digits":3}`, "root.sig_digits"},
		{"not on text", `{"type":"text","value":"1.2345","sig_digits":3}`, "root.sig_digits"},
		{"not in source", `{"type":"metric","label":"x","source":{"entity":"sensor.a","sig_digits":3}}`, "root.source.sig_digits"},
	} {
		_, err := Validate(mustNode(t, tc.node), DefaultLimits())
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.err)):
			t.Errorf("%s: err = %v, want one at %s", tc.name, err, tc.err)
		}
	}
}

// The message names the range, so the model can repair its own scene.
func TestSigDigitsMessage(t *testing.T) {
	_, err := Validate(mustNode(t, `{"type":"metric","label":"x","value":"1","sig_digits":2.5}`), DefaultLimits())
	if err == nil || err.Error() != "root.sig_digits: must be a whole number from 1 to 15" {
		t.Fatalf("err = %v", err)
	}
}

func TestDescribeSigDigits(t *testing.T) {
	for _, typ := range []string{"metric", "gauge", "spark", "entity"} {
		d := Describe([]string{typ}, "")
		for _, want := range []string{"sig_digits=integer 1-15", "`sig_digits` N"} {
			if !strings.Contains(d, want) {
				t.Errorf("Describe(%s) lacks %q:\n%s", typ, want, d)
			}
		}
	}
	if d := Describe([]string{"progress"}, ""); strings.Contains(d, "sig_digits") {
		t.Errorf("progress describes sig_digits:\n%s", d)
	}
	if d := Describe(nil, "home"); !strings.Contains(d, "`sig_digits`") {
		t.Errorf("guide home lacks sig_digits:\n%s", d)
	}
}

// The property stays on the node through the paths that write a tile
// again: a data patch, a saved view shown under another id, and the copy a
// household member is shown. Each validates the scene again.
func TestSigDigitsSurvivesPatchesViewsAndSharing(t *testing.T) {
	root := func() Node {
		return Node{"type": "stack", "children": []interface{}{
			Node{"type": "metric", "id": "now", "label": "Now", "value": "1.2345", "sig_digits": float64(3)},
			Node{"type": "gauge", "id": "dial", "sig_digits": float64(2),
				"source": map[string]interface{}{"entity": "sensor.guest_temp"}},
			Node{"type": "entity", "id": "row", "entity": "sensor.guest_temp", "sig_digits": float64(4)},
		}}
	}
	hub, _, _ := newViewsHub(t)
	w := &Widget{ID: "water", Title: "Water", Root: root(), Fields: []Field{{ID: "now"}}}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
		t.Fatal(err)
	}

	// A data patch keeps it, may change it, and may not break it.
	patch := func(props map[string]interface{}) error {
		_, _, err := hub.PatchHomeData(context.Background(), "water", map[string]interface{}{"now": props})
		return err
	}
	if err := patch(map[string]interface{}{"value": "7.6543"}); err != nil {
		t.Fatal(err)
	}
	got, _ := hub.HomeWidget("water")
	if now := findNode(got.Root, "now"); now["value"] != "7.6543" || now["sig_digits"] != float64(3) {
		t.Fatalf("after a value patch: %+v", now)
	}
	if err := patch(map[string]interface{}{"sig_digits": float64(5)}); err != nil {
		t.Fatal(err)
	}
	if err := patch(map[string]interface{}{"sig_digits": 2.5}); err == nil || !strings.Contains(err.Error(), "sig_digits") {
		t.Fatalf("a fraction was patched in: %v", err)
	}
	got, _ = hub.HomeWidget("water")
	if now := findNode(got.Root, "now"); now["sig_digits"] != float64(5) {
		t.Fatalf("after a refused patch: %+v", now)
	}

	// A saved view carries it to the copy it shows.
	if _, _, err := hub.SaveTileView("water", ViewInput{Name: "water"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := hub.ShowTileView(context.Background(), "water", TileTarget{ID: "water-2"}, nil); err != nil {
		t.Fatal(err)
	}
	shown, _ := hub.HomeWidget("water-2")
	if findNode(shown.Root, "now")["sig_digits"] != float64(5) || findNode(shown.Root, "dial")["sig_digits"] != float64(2) ||
		findNode(shown.Root, "row")["sig_digits"] != float64(4) {
		t.Fatalf("shown view = %+v", shown.Root)
	}

	// A member's copy keeps it on the nodes they may see, and validates.
	member := ViewForMember(root(), grantsGuest)
	if _, err := Validate(member, DefaultLimits()); err != nil {
		t.Fatalf("member copy does not validate: %v", err)
	}
	if findNode(member, "dial")["sig_digits"] != float64(2) || findNode(member, "row")["sig_digits"] != float64(4) {
		t.Fatalf("member copy = %+v", member)
	}
}
