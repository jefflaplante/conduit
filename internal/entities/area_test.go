package entities

import (
	"encoding/json"
	"strings"
	"testing"
)

// A mapping's area reaches the entity, cleaned like a name; without one
// the entry carries no "area" key at all.
func TestMappingArea(t *testing.T) {
	reg := newReg(t, RegistryOptions{})
	_, err := NewMappings("", []MappingConfig{
		{ID: "sensor.water_flow", Name: "Water flow", Area: "  Kitchen\u202e\x00  ", Topic: "home/water"},
		{ID: "sensor.water_temp", Name: "Water temperature", Topic: "home/temp"},
	}, reg, 0, nil)
	must(t, err)
	if a := mustGet(t, reg, "sensor.water_flow").Area; a != "Kitchen" {
		t.Fatalf("area %q", a)
	}
	b, err := json.Marshal(mustGet(t, reg, "sensor.water_temp"))
	must(t, err)
	if strings.Contains(string(b), "area") {
		t.Fatalf("empty area marshaled: %s", b)
	}
}

// Areas are untrusted text: bounded and stripped of controls; a rename is
// a change subscribers are told about.
func TestAreaCleanedAndRenameIsAChange(t *testing.T) {
	src := &fakeSource{name: "a"}
	r := newTestRegistry(t, RegistryOptions{}, src)
	rec := recordBatches(t, r)
	must(t, r.Apply("a", []Entity{{ID: "climate.hallway", Name: "Hallway", Area: "Ki\ntchen " + strings.Repeat("x", 200)}}, nil))
	e := mustGet(t, r, "climate.hallway")
	if strings.ContainsAny(e.Area, "\n") || len([]rune(e.Area)) != maxNameRunes {
		t.Fatalf("area %q", e.Area)
	}
	n := len(rec.all())
	must(t, r.Apply("a", []Entity{{ID: "climate.hallway", Name: "Hallway", Area: "Hall"}}, nil))
	got := rec.all()
	if len(got) != n+1 || got[n][0].Area != "Hall" {
		t.Fatalf("rename not delivered: %v", got)
	}
}
