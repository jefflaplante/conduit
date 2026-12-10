package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"conduit/internal/datadir"
	"conduit/internal/entities"
	"conduit/internal/members"
)

// Phase 4: home is off by default, `set --home` flips it, grants are
// default deny and refuse locks, alarms, scenes and scripts, and a guest
// is added without memory.
func TestMemberCLI_Home(t *testing.T) {
	root := t.TempDir()
	t.Setenv(datadir.EnvVar, root)
	oldCfg := cfgFile
	cfgFile = ""
	t.Cleanup(func() { cfgFile = oldCfg })
	run := func(args ...string) (string, error) {
		cmd := MemberRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	get := func(id string) members.Member {
		f, err := members.Load(members.Path(root))
		if err != nil {
			t.Fatal(err)
		}
		m, _ := f.Get(id)
		return m
	}
	if out, err := run("add", "ana"); err != nil || get("m_ana").HomeOn() || !strings.Contains(out, "home off") {
		t.Fatalf("add: home on by default: %q %v", out, err)
	}
	if out, err := run("set", "ana", "--home", "on"); err != nil || !get("m_ana").HomeOn() || !strings.Contains(out, "No devices are granted") {
		t.Fatalf("set --home on: %q %v", out, err)
	}
	for _, bad := range []string{"lock.front_door", "alarm_control_panel.house", "scene.movie", "script.goodnight"} {
		if _, err := run("grant", "ana", "--entity", bad); err == nil {
			t.Errorf("granted %s", bad)
		}
	}
	if get("m_ana").Grants() != nil {
		t.Fatal("a refused grant was saved")
	}
	// Without a device index an area must be given by id, and is not
	// checked.
	if _, err := run("grant", "ana", "--area", "Guest room"); err == nil {
		t.Fatal("an area name was accepted without a device index")
	}
	out, err := run("grant", "ana", "--entity", "light.guest_room", "--area", "guest_room", "--max-tier", "confirm")
	if err != nil || !strings.Contains(out, "light.guest_room") || !strings.Contains(out, "max tier: confirm") || !strings.Contains(out, "not checked") {
		t.Fatalf("grant: %q %v", out, err)
	}
	// With the gateway's device index: names resolve to ids exactly, ids
	// that match nothing are warned about, and grants shows what is
	// covered now.
	if err := members.WriteHomeIndex(root, members.BuildHomeIndex([]entities.Entity{
		{ID: "light.guest_room", Domain: "light", Tier: entities.TierDirect},
		{ID: "light.reading", Domain: "light", Tier: entities.TierDirect, AreaID: "guest_room", Area: "Guest room"},
		{ID: "switch.heater", Domain: "switch", Tier: entities.TierDirect, AreaID: "guest_room", Area: "Guest room"},
		{ID: "switch.door_relay", Domain: "switch", Tier: entities.TierDirect, AreaID: "guest_room", Area: "Guest room"},
		{ID: "cover.garage", Domain: "cover", Tier: entities.TierConfirm, AreaID: "attic", Area: "Attic", DeviceClass: "garage"},
		{ID: "climate.attic", Domain: "climate", Tier: entities.TierConfirm, AreaID: "attic", Area: "Attic"},
		{ID: "fan.attic", Domain: "fan", Tier: entities.TierDirect, AreaID: "attic", Area: "Attic"},
	}, time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := run("grant", "ana", "--area", "guest room"); err == nil {
		t.Fatal("a case-folded area name was accepted")
	}
	out, err = run("grant", "ana", "--area", "Attic", "--entity", "light.nowhere", "--deny-entity", "switch.door_relay", "--max-tier", "direct")
	if err != nil || !strings.Contains(out, "light.nowhere matches no current device") {
		t.Fatalf("grant with index: %q %v", out, err)
	}
	if g := get("m_ana").Grants(); g == nil || strings.Join(g.Areas, ",") != "attic,guest_room" || strings.Join(g.Deny, ",") != "switch.door_relay" {
		t.Fatalf("stored = %+v", g)
	}
	out, err = run("grants", "ana")
	for _, want := range []string{
		"denied:   switch.door_relay",
		"light.guest_room\tlight\tdirect\tcovered (entity)",
		"light.reading\tlight\tdirect\tcovered (area guest_room)",
		"switch.heater\tswitch\tdirect\tcovered (area guest_room)",
		"switch.door_relay\tswitch\tdirect\tnot covered: denied",
		"cover.garage\tcover\tconfirm\tnot covered: tier",
		"climate.attic\tclimate\tconfirm\tnot covered: tier",
		"fan.attic\tfan\tdirect\tcovered (area attic)",
		"the grant of entity light.nowhere matches no current device",
	} {
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("grants lacks %q: %q %v", want, out, err)
		}
	}
	// With max_tier confirm the thermostat is covered and the garage door
	// is still not (security), until granted by id.
	if _, err := run("grant", "ana", "--max-tier", "confirm"); err != nil {
		t.Fatal(err)
	}
	out, _ = run("grants", "ana")
	if !strings.Contains(out, "climate.attic\tclimate\tconfirm\tcovered (area attic)") || !strings.Contains(out, "cover.garage\tcover\tconfirm\tnot covered: security") {
		t.Fatalf("max tier confirm: %q", out)
	}
	if _, err := run("grant", "ana", "--entity", "cover.garage"); err != nil {
		t.Fatal(err)
	}
	if out, _ = run("grants", "ana"); !strings.Contains(out, "cover.garage\tcover\tconfirm\tcovered (entity)") {
		t.Fatalf("garage by id: %q", out)
	}
	if _, err := run("ungrant", "ana", "--undeny-entity", "switch.door_relay"); err != nil {
		t.Fatal(err)
	}
	if out, _ = run("grants", "ana"); !strings.Contains(out, "switch.door_relay\tswitch\tdirect\tcovered (area guest_room)") {
		t.Fatalf("after undeny: %q", out)
	}
	if out, _ := run("list"); !strings.Contains(out, "HOME") || !strings.Contains(out, "on, 3 entities, 2 areas") {
		t.Fatalf("list = %q", out)
	}
	if out, err := run("ungrant", "ana", "--all"); err != nil || get("m_ana").Grants() != nil || !strings.Contains(out, "no devices granted") {
		t.Fatalf("ungrant --all: %q %v", out, err)
	}
	if _, err := run("ungrant", "ana"); err == nil {
		t.Fatal("ungrant without a selection accepted")
	}
	if _, err := run("add", "visitor", "--kind", "guest", "--expires-in", "48h"); err != nil {
		t.Fatal(err)
	}
	if m := get("m_visitor"); m.Limits.Memory || m.MemoryOn() {
		t.Fatal("guest added with memory")
	}
	if _, err := run("set", "visitor", "--memory", "on"); err == nil {
		t.Fatal("guest memory turned on")
	}
	if out, err := run("grants", "visitor"); err != nil || !strings.Contains(out, "home off") {
		t.Fatalf("grants: %q %v", out, err)
	}
}
