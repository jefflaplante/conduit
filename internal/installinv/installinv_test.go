package installinv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sqliteHead = "SQLite format 3\x00rest of the header"

func write(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// synthetic builds an install directory with a nested workspace and a data
// directory, and returns the options a caller would pass for it.
func synthetic(t *testing.T) (Options, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inst, data, ws := filepath.Join(base, "inst"), filepath.Join(base, "data"), filepath.Join(base, "inst", "workspace")
	cfg := write(t, filepath.Join(inst, "config.json"), "{}")
	db := write(t, filepath.Join(inst, "gateway.db"), sqliteHead)
	write(t, db+"-wal", "w")
	for _, ts := range []string{"20260101-000000", "20260201-000000", "20260301-000000"} {
		write(t, db+".backup."+ts, sqliteHead)
	}
	write(t, filepath.Join(inst, "config.json.old"), "{}")
	write(t, filepath.Join(inst, "config.json.bak"), "{}")
	write(t, filepath.Join(inst, "old", "gateway.db"), sqliteHead)
	write(t, filepath.Join(inst, "other.db-wal"), "x")
	write(t, filepath.Join(inst, "nohup.out"), "x")
	write(t, filepath.Join(inst, "conduit-old"), "\x7fELF and more bytes here")
	write(t, filepath.Join(inst, "conduit-pre-upgrade-20260101-000000", "state", "f"), "x")
	write(t, filepath.Join(inst, "scripts", "flush.sh"), "#!/bin/sh\n"+filepath.Join(inst, "scripts", "helper.sh")+"\n")
	write(t, filepath.Join(inst, "scripts", "helper.sh"), "#!/bin/sh\ncd "+filepath.Join(inst, "tooldir")+"\n")
	write(t, filepath.Join(inst, "scripts", "orphan.sh"), "#!/bin/sh\n")
	write(t, filepath.Join(inst, "tooldir", "a.py"), "a")
	write(t, filepath.Join(inst, "tooldir", "b.py"), "b")
	write(t, filepath.Join(inst, "tooldir2", "a.py"), "a") // must not ride on tooldir
	if err := os.Chmod(write(t, filepath.Join(inst, "api.token"), "x"), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(inst, "tooldir", "gateway.db"), sqliteHead) // a named directory shelters no leftover
	write(t, filepath.Join(inst, "tooldir", "gateway.db-wal"), "w")    // follows its stray database
	for _, d := range []string{filepath.Join(inst, "tooldir", "snapshots"), filepath.Join(ws, "state.lock")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(inst, "sessions.db"), "")
	write(t, filepath.Join(inst, "conduit-backup-20260101T000000Z.tar.gz"), "archive")
	write(t, filepath.Join(inst, "gateway.db.bak-20260101-pre-change"), sqliteHead)
	write(t, filepath.Join(inst, "env.sh"), "x")
	write(t, filepath.Join(inst, "env.sh.old"), "x")
	write(t, filepath.Join(ws, "memory", "log.jsonl"), "l")
	write(t, filepath.Join(ws, "memory", "log.jsonl.bak-20260101"), "l")
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		write(t, filepath.Join(ws, "mixed", name+".txt"), "1")
	}
	write(t, filepath.Join(ws, "mixed", "sub", "deep.txt"), "1")
	write(t, filepath.Join(ws, "mixed", "nohup.out"), "1")
	if err := os.Chmod(write(t, filepath.Join(data, "auth", "cert.pem"), "c"), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws, "SOUL.md"), "soul")
	write(t, filepath.Join(ws, "memory", "2026-01-01.md"), "note")
	write(t, filepath.Join(ws, "scripts", "weather.sh"), "w")
	write(t, filepath.Join(ws, "scripts", "draft.py"), "d")
	write(t, filepath.Join(ws, "scripts", "zombie.py"), "z")
	write(t, filepath.Join(ws, "export.csv"), "c")
	write(t, filepath.Join(ws, "projects", "alpha", ".git", "HEAD"), "ref")
	write(t, filepath.Join(ws, "projects", "alpha", "main.go"), "package main")
	write(t, filepath.Join(ws, "bulk", "one", "a.dat"), "1")
	write(t, filepath.Join(ws, "bulk", "two", "b.dat"), "2")
	if err := os.MkdirAll(filepath.Join(ws, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent", filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(write(t, filepath.Join(data, "auth", "token_secret"), "k"), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(data, "logs", "x.jsonl"), "l")
	write(t, filepath.Join(data, "stray.txt"), "s")

	return Options{
		Roots: []Root{{"install", inst}, {"data", data}, {"workspace", ws}},
		Claims: []Claim{
			{Path: cfg, Class: ClassOwned, Reason: "the config file"},
			{Path: cfg + ".bak", Class: ClassOwned, Reason: "config backup"},
			{Path: db, Class: ClassOwned, Reason: "gateway database"},
			{Path: filepath.Join(data, "auth"), Class: ClassOwned, Reason: "credentials", Secret: true},
			{Path: filepath.Join(data, "logs"), Class: ClassOwned, Reason: "logs"},
			{Path: filepath.Join(ws, "SOUL.md"), Class: ClassWorkspace, Reason: "core context file"},
			{Path: filepath.Join(ws, "memory"), Class: ClassWorkspace, Reason: "memory notes"},
		},
		Sources: []Source{
			{Name: "cron_jobs.json", Text: `[{"command":"` + filepath.Join(inst, "scripts", "flush.sh") + ` --now"}]`},
			{Name: "HEARTBEAT.md", Text: "Run ./scripts/weather.sh hourly."},
			{Name: "TOOLS.md", Text: "I wrote scripts/draft.py, and there is export.csv.", Weak: true},
		},
		ConfigPath:    cfg,
		Databases:     []string{db},
		KeepDBBackups: 2,
	}, base
}

func byRel(t *testing.T, rep *Report) map[string]Entry {
	t.Helper()
	out := map[string]Entry{}
	for _, e := range rep.Entries {
		key := e.Root + ":" + e.Rel
		if _, dup := out[key]; dup {
			t.Fatalf("entry listed twice: %s", key)
		}
		out[key] = e
	}
	return out
}

func TestBuildClassifies(t *testing.T) {
	opts, _ := synthetic(t)
	rep, err := Build(opts, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := byRel(t, rep)
	want := []struct {
		key    string
		class  Class
		reason string // substring
	}{
		{"install:config.json", ClassOwned, "config file"},
		{"install:config.json.bak", ClassOwned, "config backup"},
		{"install:gateway.db", ClassOwned, "gateway database"},
		{"install:gateway.db-wal", ClassOwned, "sidecar of gateway.db"},
		{"install:gateway.db.backup.20260301-000000", ClassOwned, "within keep_backups"},
		{"install:gateway.db.backup.20260201-000000", ClassOwned, "within keep_backups"},
		{"install:gateway.db.backup.20260101-000000", ClassCruft, "beyond keep_backups"},
		{"install:config.json.old", ClassCruft, "copy of the config"},
		{"install:old/gateway.db", ClassCruft, "live database's name"},
		{"install:other.db-wal", ClassCruft, "without its database"},
		{"install:nohup.out", ClassCruft, "nohup"},
		{"install:conduit-old", ClassCruft, "other than the installed one"},
		{"install:conduit-pre-upgrade-20260101-000000", ClassCruft, "pre-upgrade"},
		{"install:scripts/flush.sh", ClassReferenced, "named by cron_jobs.json"},
		{"install:scripts/helper.sh", ClassReferenced, "named by install:scripts/flush.sh"},
		{"install:tooldir/a.py", ClassUnknown, "its directory tooldir/ is named by install:scripts/helper.sh"},
		{"install:tooldir/b.py", ClassUnknown, "its directory tooldir/ is named by"},
		{"install:tooldir/gateway.db", ClassCruft, "live database's name"},
		{"install:tooldir/gateway.db-wal", ClassCruft, "sidecar of a database with a live database's name"},
		{"install:tooldir/snapshots", ClassUnknown, "its directory tooldir/ is named by"},
		{"workspace:state.lock", ClassUnknown, ""},
		{"install:sessions.db", ClassCruft, "empty database file"},
		{"install:conduit-backup-20260101T000000Z.tar.gz", ClassCruft, "backup archive"},
		{"install:gateway.db.bak-20260101-pre-change", ClassCruft, "copy of gateway.db"},
		{"install:env.sh", ClassUnknown, ""},
		{"install:env.sh.old", ClassCruft, "copy of env.sh"},
		{"workspace:memory/log.jsonl", ClassWorkspace, "memory"},
		{"workspace:memory/2026-01-01.md", ClassWorkspace, "memory"},
		{"workspace:memory/log.jsonl.bak-20260101", ClassCruft, "copy of log.jsonl"},
		{"workspace:mixed/*", ClassUnknown, ""},
		{"workspace:mixed/sub", ClassUnknown, ""},
		{"workspace:mixed/nohup.out", ClassCruft, "nohup"},
		{"install:tooldir2", ClassUnknown, ""},
		{"install:scripts/orphan.sh", ClassUnknown, ""},
		{"install:api.token", ClassUnknown, ""},
		{"data:auth", ClassOwned, "credentials"},
		{"data:logs", ClassOwned, "logs"},
		{"data:stray.txt", ClassUnknown, ""},
		{"workspace:SOUL.md", ClassWorkspace, "core"},
		{"workspace:scripts/weather.sh", ClassReferenced, "named by HEARTBEAT.md"},
		{"workspace:scripts/draft.py", ClassUnknown, ""},
		{"workspace:scripts/zombie.py", ClassUnknown, ""},
		{"workspace:export.csv", ClassUnknown, ""},
		{"workspace:projects/alpha", ClassUnknown, ""},
		{"workspace:bulk", ClassUnknown, ""},
		{"workspace:empty", ClassCruft, "empty directory"},
		{"workspace:link", ClassUnknown, ""},
	}
	for _, w := range want {
		e, ok := got[w.key]
		if !ok {
			t.Errorf("%s: not listed", w.key)
			continue
		}
		if e.Class != w.class || !strings.Contains(e.Reason, w.reason) {
			t.Errorf("%s: got %s %q, want %s %q", w.key, e.Class, e.Reason, w.class, w.reason)
		}
		delete(got, w.key)
	}
	for key := range got {
		t.Errorf("unexpected entry %s", key)
	}

	got = byRel(t, rep)
	if e := got["workspace:projects/alpha"]; e.Kind != "git checkout" || e.Files != 2 || !e.Dir {
		t.Errorf("checkout: %+v", e)
	}
	if e := got["workspace:mixed/*"]; e.Files != 12 || e.Dir {
		t.Errorf("grouped files: %+v", e)
	}
	if strings.Contains(strings.Join(rep.Warnings, "\n"), "cert.pem") {
		t.Errorf("a certificate is public by nature: %v", rep.Warnings)
	}
	if e := got["workspace:bulk"]; e.Files != 2 || e.Bytes != 2 {
		t.Errorf("folded directory: %+v", e)
	}
	if e := got["workspace:scripts/draft.py"]; len(e.Mentions) != 1 || e.Mentions[0] != "TOOLS.md" {
		t.Errorf("weak mention by path: %v", e.Mentions)
	}
	if e := got["workspace:export.csv"]; len(e.Mentions) != 1 || e.Mentions[0] != "TOOLS.md (by name)" {
		t.Errorf("weak mention by name: %v", e.Mentions)
	}
	if e := got["install:api.token"]; !e.Secret {
		t.Errorf("api.token should look like a credential")
	}
	if e := got["workspace:link"]; e.Kind != "symlink" {
		t.Errorf("symlink kind: %q", e.Kind)
	}

	warned := strings.Join(rep.Warnings, "\n")
	for _, name := range []string{"token_secret", "api.token"} {
		if !strings.Contains(warned, name) {
			t.Errorf("no permission warning for %s in %q", name, warned)
		}
	}
	// The workspace is a root inside the install root: its files count once.
	var files int
	for _, r := range rep.Roots {
		files += r.Files
	}
	var listed int
	for _, e := range rep.Entries {
		listed += e.Files
	}
	if files != listed {
		t.Errorf("root totals %d != entries %d", files, listed)
	}
}

// snapshot records every path with its size and modification time.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		out[p] = info.Mode().String() + info.ModTime().String() + string(rune(info.Size()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuildWritesNothing(t *testing.T) {
	opts, base := synthetic(t)
	before := snapshot(t, base)
	if _, err := Build(opts, time.Now()); err != nil {
		t.Fatal(err)
	}
	after := snapshot(t, base)
	if len(before) != len(after) {
		t.Fatalf("paths changed: %d before, %d after", len(before), len(after))
	}
	for p, v := range before {
		if after[p] != v {
			t.Errorf("%s changed", p)
		}
	}
}

func TestBuildRoots(t *testing.T) {
	if _, err := Build(Options{Roots: []Root{{"install", filepath.Join(t.TempDir(), "missing")}}}, time.Now()); err == nil {
		t.Error("no existing root should be an error")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a.txt"), "a")
	rep, err := Build(Options{Roots: []Root{{"install", dir}, {"data", filepath.Join(dir, "nope")}, {"again", dir}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Roots) != 1 || len(rep.Notes) != 2 {
		t.Errorf("roots %d notes %v", len(rep.Roots), rep.Notes)
	}
}

func TestScanMentions(t *testing.T) {
	set := scanMentions(`run "/opt/x/run.sh", then ~/bin/tool.py and ws/scripts/a.sh; see notes.txt. Not a/b.`, "/home/u")
	for _, p := range []string{"/opt/x/run.sh", "/home/u/bin/tool.py", "ws/scripts/a.sh", "scripts/a.sh", "a/b"} {
		if !set.paths[p] {
			t.Errorf("path %q not found in %v", p, set.paths)
		}
	}
	for _, p := range []string{"/opt/x", "x/run.sh", "a.sh"} {
		if set.paths[p] {
			t.Errorf("path %q should not be a mention", p)
		}
	}
	for _, n := range []string{"run.sh", "tool.py", "notes.txt"} {
		if !set.names[n] {
			t.Errorf("name %q not found", n)
		}
	}
	if set.names["then"] || set.names["a.sh"] {
		t.Errorf("ordinary words and short names must not match: %v", set.names)
	}
}
