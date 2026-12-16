package backup

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/backup/statedir"
)

// pluginEntries is a config `plugins` section with three plugins: acme
// keeps its private directory in backups, other has a private directory
// only, plain has neither.
func pluginEntries(acmeBackup bool) map[string]any {
	return map[string]any{"entries": []map[string]any{
		{"name": "acme", "path": "/opt/acme/bin/acme", "private_data": true, "backup": acmeBackup},
		{"name": "other", "path": "/opt/other/bin/other", "private_data": true},
		{"name": "plain", "path": "/opt/plain/bin/plain"},
	}}
}

// liveWALDatabase makes a database in WAL mode with rows that are still
// only in the write-ahead log, and returns the connection that holds it
// open, as a running plugin would.
func liveWALDatabase(t *testing.T, path string, rows int) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA wal_autocheckpoint=0",
		"CREATE TABLE readings (id INTEGER PRIMARY KEY, value TEXT)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for i := 0; i < rows; i++ {
		if _, err := db.Exec("INSERT INTO readings (value) VALUES ('synthetic')"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("the test database has no write-ahead log to prove a snapshot with: %v", err)
	}
	return db
}

func countRows(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM readings").Scan(&n); err != nil {
		t.Fatalf("count rows in %s: %v", path, err)
	}
	return n
}

// An entry with private_data and backup has its plugin-data/<name>
// archived (the database as a snapshot that holds the rows still in the
// WAL, never the sidecars), other plugins' directories stay out, the
// restore plan writes the files and a restore puts them back.
func TestBackupRoundTrip_PluginDataEntry(t *testing.T) {
	f := newFixture(t, false)
	patchConfig(t, f.cfgPath, map[string]any{"plugins": pluginEntries(true)})
	acme := filepath.Join(f.dataDir, "plugin-data", "acme")
	liveWALDatabase(t, filepath.Join(acme, "acme.db"), 25)
	writeFile(t, filepath.Join(acme, "notes", "a.txt"), "synthetic note", 0o600)
	writeFile(t, filepath.Join(acme, "auth", "token"), "synthetic plugin token", 0o600)
	writeFile(t, filepath.Join(f.dataDir, "plugin-data", "other", "other.txt"), "other", 0o600)
	writeFile(t, filepath.Join(f.dataDir, "plugin-data", "gone", "gone.txt"), "no entry", 0o600)
	for _, d := range []string{"plugin-data", "plugin-data/acme"} {
		if err := os.Chmod(filepath.Join(f.dataDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	archive := filepath.Join(f.root, "out", "b.tar.gz")
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	for _, w := range res.Warnings {
		t.Errorf("backup warning: %s", w)
	}
	entries := archiveEntries(t, archive)
	for _, name := range []string{"datadir/plugin-data/acme/acme.db", "datadir/plugin-data/acme/notes/a.txt", "datadir/plugin-data/acme/auth/token"} {
		if h, ok := entries[name]; !ok || h.Size == 0 {
			t.Errorf("%s not archived", name)
		}
	}
	for name := range entries {
		rest, ok := strings.CutPrefix(name, "datadir/plugin-data/")
		if ok && rest != "" && rest != "acme/" && !strings.HasPrefix(rest, "acme/") {
			t.Errorf("%s archived: only acme asked for a backup", name)
		}
		if strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm") {
			t.Errorf("SQLite sidecar archived: %s", name)
		}
	}
	reasons := map[string]string{}
	for _, x := range res.Excluded {
		reasons[x.Path] = x.Reason
	}
	for _, rel := range []string{"plugin-data/other/", "plugin-data/gone/"} {
		if reasons[rel] != statedir.ReasonPluginData {
			t.Errorf("%s excluded as %q", rel, reasons[rel])
		}
	}
	// Secrets handling is unchanged: a plugin's files are not credential
	// locations, whatever they are called.
	manifest, err := readManifestFromArchive(archive)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range manifest.SecretEntries {
		if strings.HasPrefix(name, "datadir/plugin-data/") {
			t.Errorf("%s recorded as a credential entry", name)
		}
	}

	dst := filepath.Join(t.TempDir(), "restored")
	opts := RestoreOptions{
		BackupPath: archive, Force: true,
		ConfigPath:    filepath.Join(dst, "etc", "config.json"),
		DatabasePath:  filepath.Join(dst, "gateway.db"),
		WorkspacePath: filepath.Join(dst, "workspace"),
		DataDirPath:   filepath.Join(dst, "data"),
	}
	plan, err := PlanRestore(opts)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	planned := map[string]PlanStep{}
	for _, s := range plan.Steps {
		planned[s.Entry] = s
	}
	restoredAcme := filepath.Join(dst, "data", "plugin-data", "acme")
	for entry, dest := range map[string]string{
		"datadir/plugin-data/acme/acme.db":     filepath.Join(restoredAcme, "acme.db"),
		"datadir/plugin-data/acme/notes/a.txt": filepath.Join(restoredAcme, "notes", "a.txt"),
	} {
		if s := planned[entry]; s.Action != ActWrite || s.Dest != dest {
			t.Errorf("plan for %s = %s %s, want WRITE %s", entry, s.Action, s.Dest, dest)
		}
	}

	rr, err := RestoreBackup(opts)
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	for _, w := range rr.Warnings {
		t.Errorf("restore warning: %s", w)
	}
	if got := countRows(t, filepath.Join(restoredAcme, "acme.db")); got != 25 {
		t.Errorf("restored acme.db has %d rows, want 25 (rows in the WAL must be in the snapshot)", got)
	}
	if got, _ := os.ReadFile(filepath.Join(restoredAcme, "notes", "a.txt")); string(got) != "synthetic note" {
		t.Errorf("notes/a.txt restored as %q", got)
	}
	for _, d := range []string{filepath.Dir(restoredAcme), restoredAcme} {
		if p := perm(t, d); p != 0o700 {
			t.Errorf("%s restored with mode %o, want 0700", d, p)
		}
	}
	if p := perm(t, filepath.Join(restoredAcme, "acme.db")); p != 0o600 {
		t.Errorf("acme.db restored with mode %o, want 0600", p)
	}
	for _, name := range []string{"other", "gone"} {
		if _, err := os.Stat(filepath.Join(dst, "data", "plugin-data", name)); err == nil {
			t.Errorf("plugin-data/%s restored", name)
		}
	}
}

// Without `backup` on any entry nothing under plugin-data/ is archived,
// as before; --include-plugin-data still takes every plugin's directory.
func TestBackup_PluginDataEntryNotSet(t *testing.T) {
	f := newFixture(t, false)
	patchConfig(t, f.cfgPath, map[string]any{"plugins": pluginEntries(false)})
	writeFile(t, filepath.Join(f.dataDir, "plugin-data", "acme", "a.txt"), "acme", 0o600)
	writeFile(t, filepath.Join(f.dataDir, "plugin-data", "other", "other.txt"), "other", 0o600)

	archive := filepath.Join(f.root, "out", "b.tar.gz")
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	for name := range archiveEntries(t, archive) {
		if strings.HasPrefix(name, "datadir/plugin-data") {
			t.Errorf("%s archived although no entry sets backup", name)
		}
	}
	whole := false
	for _, x := range res.Excluded {
		whole = whole || (x.Path == "plugin-data/" && x.Reason == statedir.ReasonPluginData)
	}
	if !whole {
		t.Errorf("plugin-data/ not listed as left out: %+v", res.Excluded)
	}

	all := filepath.Join(f.root, "out", "all.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: all, IncludePluginData: true}); err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	entries := archiveEntries(t, all)
	for _, name := range []string{"datadir/plugin-data/acme/a.txt", "datadir/plugin-data/other/other.txt"} {
		if _, ok := entries[name]; !ok {
			t.Errorf("--include-plugin-data: %s not archived", name)
		}
	}
}
