package entities

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestValidID(t *testing.T) {
	good := []string{"light.kitchen_ceiling", "alarm_control_panel.house", "sensor.a1", "x.0"}
	bad := []string{"", "light", "light.", ".x", "Light.kitchen", "light.Kitchen", "light.kitchen-ceiling",
		"light.kitchen.ceiling", "li9ht.x", "light .x", "light." + strings.Repeat("a", 91)}
	for _, id := range good {
		if !ValidID(id) {
			t.Errorf("%q should be valid", id)
		}
	}
	for _, id := range bad {
		if ValidID(id) {
			t.Errorf("%q should be invalid", id)
		}
	}
	if !ValidID("light." + strings.Repeat("a", 90)) {
		t.Error("96 bytes should be valid")
	}
}

func TestEntityGoldenJSON(t *testing.T) {
	ts := time.Date(2026, 1, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))
	cases := []struct {
		name string
		e    Entity
		want string
	}{
		{"light", Entity{
			ID: "light.kitchen_ceiling", Domain: "light", Name: "Kitchen ceiling", Area: "Kitchen", Device: "Kitchen ceiling",
			State: "on", Attributes: map[string]any{"color_temp_k": 3000.0, "brightness": 62.0},
			Capabilities: []string{"brightness", "color_temp", "on_off"}, Available: true, Controllable: true,
			Tier: TierDirect, UpdatedAt: ts, Identity: "zigbee:0x1",
		}, `{"id":"light.kitchen_ceiling","domain":"light","name":"Kitchen ceiling","area":"Kitchen","state":"on","attributes":{"brightness":62,"color_temp_k":3000},"capabilities":["brightness","color_temp","on_off"],"available":true,"controllable":true,"tier":"direct","ts":"2026-01-01T09:00:00Z"}`},
		{"cover", Entity{
			ID: "cover.garage_door", Domain: "cover", Name: "Garage door", State: "closed",
			Attributes: map[string]any{"position": 0.0}, Capabilities: []string{"position", "stop"},
			Available: true, Controllable: true, Tier: TierConfirm, UpdatedAt: ts,
		}, `{"id":"cover.garage_door","domain":"cover","name":"Garage door","state":"closed","attributes":{"position":0},"capabilities":["position","stop"],"available":true,"controllable":true,"tier":"confirm","ts":"2026-01-01T09:00:00Z"}`},
		{"sensor", Entity{
			ID: "sensor.water_flow", Domain: "sensor", Name: "Water flow", State: "3.5",
			Attributes: map[string]any{"unit": "L/min", "device_class": "volume_flow_rate"},
			Available:  true, Tier: TierDirect, UpdatedAt: ts,
		}, `{"id":"sensor.water_flow","domain":"sensor","name":"Water flow","state":"3.5","attributes":{"device_class":"volume_flow_rate","unit":"L/min"},"available":true,"controllable":false,"tier":"direct","ts":"2026-01-01T09:00:00Z"}`},
		{"placeholder", Placeholder("climate.hallway"),
			`{"id":"climate.hallway","domain":"climate","name":"","state":"unknown","available":false,"controllable":false,"tier":"direct"}`},
		{"history", Entity{ID: "sensor.desk_plug_power", Domain: "sensor", State: "12", Available: true, History: []float64{10, 11.5, 12}},
			`{"id":"sensor.desk_plug_power","domain":"sensor","name":"","state":"12","available":true,"controllable":false,"tier":"direct","history":[10,11.5,12]}`},
		{"empty history and area omitted", Entity{ID: "sensor.desk_plug_power", Domain: "sensor", State: "12", History: []float64{}},
			`{"id":"sensor.desk_plug_power","domain":"sensor","name":"","state":"12","available":false,"controllable":false,"tier":"direct"}`},
		{"empty attributes omitted", Entity{ID: "switch.desk_lamp", Domain: "switch", State: "off", Attributes: map[string]any{}, Capabilities: []string{}},
			`{"id":"switch.desk_lamp","domain":"switch","name":"","state":"off","available":false,"controllable":false,"tier":"direct"}`},
	}
	for _, c := range cases {
		if got := jsonOf(t, c.e); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func TestSanitize(t *testing.T) {
	attrs := map[string]any{
		"ok": "x", "num": 3, "f32": float32(1.5), "nan": math.NaN(), "inf": math.Inf(1),
		"nested": map[string]any{"a": 1}, "list": []any{1}, "Bad-Key": 1, strings.Repeat("k", 41): 1,
		"long": strings.Repeat("é", 300), "flag": true,
	}
	for i := 0; i < 40; i++ {
		attrs["z"+strings.Repeat("z", i%5)+string(rune('a'+i%26))] = 1.0
	}
	e, ok := sanitize(Entity{
		ID: "light.x", Domain: "spoofed", Name: "  Bad\x00name\u0007 " + strings.Repeat("n", 100) + "\xff",
		State: "", Attributes: attrs, Capabilities: []string{"on_off", "fly", "on_off", "brightness"},
	})
	if !ok {
		t.Fatal("valid id refused")
	}
	if e.Domain != "light" || e.State != StateUnknown {
		t.Errorf("domain %q state %q", e.Domain, e.State)
	}
	if strings.ContainsAny(e.Name, "\x00\u0007") || len([]rune(e.Name)) > maxNameRunes || !strings.HasPrefix(e.Name, "Badname") {
		t.Errorf("name %q", e.Name)
	}
	if len(e.Attributes) > maxAttributes {
		t.Errorf("%d attributes", len(e.Attributes))
	}
	for _, k := range []string{"nan", "inf", "nested", "list", "Bad-Key"} {
		if _, ok := e.Attributes[k]; ok {
			t.Errorf("%s kept", k)
		}
	}
	if e.Attributes["num"] != 3.0 || e.Attributes["f32"] != 1.5 || e.Attributes["flag"] != true {
		t.Errorf("scalars: %v", e.Attributes)
	}
	if l := e.Attributes["long"].(string); len([]rune(l)) != maxAttrStringRunes {
		t.Errorf("long string not clipped: %d", len([]rune(l)))
	}
	if strings.Join(e.Capabilities, ",") != "brightness,on_off" {
		t.Errorf("caps %v", e.Capabilities)
	}
	if _, ok := sanitize(Entity{ID: "Light.X"}); ok {
		t.Error("bad id accepted")
	}
	// The same oversized map always keeps the same keys.
	e2, _ := sanitize(Entity{ID: "light.x", Attributes: attrs})
	if !sameView(Entity{ID: "light.x", Attributes: e.Attributes}, Entity{ID: "light.x", Attributes: e2.Attributes}) {
		t.Error("attribute cap is not deterministic")
	}
}

func TestCleanTextAndLists(t *testing.T) {
	cases := map[string]string{
		"  a \t\n b  ":            "a b",
		"zero\u200bwidth":         "zerowidth",
		"bidi\u202Eevil\u202C":    "bidievil",
		"isolate\u2066x\u2069":    "isolatex",
		"line\u2028para\u2029end": "line para end",
		"nbsp\u00a0\u00a0run":     "nbsp run",
		"bom\ufeff":               "bom",
		"ctl\x00\x1b[31mred":      "ctl[31mred",
		"ok name":                 "ok name",
		"\u200b \u200b":           "",
	}
	for in, want := range cases {
		if got := cleanText(in, 80); got != want {
			t.Errorf("cleanText(%q) = %q want %q", in, got, want)
		}
	}
	if got := cleanText("ab cd", 3); got != "ab" {
		t.Errorf("clip at a space: %q", got)
	}
	e, _ := sanitize(Entity{ID: "climate.a", Attributes: map[string]any{
		"hvac_modes": []any{"heat", "", "cool", strings.Repeat("x", 30), "a", "b", "c", "d", "e", "f"},
		"mixed":      []any{"heat", 1},
		"strs":       []string{"off\u200b"},
		"empty":      []string{},
	}})
	modes := e.Attributes["hvac_modes"].([]string)
	if len(modes) != maxListItems || modes[2] != strings.Repeat("x", maxListItemRunes) || modes[1] != "cool" {
		t.Errorf("list %q", modes)
	}
	if _, ok := e.Attributes["mixed"]; ok {
		t.Error("list with a non-string kept")
	}
	if _, ok := e.Attributes["empty"]; ok {
		t.Error("empty list kept")
	}
	if e.Attributes["strs"].([]string)[0] != "off" {
		t.Errorf("list items not cleaned: %v", e.Attributes["strs"])
	}
	if !strings.Contains(jsonOf(t, e), `"hvac_modes":["heat","cool",`) {
		t.Errorf("JSON %s", jsonOf(t, e))
	}
	if attrEqual([]string{"a"}, "a") || !attrEqual([]string{"a"}, []string{"a"}) || attrEqual([]string{"a"}, []string{"b"}) {
		t.Error("attrEqual")
	}
}
