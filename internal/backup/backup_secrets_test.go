package backup

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/backup/statedir"
)

// Credential files the config names are secrets wherever they lie: left
// out by --no-secrets, listed as secret entries (restored 0600) otherwise.
func TestBackup_ConfigNamedCredentialsAreSecrets(t *testing.T) {
	f := newFixture(t, false)
	writeFile(t, filepath.Join(f.dataDir, "custom.env"), "EXAMPLE_KEY=x", 0o644)
	writeFile(t, filepath.Join(f.dataDir, "keys", "mcp"), "feedface", 0o644)
	writeFile(t, filepath.Join(f.dataDir, "keys", "tool_ed25519"), "PRIVATE", 0o644)
	writeFile(t, filepath.Join(f.wsDir, "kube", "config"), "KUBE", 0o644)
	patchConfig(t, f.cfgPath, map[string]any{
		"secrets_file": filepath.Join(f.dataDir, "custom.env"),
		"mcp":          map[string]any{"token_file": filepath.Join(f.dataDir, "keys", "mcp")},
		"remote_ssh":   map[string]any{"defaults": map[string]any{"identity_file": filepath.Join(f.dataDir, "keys", "tool_ed25519")}},
		"kubernetes":   map[string]any{"clusters": []any{map[string]any{"name": "a", "kubeconfig_path": filepath.Join(f.wsDir, "kube", "config")}}},
	})
	secretNames := []string{"datadir/custom.env", "datadir/keys/mcp", "datadir/keys/tool_ed25519", "workspace/kube/config"}

	archive := filepath.Join(f.root, "b.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive, NoSecrets: true}); err != nil {
		t.Fatal(err)
	}
	entries := archiveEntries(t, archive)
	for _, n := range secretNames {
		if _, ok := entries[n]; ok {
			t.Errorf("config-named credential %s archived with --no-secrets", n)
		}
	}
	if _, ok := entries["workspace/SOUL.md"]; !ok {
		t.Error("workspace lost")
	}

	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive})
	if err != nil {
		t.Fatal(err)
	}
	lr, err := ListBackup(ListOptions{BackupPath: archive})
	if err != nil {
		t.Fatal(err)
	}
	secret := map[string]bool{}
	for _, e := range lr.Manifest.SecretEntries {
		secret[e] = true
	}
	for _, n := range secretNames {
		if !secret[n] {
			t.Errorf("%s not listed as a secret entry", n)
		}
	}
	if res.SecretPaths != len(lr.Manifest.SecretEntries) {
		t.Errorf("secret_paths %d, manifest %d", res.SecretPaths, len(lr.Manifest.SecretEntries))
	}

	newDD := filepath.Join(t.TempDir(), "dd")
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, DataDirPath: newDD,
		WorkspacePath: filepath.Join(newDD, "ws"), PlanOutput: io.Discard}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(newDD, "custom.env"), filepath.Join(newDD, "keys", "mcp"), filepath.Join(newDD, "ws", "kube", "config")} {
		if got := perm(t, p); got != 0o600 {
			t.Errorf("%s mode %o, want 0600", p, got)
		}
	}
}

// A workspace symlink that leads out of the workspace (here to the token
// secret) is never archived, with or without secrets; one inside it is.
func TestBackup_WorkspaceSymlinkOutsideNotFollowed(t *testing.T) {
	f := newFixture(t, false)
	secret := filepath.Join(f.dataDir, "auth", "token_secret")
	if err := os.Symlink(secret, filepath.Join(f.wsDir, "notes.md")); err != nil {
		t.Skip("symlinks unsupported")
	}
	if err := os.Symlink(filepath.Join(f.wsDir, "SOUL.md"), filepath.Join(f.wsDir, "soul-link.md")); err != nil {
		t.Fatal(err)
	}
	for _, noSecrets := range []bool{false, true} {
		archive := filepath.Join(f.root, "b.tar.gz")
		res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive, NoSecrets: noSecrets})
		if err != nil {
			t.Fatal(err)
		}
		entries := archiveEntries(t, archive)
		if _, ok := entries["workspace/notes.md"]; ok {
			t.Errorf("noSecrets=%v: symlink to the token secret archived as a workspace file", noSecrets)
		}
		if _, ok := entries["workspace/soul-link.md"]; !ok {
			t.Errorf("noSecrets=%v: symlink inside the workspace not archived", noSecrets)
		}
		listed := false
		for _, x := range res.Excluded {
			if x.Path == filepath.Join(f.wsDir, "notes.md") && x.Reason == reasonSymlinkOutside {
				listed = true
			}
		}
		if !listed {
			t.Errorf("noSecrets=%v: outside symlink not listed as excluded: %v", noSecrets, res.Excluded)
		}
	}
}

// An unreadable data-directory file is skipped with a warning recorded in
// the manifest instead of failing the backup.
func TestBackup_UnreadableFileIsAWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	f := newFixture(t, false)
	locked := filepath.Join(f.dataDir, "media", "locked.png")
	writeFile(t, locked, "x", 0o000)
	archive := filepath.Join(f.root, "b.tar.gz")
	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive})
	if err != nil {
		t.Fatalf("backup failed instead of warning: %v", err)
	}
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, "\n"), locked) {
		t.Errorf("warnings: %v", res.Warnings)
	}
	lr, err := ListBackup(ListOptions{BackupPath: archive})
	if err != nil {
		t.Fatal(err)
	}
	if len(lr.Manifest.Warnings) == 0 {
		t.Error("warning not recorded in the manifest")
	}
	if _, ok := archiveEntries(t, archive)["datadir/media/locked.png"]; ok {
		t.Error("unreadable file archived")
	}
}

// A file that starts with the SQLite header but is not a database fails
// VACUUM INTO and is skipped with a warning.
func TestBackup_FakeSQLiteIsAWarning(t *testing.T) {
	f := newFixture(t, false)
	fake := filepath.Join(f.dataDir, "not-a.db")
	writeFile(t, fake, "SQLite format 3\x00"+strings.Repeat("garbage", 200), 0o600)
	archive := filepath.Join(f.root, "b.tar.gz")
	res, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive})
	if err != nil {
		t.Fatalf("backup failed instead of warning: %v", err)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), fake) {
		t.Errorf("warnings: %v", res.Warnings)
	}
	if _, ok := archiveEntries(t, archive)["datadir/extra.db"]; !ok {
		t.Error("the real database next to it was not archived")
	}
}

// Database paths with URI metacharacters are snapshotted correctly.
func TestSnapshot_PathWithURICharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a?b#c%25d")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "g?w#1%.db")
	plain := filepath.Join(t.TempDir(), "plain.db") // created where the driver's own DSN parsing is not in the way
	createTestDB(t, plain)
	if err := os.Rename(plain, src); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "snap.db")
	if _, err := snapshotDatabase(context.Background(), src, dst); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if ok, _ := statedir.IsSQLite(dst); !ok {
		t.Fatal("snapshot is not a database")
	}
	if got := sqliteURIPath("/x/a?b#c%d e"); got != "/x/a%3Fb%23c%25d%20e" {
		t.Errorf("escaped %q", got)
	}
}

func TestCleanStaleSnapshotDirs(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	mk := func(name string, dir bool, mtime time.Time) string {
		p := filepath.Join(tmp, name)
		if dir {
			if err := os.MkdirAll(filepath.Join(p, "x"), 0o700); err != nil {
				t.Fatal(err)
			}
		} else {
			writeFile(t, p, "x", 0o600)
		}
		os.Chtimes(p, mtime, mtime)
		return p
	}
	stale := mk("conduit-backup-123456", true, old)
	fresh := mk("conduit-backup-654321", true, now)
	named := mk("conduit-backup-20260101-000000.tar.gz", false, old)
	other := mk("conduit-backup-keepme", true, old)
	cleanStaleSnapshotDirs(tmp, now)
	if _, err := os.Stat(stale); err == nil {
		t.Error("stale snapshot dir kept")
	}
	for _, p := range []string{fresh, named, other} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed", p)
		}
	}
}
