package main

import (
	"bytes"
	"strings"
	"testing"

	"conduit/internal/datadir"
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
	out, err := run("grant", "ana", "--entity", "light.guest_room", "--area", "Guest room", "--max-tier", "confirm")
	if err != nil || !strings.Contains(out, "light.guest_room") || !strings.Contains(out, "max tier: confirm") {
		t.Fatalf("grant: %q %v", out, err)
	}
	if _, err := run("grant", "ana", "--max-tier", "locked"); err == nil {
		t.Fatal("max tier locked accepted")
	}
	if out, _ := run("list"); !strings.Contains(out, "HOME") || !strings.Contains(out, "on, 1 entities, 1 areas") {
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
