package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/backup/statedir"
	"conduit/internal/datadir"
)

// TestMain points the data directory at an empty temp dir so no test reads
// the real ~/.conduit; tests that need one set CONDUIT_DATA_DIR themselves.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "conduit-backup-test-datadir-*")
	if err != nil {
		panic(err)
	}
	os.Setenv(datadir.EnvVar, dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fixture is a synthetic install: config, databases, workspace, data dir.
type fixture struct {
	root, cfgPath, dbPath, wsDir, dataDir string
}

// dataFiles are the synthetic data-directory files and their modes.
var dataFiles = map[string]os.FileMode{
	"auth/token_secret":                  0o600,
	"auth/mcp_token":                     0o600,
	"auth.json":                          0o600,
	".env":                               0o600,
	"tls/cert.pem":                       0o644,
	"tls/key.pem":                        0o600,
	"tailnet/tailscaled.state":           0o600,
	"config/approved-config-0a1b.sha256": 0o600,
	"media/0f0f.png":                     0o644,
	"media/0f0f.json":                    0o644,
	"surface/client-nodes.json":          0o600,
	"surface/client-queue.json":          0o600,
	"members/m_rex.json":                 0o600,
	"authorized_keys":                    0o600,
}

// transientFiles must never be archived.
var transientFiles = []string{"logs/policy-decisions.jsonl", "conduit.pid", "conduit.pid.port", ".conduit-restart.json"}

func newFixture(t *testing.T, dbInDataDir bool) *fixture {
	t.Helper()
	f := &fixture{root: t.TempDir()}
	f.dataDir = filepath.Join(f.root, "data")
	f.wsDir = filepath.Join(f.root, "workspace")
	f.dbPath = filepath.Join(f.root, "gateway.db")
	if dbInDataDir {
		f.dbPath = filepath.Join(f.dataDir, "gateway.db")
	}
	for _, d := range []string{f.dataDir, f.wsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"auth", "tls", "tailnet"} {
		if err := os.MkdirAll(filepath.Join(f.dataDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for rel, mode := range dataFiles {
		writeFile(t, filepath.Join(f.dataDir, rel), "synthetic "+rel, mode)
	}
	for _, rel := range transientFiles {
		writeFile(t, filepath.Join(f.dataDir, rel), "transient", 0o600)
	}
	createTestDB(t, filepath.Join(f.dataDir, "extra.db"))
	createTestDB(t, f.dbPath)
	writeFile(t, filepath.Join(f.wsDir, "SOUL.md"), "# Soul", 0o644)
	f.cfgPath = writeTestConfig(t, f.root, f.dbPath, f.wsDir)
	writeFile(t, filepath.Join(f.root, ".config.json.approved"), "{\"approved\":true}", 0o600)
	t.Setenv(datadir.EnvVar, f.dataDir)
	return f
}

func writeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// patchConfig sets top-level keys in a JSON config file.
func patchConfig(t *testing.T, path string, kv map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range kv {
		m[k] = v
	}
	out, _ := json.Marshal(m)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// archiveEntries returns the archive's entry names and headers.
func archiveEntries(t *testing.T, path string) map[string]*tar.Header {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gr)
	out := map[string]*tar.Header{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			t.Fatal(err)
		}
		out[hdr.Name] = hdr
	}
}

func perm(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Mode().Perm()
}

// Full round trip: everything a working install needs comes back
// byte-identical with owner-only modes for credentials.
func TestBackupRoundTrip_DataDir(t *testing.T) {
	f := newFixture(t, false)
	archive := filepath.Join(f.root, "out", "b.tar.gz")
	if err := os.MkdirAll(filepath.Dir(archive), 0o755); err != nil {
		t.Fatal(err)
	}
	// An existing world-readable file at the output path must not keep its mode.
	writeFile(t, archive, "old", 0o644)

	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if got := perm(t, archive); got != 0o600 {
		t.Errorf("archive mode %o, want 0600", got)
	}
	if !res.ContainsSecrets || res.SecretPaths < 6 || !res.Components.Has(ComponentDataDir) {
		t.Errorf("result: secrets=%v components=%s", res.ContainsSecrets, res.Components)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(archive), ".conduit-backup-*.partial"))
	if len(leftovers) != 0 {
		t.Errorf("temporary archive left behind: %v", leftovers)
	}

	entries := archiveEntries(t, archive)
	for _, rel := range transientFiles {
		if _, ok := entries["datadir/"+rel]; ok {
			t.Errorf("transient %s archived", rel)
		}
	}
	if h, ok := entries["datadir/extra.db"]; !ok || h.Size == 0 {
		t.Error("SQLite file in the data dir not archived")
	}
	if _, ok := entries["config/.config.json.approved"]; !ok {
		t.Error("approved config snapshot not archived")
	}

	// Restore into an empty place.
	dst := filepath.Join(t.TempDir(), "restored")
	newDD := filepath.Join(dst, "data")
	newCfg := filepath.Join(dst, "etc", "config.json")
	rr, err := RestoreBackup(RestoreOptions{
		BackupPath:     archive,
		Force:          true,
		ConfigPath:     newCfg,
		DatabasePath:   filepath.Join(dst, "gateway.db"),
		WorkspacePath:  filepath.Join(dst, "workspace"),
		DataDirPath:    newDD,
		RestoreSSHKeys: true, // authorized_keys
	})
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	for _, w := range rr.Warnings {
		t.Errorf("restore warning: %s", w)
	}

	for rel, mode := range dataFiles {
		got, err := os.ReadFile(filepath.Join(newDD, rel))
		if err != nil {
			t.Errorf("%s not restored: %v", rel, err)
			continue
		}
		if string(got) != "synthetic "+rel {
			t.Errorf("%s content %q", rel, got)
		}
		// Same mode, except that a credential location is owner-only
		// whatever the archive says (tls/cert.pem 0644 -> 0600).
		want := statedir.FileMode(statedir.IsSecret(rel), mode)
		if p := perm(t, filepath.Join(newDD, rel)); p != want {
			t.Errorf("%s mode %o, want %o", rel, p, want)
		}
	}
	for _, rel := range transientFiles {
		if _, err := os.Stat(filepath.Join(newDD, rel)); err == nil {
			t.Errorf("transient %s restored", rel)
		}
	}
	for _, d := range []string{"", "auth", "tls", "tailnet"} {
		if p := perm(t, filepath.Join(newDD, d)); p != 0o700 {
			t.Errorf("dir %q mode %o, want 0700", d, p)
		}
	}
	if ok, _ := statedir.IsSQLite(filepath.Join(newDD, "extra.db")); !ok {
		t.Error("extra.db not restored as a SQLite database")
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "etc", ".config.json.approved")); string(got) != "{\"approved\":true}" {
		t.Errorf("approved snapshot not restored next to the config: %q", got)
	}
	if p := perm(t, filepath.Join(dst, "etc", ".config.json.approved")); p != 0o600 {
		t.Errorf("approved snapshot mode %o", p)
	}
	if _, err := os.Stat(newCfg); err != nil {
		t.Error("config not restored")
	}
	if ok, _ := statedir.IsSQLite(filepath.Join(dst, "gateway.db")); !ok {
		t.Error("gateway.db not restored")
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "workspace", "SOUL.md")); string(got) != "# Soul" {
		t.Error("workspace not restored")
	}
}

// The exclusion list is recorded in the manifest and shown by list; the
// gateway DB inside the data dir is archived once (database/), its WAL
// never, the archive never contains itself, and a restore with only
// --data-dir moves the database along.
func TestBackup_ExclusionsAndDBInsideDataDir(t *testing.T) {
	f := newFixture(t, true)
	writeFile(t, f.dbPath+"-wal", "stale", 0o600)
	writeFile(t, filepath.Join(f.dataDir, "gateway.search.db"), "SQLite format 3\x00", 0o600)
	writeFile(t, filepath.Join(f.dataDir, "conduit-backup-old.tar.gz"), "old", 0o600)
	archive := filepath.Join(f.dataDir, "backup.tar.gz")

	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive}); err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	entries := archiveEntries(t, archive)
	for _, name := range []string{"datadir/gateway.db", "datadir/gateway.db-wal", "datadir/backup.tar.gz",
		"datadir/conduit-backup-old.tar.gz", "datadir/gateway.search.db", "datadir/logs/policy-decisions.jsonl"} {
		if _, ok := entries[name]; ok {
			t.Errorf("%s archived", name)
		}
	}
	for name := range entries {
		if strings.Contains(name, ".partial") {
			t.Errorf("temporary archive archived: %s", name)
		}
	}
	if _, ok := entries["database/gateway.db"]; !ok {
		t.Fatal("gateway.db not archived")
	}

	lr, err := ListBackup(ListOptions{BackupPath: archive})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, x := range lr.Manifest.Excluded {
		got[x.Path] = x.Reason
	}
	for path, reason := range map[string]string{
		"logs/":                     statedir.ReasonLogs,
		"conduit.pid":               statedir.ReasonPidfile,
		".conduit-restart.json":     statedir.ReasonBreadcrumb,
		"gateway.db":                statedir.ReasonElsewhere,
		"gateway.db-wal":            statedir.ReasonSidecar,
		"gateway.search.db":         statedir.ReasonDerived,
		"conduit-backup-old.tar.gz": statedir.ReasonArchive,
	} {
		if got[path] != reason {
			t.Errorf("excluded[%s] = %q, want %q", path, got[path], reason)
		}
	}
	if lr.Manifest.Version != ManifestVersion || lr.Manifest.OriginalPaths.DataDir == "" {
		t.Errorf("manifest: version %q data dir %q", lr.Manifest.Version, lr.Manifest.OriginalPaths.DataDir)
	}

	newDD := filepath.Join(t.TempDir(), "moved")
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true,
		WorkspacePath: filepath.Join(newDD, "ws"), DataDirPath: newDD}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := statedir.IsSQLite(filepath.Join(newDD, "gateway.db")); !ok {
		t.Error("gateway.db inside the data dir did not move with --data-dir")
	}
	if _, err := os.Stat(filepath.Join(newDD, "auth", "token_secret")); err != nil {
		t.Error("token secret not restored")
	}
}

func TestBackup_NoSecrets(t *testing.T) {
	f := newFixture(t, false)
	archive := filepath.Join(f.root, "b.tar.gz")
	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive, NoSecrets: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.ContainsSecrets {
		t.Error("--no-secrets archive reports secrets")
	}
	entries := archiveEntries(t, archive)
	for name := range entries {
		rel, ok := strings.CutPrefix(name, "datadir/")
		if ok && rel != "" && statedir.IsSecret(strings.TrimSuffix(rel, "/")) {
			t.Errorf("secret %s archived with --no-secrets", name)
		}
	}
	for _, keep := range []string{"datadir/media/0f0f.png", "datadir/config/approved-config-0a1b.sha256", "datadir/members/m_rex.json"} {
		if _, ok := entries[keep]; !ok {
			t.Errorf("%s missing with --no-secrets", keep)
		}
	}
	lr, err := ListBackup(ListOptions{BackupPath: archive})
	if err != nil {
		t.Fatal(err)
	}
	if lr.Manifest.ContainsSecrets {
		t.Error("manifest says secrets")
	}

	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive,
		NoSecrets: true, IncludeSSHKeys: true}); err == nil {
		t.Error("--no-secrets with --include-ssh-keys accepted")
	}
}

func TestBackup_IncludeLogs(t *testing.T) {
	f := newFixture(t, false)
	archive := filepath.Join(f.root, "b.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive, IncludeLogs: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := archiveEntries(t, archive)["datadir/logs/policy-decisions.jsonl"]; !ok {
		t.Error("--include-logs did not archive logs/")
	}
}

// Credentials the config keeps outside the data directory are archived
// under external/ and restored to their paths owner-only.
func TestBackup_ExternalCredentials(t *testing.T) {
	f := newFixture(t, false)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(datadir.EnvVar, "") // data_dir comes from the config, OAuth from ~/.conduit
	oauth := filepath.Join(home, ".conduit", "auth.json")
	writeFile(t, oauth, "{\"providers\":{}}", 0o640)
	tokenFile := filepath.Join(f.root, "secrets", "mcp_token")
	writeFile(t, tokenFile, "feedface", 0o600)
	stateDir := filepath.Join(f.root, "tailnet-state")
	writeFile(t, filepath.Join(stateDir, "node.state"), "{}", 0o600)
	patchConfig(t, f.cfgPath, map[string]any{
		"data_dir": f.dataDir,
		"mcp":      map[string]any{"token_file": tokenFile},
		"tailnet":  map[string]any{"state_dir": stateDir},
	})
	archive := filepath.Join(f.root, "b.tar.gz")
	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Components.Has(ComponentExternal) || res.DataDir == "" {
		t.Fatalf("components %s data dir %q", res.Components, res.DataDir)
	}
	entries := archiveEntries(t, archive)
	for _, name := range []string{"external/oauth", "external/mcp_token", "external/tailnet/node.state"} {
		if _, ok := entries[name]; !ok {
			t.Errorf("%s not archived", name)
		}
	}

	for _, p := range []string{oauth, tokenFile, stateDir} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	// Without --restore-external nothing is written to those paths.
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, PlanOutput: io.Discard}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{oauth, tokenFile, stateDir} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s restored without --restore-external", p)
		}
	}
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, RestoreExternal: true, PlanOutput: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(oauth); string(got) != "{\"providers\":{}}" {
		t.Errorf("OAuth store not restored: %q", got)
	}
	if p := perm(t, oauth); p != 0o600 {
		t.Errorf("OAuth store mode %o, want 0600", p)
	}
	if got, _ := os.ReadFile(tokenFile); string(got) != "feedface" {
		t.Error("mcp token not restored")
	}
	if p := perm(t, stateDir); p != 0o700 {
		t.Errorf("tailnet state dir mode %o", p)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "node.state")); err != nil {
		t.Error("tailnet state not restored")
	}

	// --no-secrets leaves them out and says so.
	res, err = CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive, NoSecrets: true})
	if err != nil {
		t.Fatal(err)
	}
	for name := range archiveEntries(t, archive) {
		if strings.HasPrefix(name, "external/") {
			t.Errorf("%s archived with --no-secrets", name)
		}
	}
	listed := 0
	for _, x := range res.Excluded {
		if x.Reason == statedir.ReasonSecret && filepath.IsAbs(x.Path) {
			listed++
		}
	}
	if listed != 3 {
		t.Errorf("external credentials listed as excluded: %d, want 3 (%v)", listed, res.Excluded)
	}
}
