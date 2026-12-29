package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/members"
)

func TestMemberCLI_Plugins(t *testing.T) {
	cfg := strings.Replace(memberLimitsConfig, `"port": 18789,`, `"port": 18789,
  "plugins": {"entries": [
    {"name": "fuel", "path": "/x/fuel", "private_data": true, "members": "own", "member_consent": true},
    {"name": "journal", "path": "/x/journal", "private_data": true, "members": "own"},
    {"name": "weather", "path": "/x/weather", "members": "shared", "member_tools": ["now", "week"]},
    {"name": "private", "path": "/x/private"}
  ]},`, 1)
	root, run := memberCLI(t, cfg)
	for _, a := range [][]string{{"add", "alice"}, {"add", "gus", "--kind", "guest", "--expires-in", "72h"}} {
		if out, err := run(a...); err != nil {
			t.Fatalf("%s %v", out, err)
		}
	}
	if out, _ := run("list"); !strings.Contains(out, "PLUGINS") || !strings.Contains(out, "none") {
		t.Errorf("list: %s", out)
	}
	out, err := run("set", "alice", "--plugins", "fuel, journal,weather,fuel")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"you cannot accept it for them", "journal: a copy of their own", "weather: shared, they use now, week on your data"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if got := strings.Join(limitsOf(t, root, "m_alice").Plugins, ","); got != "fuel,journal,weather" {
		t.Errorf("stored %q", got)
	}
	if out, _ := run("list"); !strings.Contains(out, "fuel,journal,weather") {
		t.Errorf("list: %s", out)
	}
	if out, _ := run("show", "alice"); !strings.Contains(out, "plugins fuel,journal,weather") {
		t.Errorf("show: %s", out)
	}
	if _, err := os.Stat(filepath.Join(root, "members", "m_alice", members.PluginConsentFile)); !os.IsNotExist(err) {
		t.Error("the CLI wrote an answer")
	}
	for name, args := range map[string][]string{
		"closed entry": {"set", "alice", "--plugins", "private"},
		"unknown":      {"set", "alice", "--plugins", "nope"},
		"empty name":   {"set", "alice", "--plugins", "fuel,"},
		"empty":        {"set", "alice", "--plugins", ""},
		"guest":        {"set", "gus", "--plugins", "weather"},
	} {
		if out, err := run(args...); err == nil {
			t.Errorf("%s accepted: %s", name, out)
		}
	}
	if got := strings.Join(limitsOf(t, root, "m_alice").Plugins, ","); got != "fuel,journal,weather" {
		t.Errorf("a refused change was stored: %q", got)
	}
	if out, err := run("set", "alice", "--plugins", "none"); err != nil || !strings.Contains(out, "Nothing was deleted") || len(limitsOf(t, root, "m_alice").Plugins) != 0 {
		t.Errorf("none: %s %v", out, err)
	}
}
