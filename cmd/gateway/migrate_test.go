package main

import (
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/installinv"
)

func TestMigrateTarget(t *testing.T) {
	from := migrateLayout{Install: "/srv/app", Data: "/var/lib/app", Workspace: "/srv/app/workspace"}
	got, err := migrateTarget("container", from, "", "", "")
	if err != nil || got != (migrateLayout{Install: "/etc/conduit", Data: "/data", Workspace: "/workspace"}) {
		t.Errorf("container: %+v %v", got, err)
	}
	if _, err := migrateTarget("container", from, "/x", "", ""); err == nil {
		t.Error("container layout takes no directories")
	}
	for _, args := range [][3]string{{"", "", ""}, {"/srv/b", "", ""}, {"relative", "/d", ""}} {
		if _, err := migrateTarget("clone", from, args[0], args[1], args[2]); err == nil {
			t.Errorf("clone %v should be refused", args)
		}
	}
	got, err = migrateTarget("clone", from, "/srv/b", "/var/lib/b", "")
	if err != nil || got.Workspace != "/srv/b/workspace" || got.Data != "/var/lib/b" {
		t.Errorf("clone: %+v %v", got, err)
	}
	got, err = migrateTarget("host", from, "", "", "")
	if err != nil || got != from {
		t.Errorf("host: %+v %v", got, err)
	}
}

func TestBuildMigrateReport(t *testing.T) {
	from := migrateLayout{Install: "/srv/app", Data: "/var/lib/app", Workspace: "/srv/app/workspace"}
	cfg := &config.Config{Port: 19999, Channels: []config.ChannelConfig{{Name: "tg", Type: "telegram", Enabled: true}}}
	paths := []configPathValue{
		{"database.path", "/srv/app/gateway.db"},
		{"workspace.context_dir", "/srv/app/workspace"},
		{"data_dir", "/var/lib/app"},
		{"secrets_file", "/srv/app/.secrets"},
		{"tools.x.script_path", "/srv/app/bin/tool"},
		{"remote.key_file", "/opt/keys/id"},
		{"tools.sandbox.allowed_paths", "/tmp"},
	}
	creds := map[string]bool{"/srv/app/.secrets": true}
	inv := &installinv.Report{Entries: []installinv.Entry{
		{Path: "/srv/app/bin/tool", Root: "install", Class: installinv.ClassReferenced, Reason: "named by cron_jobs.json", Files: 1, Bytes: 10},
		{Path: "/srv/app/checkout", Root: "install", Class: installinv.ClassUnknown, Files: 5, Bytes: 500},
		{Path: "/srv/app/old.tar.gz", Root: "install", Class: installinv.ClassCruft, Files: 1, Bytes: 7},
		{Path: "/srv/app/gateway.db", Root: "install", Class: installinv.ClassOwned, Files: 1, Bytes: 9},
		{Path: "/srv/app/workspace/notes", Root: "workspace", Class: installinv.ClassUnknown, Files: 1, Bytes: 3},
	}}
	opts := installinv.Options{
		Databases: []string{"/srv/app/gateway.db"}, Home: "/home/svc",
		Sources: []installinv.Source{
			{Name: "cron_jobs.json", Text: "/srv/app/bin/tool /srv/app/workspace/scripts/a.sh /home/svc/x /var/lib/app/logs/y"},
			{Name: "MEMORY.md", Text: "/srv/app/bin/tool", Weak: true},
		},
	}

	target, _ := migrateTarget("container", from, "", "", "")
	r := buildMigrateReport("container", from, target, cfg, paths, creds, inv, opts)
	byKey := map[string]migratePath{}
	for _, p := range r.Paths {
		byKey[p.Key] = p
	}
	for key, to := range map[string]string{
		"database.path": "/data/gateway.db", "workspace.context_dir": "/workspace", "data_dir": "/data",
		"secrets_file": "/data/.secrets", "tools.x.script_path": "", "remote.key_file": "",
	} {
		if p, ok := byKey[key]; !ok || p.To != to {
			t.Errorf("%s: %+v, want to %q", key, p, to)
		}
	}
	if _, ok := byKey["tools.sandbox.allowed_paths"]; ok {
		t.Error("/tmp needs no change")
	}
	refs := map[string]int{}
	for _, ref := range r.Refs {
		if ref.Source != "cron_jobs.json" {
			t.Errorf("weak source counted: %+v", ref)
		}
		refs[ref.Root] = ref.Count
	}
	if refs["the install directory"] != 1 || refs["the workspace"] != 1 || refs["the data directory"] != 1 || refs["the service user's home"] != 1 {
		t.Errorf("refs %v", refs)
	}
	if len(r.Left) != 2 || r.Left[0].Path != "/srv/app/bin/tool" || r.LeftBytes != 510 || r.CruftSize != 7 {
		t.Errorf("left %+v bytes %d cruft %d", r.Left, r.LeftBytes, r.CruftSize)
	}
	if len(r.Collisions) != 2 || !strings.Contains(r.Collisions[0], "Telegram") {
		t.Errorf("collisions %v", r.Collisions)
	}

	target, err := migrateTarget("clone", from, "/srv/b", "/var/lib/b", "")
	if err != nil {
		t.Fatal(err)
	}
	r = buildMigrateReport("clone", from, target, cfg, paths, creds, inv, opts)
	byKey = map[string]migratePath{}
	for _, p := range r.Paths {
		byKey[p.Key] = p
	}
	if byKey["database.path"].To != "/srv/b/gateway.db" || byKey["remote.key_file"].To != "/opt/keys/id" || byKey["tools.x.script_path"].To != "/srv/b/bin/tool" {
		t.Errorf("clone paths %+v", byKey)
	}
	if !strings.Contains(strings.Join(r.Collisions, "\n"), "port 19999") {
		t.Errorf("clone collisions %v", r.Collisions)
	}
	for _, ref := range r.Refs {
		if ref.Root == "the service user's home" {
			t.Error("a clone keeps the home directory")
		}
	}
}
