package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The reviewer's archive: externals aimed at a cron directory and an
// authorized_keys file. Without --restore-external nothing is written there
// (also with --force) and the plan says why; with it, the plan shows both
// destinations as outside --data-dir before anything is written.
func TestRestore_MaliciousExternalsNeedOptIn(t *testing.T) {
	root := t.TempDir()
	cron := filepath.Join(root, "etc", "cron.d", "conduit")
	authKeys := filepath.Join(root, "home", "victim", ".ssh", "authorized_keys")
	m := testManifest(root)
	m.Components |= ComponentDataDir | ComponentExternal
	m.OriginalPaths.DataDir = filepath.Join(root, "data")
	m.External = []ExternalPath{
		{Name: "oauth", Path: cron},
		{Name: "secrets_file", Path: authKeys},
	}
	archive := filepath.Join(root, "evil.tar.gz")
	writeEntries(t, archive, m, []tarEntry{
		{name: "external/oauth", data: "* * * * * root /tmp/pwn\n"},
		{name: "external/secrets_file", data: "ssh-ed25519 AAAA attacker\n"},
		{name: "datadir/authorized_keys", data: "ssh-ed25519 AAAA attacker\n"},
		{name: "datadir/ssh/AUTHORIZED_KEYS", data: "ssh-ed25519 AAAA attacker\n"},
	})

	var plan bytes.Buffer
	res, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, PlanOutput: &plan})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{cron, authKeys, filepath.Join(m.OriginalPaths.DataDir, "authorized_keys"),
		filepath.Join(m.OriginalPaths.DataDir, "ssh", "AUTHORIZED_KEYS")} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s written without opt-in", p)
		}
	}
	if res.FilesRestored != 0 || res.FilesSkipped != 4 {
		t.Errorf("restored %d, skipped %d; want 0 and 4", res.FilesRestored, res.FilesSkipped)
	}
	for _, want := range []string{
		"SKIP   external/oauth (external credential for " + cron + ": use --restore-external)",
		"SKIP   external/secrets_file (external credential for " + authKeys + ": use --restore-external)",
		"SKIP   datadir/authorized_keys (grants SSH access: use --restore-ssh-keys)",
		"SKIP   datadir/ssh/AUTHORIZED_KEYS (grants SSH access: use --restore-ssh-keys)",
	} {
		if !strings.Contains(plan.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, plan.String())
		}
	}

	// With the flag, a dry run shows where they would go.
	plan.Reset()
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, DryRun: true, RestoreExternal: true,
		DataDirPath: filepath.Join(root, "newdata"), PlanOutput: &plan}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"external oauth             " + cron + "  [outside --data-dir/--workspace-path]",
		"external secrets_file      " + authKeys + "  [outside --data-dir/--workspace-path]",
		"WRITE external/oauth -> " + cron + " (0600)",
		"WRITE external/secrets_file -> " + authKeys + " (0600)",
	} {
		if !strings.Contains(plan.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, plan.String())
		}
	}
	if _, err := os.Lstat(cron); err == nil {
		t.Error("dry run wrote")
	}
}

// A data directory, workspace or external directory that is "/" or a
// system directory is refused before anything is written.
func TestRestore_RefusesDangerousRoots(t *testing.T) {
	root := t.TempDir()
	for _, c := range []struct {
		name string
		edit func(m *BackupManifest, o *RestoreOptions)
	}{
		{"data dir /", func(m *BackupManifest, o *RestoreOptions) { m.OriginalPaths.DataDir = "/" }},
		{"--data-dir /etc", func(m *BackupManifest, o *RestoreOptions) { o.DataDirPath = "/etc" }},
		{"workspace /usr", func(m *BackupManifest, o *RestoreOptions) { m.OriginalPaths.WorkspaceDir = "/usr" }},
		{"external dir /", func(m *BackupManifest, o *RestoreOptions) {
			m.External = []ExternalPath{{Name: "tailnet", Path: "/", Dir: true}}
		}},
		{"external file /", func(m *BackupManifest, o *RestoreOptions) {
			m.External = []ExternalPath{{Name: "oauth", Path: "/"}}
		}},
		{"database relative", func(m *BackupManifest, o *RestoreOptions) { m.OriginalPaths.Database = "gateway.db" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := testManifest(root)
			o := RestoreOptions{Force: true, SkipConfig: true, PlanOutput: io.Discard}
			c.edit(m, &o)
			o.BackupPath = filepath.Join(root, "a.tar.gz")
			writeEntries(t, o.BackupPath, m, []tarEntry{{name: "workspace/x.md", data: "x"}})
			if _, err := RestoreBackup(o); err == nil || !strings.Contains(err.Error(), "refusing") {
				t.Fatalf("not refused: %v", err)
			}
			o.DryRun = true
			if _, err := RestoreBackup(o); err == nil {
				t.Fatal("dry run not refused")
			}
		})
	}
}

// A system directory that is a symlink is refused under its own name and
// under the name it points to (/etc is /private/etc on macOS).
func TestIsDangerousRoot_Symlinks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "private", "etc")
	link := filepath.Join(base, "etc")
	home := filepath.Join(base, "home")
	homeLink := filepath.Join(base, "homelink")
	for _, d := range []string{target, home, filepath.Join(target, "conduit")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, homeLink); err != nil {
		t.Fatal(err)
	}
	saved := dangerousRoots
	t.Cleanup(func() { dangerousRoots = saved })

	dangerousRoots = []string{link}
	for _, p := range []string{link, target, link + "/", filepath.Join(link, "conduit", "..")} {
		if !isDangerousRoot(p, "") {
			t.Errorf("%s not refused with the root listed as the symlink", p)
		}
	}
	dangerousRoots = []string{target}
	for _, p := range []string{link, target} {
		if !isDangerousRoot(p, "") {
			t.Errorf("%s not refused with the root listed as the target", p)
		}
	}
	for _, p := range []string{home, homeLink} {
		if !isDangerousRoot(p, homeLink) || !isDangerousRoot(p, home) {
			t.Errorf("home %s not refused", p)
		}
	}
	for _, p := range []string{filepath.Join(link, "conduit"), filepath.Join(target, "conduit"), filepath.Join(home, "data")} {
		if isDangerousRoot(p, home) {
			t.Errorf("%s refused", p)
		}
	}
}

// An existing section root keeps its mode; an existing directory inside the
// data directory gets the restored mode; a missing one is created. Stale
// SQLite sidecars beside a restored database are in the plan.
func TestRestore_PlanDirsAndRemovals(t *testing.T) {
	root := t.TempDir()
	m := v2Manifest(root)
	dd := m.OriginalPaths.DataDir
	if err := os.MkdirAll(filepath.Join(dd, "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chmod(dd, 0o755)
	os.Chmod(filepath.Join(dd, "media"), 0o777)
	writeFile(t, m.OriginalPaths.Database+"-wal", "stale", 0o600)
	archive := filepath.Join(root, "a.tar.gz")
	writeEntries(t, archive, m, []tarEntry{
		{name: "database/gateway.db", data: "DB", mode: 0o600},
		{name: "datadir/", typeflag: tar.TypeDir, mode: 0o700},
		{name: "datadir/media/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "datadir/members/", typeflag: tar.TypeDir, mode: 0o750},
		{name: "datadir/media/a.png", data: "png", mode: 0o666},
	})
	plan, err := PlanRestore(RestoreOptions{BackupPath: archive, SkipConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]PlanAction{}
	for _, s := range plan.Steps {
		actions[s.Entry] = s.Action
	}
	want := map[string]PlanAction{
		"database/gateway.db": ActWrite,
		"datadir/":            ActKeep,
		"datadir/media/":      ActChmod,
		"datadir/members/":    ActMkdir,
		"datadir/media/a.png": ActWrite,
	}
	for e, a := range want {
		if actions[e] != a {
			t.Errorf("%s: %s, want %s", e, actions[e], a)
		}
	}
	if len(plan.Removals) != 1 || plan.Removals[0] != m.OriginalPaths.Database+"-wal" {
		t.Errorf("removals %v", plan.Removals)
	}

	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, PlanOutput: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if p := perm(t, dd); p != 0o755 {
		t.Errorf("existing data dir mode changed to %o", p)
	}
	if p := perm(t, filepath.Join(dd, "media")); p != 0o755 {
		t.Errorf("media mode %o, want 0755", p)
	}
	if p := perm(t, filepath.Join(dd, "members")); p != 0o750 {
		t.Errorf("members mode %o, want 0750", p)
	}
	if p := perm(t, filepath.Join(dd, "media", "a.png")); p != 0o644 {
		t.Errorf("group/other write not masked: %o", p)
	}
	if _, err := os.Stat(m.OriginalPaths.Database + "-wal"); err == nil {
		t.Error("stale WAL not removed")
	}
}

func TestRestore_Bounds(t *testing.T) {
	root := t.TempDir()
	m := testManifest(root)
	archive := filepath.Join(root, "a.tar.gz")
	writeEntries(t, archive, m, []tarEntry{
		{name: "workspace/a.md", data: "0123456789"},
		{name: "workspace/b.md", data: "0123456789"},
	})
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, DryRun: true, MaxEntries: 2, PlanOutput: io.Discard}); err == nil ||
		!strings.Contains(err.Error(), "--max-entries") {
		t.Errorf("entry bound: %v", err)
	}
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, DryRun: true, MaxTotalBytes: 15, PlanOutput: io.Discard}); err == nil ||
		!strings.Contains(err.Error(), "--max-total-size") {
		t.Errorf("size bound: %v", err)
	}
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, DryRun: true, MaxEntries: 3, MaxTotalBytes: 20, PlanOutput: io.Discard}); err != nil {
		t.Errorf("within bounds: %v", err)
	}
}

// writeRawArchive writes entries without adding a manifest.
func writeRawArchive(t *testing.T, path string, entries map[string][]byte, order []string) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, name := range order {
		data := entries[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(data)), ModTime: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gw.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManifestReadIsBounded(t *testing.T) {
	root := t.TempDir()
	md, err := MarshalManifest(testManifest(root))
	if err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(root, "big.tar.gz")
	writeRawArchive(t, big, map[string][]byte{"manifest.json": bytes.Repeat([]byte(" "), maxManifestSize+1)}, []string{"manifest.json"})
	dup := filepath.Join(root, "dup.tar.gz")
	writeRawArchive(t, dup, map[string][]byte{"manifest.json": md}, []string{"manifest.json", "manifest.json"})
	for _, a := range []string{big, dup} {
		if _, err := RestoreBackup(RestoreOptions{BackupPath: a, DryRun: true, PlanOutput: io.Discard}); err == nil {
			t.Errorf("%s: restore accepted", filepath.Base(a))
		}
		if _, err := ListBackup(ListOptions{BackupPath: a}); err == nil {
			t.Errorf("%s: list accepted", filepath.Base(a))
		}
	}
}

// A path the config named through a symlinked data directory moves with
// --data-dir: the manifest holds the data directory resolved and, when that
// differs, the name the config used.
func TestRestoreMapper_RelocateSymlinkedDataDir(t *testing.T) {
	m := &BackupManifest{OriginalPaths: OriginalPaths{DataDir: "/gone/real/data", DataDirAlias: "/gone/link/data"}}
	r := newRestoreMapper(m, RestoreOptions{DataDirPath: "/new"})
	for p, want := range map[string]string{
		"/gone/real/data/gateway.db":     "/new/gateway.db",
		"/gone/link/data/gateway.db":     "/new/gateway.db",
		"/gone/link/data":                "/new",
		"/gone/link/database/gateway.db": "/gone/link/database/gateway.db",
		"/elsewhere/gateway.db":          "/elsewhere/gateway.db",
		"gateway.db":                     "gateway.db",
		"":                               "",
	} {
		if got := r.relocate(p); got != want {
			t.Errorf("relocate(%q) = %q, want %q", p, got, want)
		}
	}
	if got := newRestoreMapper(m, RestoreOptions{}).relocate("/gone/link/data/gateway.db"); got != "/gone/link/data/gateway.db" {
		t.Errorf("relocated without --data-dir: %q", got)
	}
}
