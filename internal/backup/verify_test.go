package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/housekeeping"
)

func goodArchive(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t, false)
	archive := filepath.Join(t.TempDir(), "good.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive}); err != nil {
		t.Fatal(err)
	}
	return f, archive
}

func mutate(t *testing.T, src string, fn func([]byte) []byte) string {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "bad.tar.gz")
	if err := os.WriteFile(dst, fn(append([]byte(nil), b...)), 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestVerifyArchive_Good(t *testing.T) {
	_, archive := goodArchive(t)
	res, err := VerifyArchive(context.Background(), archive, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if res.Hashed == 0 || res.Manifest.FormatMinor != ManifestFormatMinor || len(res.SHA256) != 64 {
		t.Fatalf("result = %+v", res)
	}
	if _, ok := res.Manifest.EntrySHA256["database/gateway.db"]; !ok {
		t.Fatal("no hash for the gateway database")
	}
	if _, ok := res.Manifest.EntrySHA256["manifest.json"]; ok {
		t.Fatal("the manifest hashes itself")
	}
	// The existing restore still reads it.
	if _, err := PlanRestore(RestoreOptions{BackupPath: archive, DatabasePath: filepath.Join(t.TempDir(), "g.db"),
		WorkspacePath: filepath.Join(t.TempDir(), "ws"), DataDirPath: filepath.Join(t.TempDir(), "d"),
		ConfigPath: filepath.Join(t.TempDir(), "c.json")}); err != nil {
		t.Fatalf("plan: %v", err)
	}
}

func TestVerifyArchive_Damage(t *testing.T) {
	_, archive := goodArchive(t)
	for name, fn := range map[string]func([]byte) []byte{
		"trailer CRC":      func(b []byte) []byte { b[len(b)-8] ^= 0xff; return b },
		"trailer length":   func(b []byte) []byte { b[len(b)-1] ^= 0x01; return b },
		"mid-stream flip":  func(b []byte) []byte { b[len(b)/2] ^= 0x10; return b },
		"truncated tail":   func(b []byte) []byte { return b[:len(b)-8] },
		"truncated middle": func(b []byte) []byte { return b[:len(b)/2] },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := VerifyArchive(context.Background(), mutate(t, archive, fn), t.TempDir()); err == nil {
				t.Fatal("damaged archive verified")
			}
		})
	}
}

// writeSynthetic writes a gzip tar with the given entries and manifest.
func writeSynthetic(t *testing.T, entries map[string][]byte, m *BackupManifest) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "synthetic.tar.gz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, data := range entries {
		if err := writeTarBytes(tw, name, data); err != nil {
			t.Fatal(err)
		}
	}
	md, err := MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeTarBytes(tw, "manifest.json", md); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gw.Close()
	f.Close()
	return path
}

func syntheticManifest() *BackupManifest {
	return &BackupManifest{Version: ManifestVersion, Timestamp: time.Now().UTC(), Components: ComponentDatabase | ComponentConfig}
}

func TestVerifyArchive_RequiresDatabase(t *testing.T) {
	p := writeSynthetic(t, map[string][]byte{"config/config.json": []byte("{}")}, syntheticManifest())
	if _, err := VerifyArchive(context.Background(), p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "gateway database") {
		t.Fatalf("archive without gateway.db: %v", err)
	}
	m := syntheticManifest()
	m.Components |= ComponentBrainDB
	db := validDB(t)
	p = writeSynthetic(t, map[string][]byte{"database/gateway.db": db}, m)
	if _, err := VerifyArchive(context.Background(), p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "brain") {
		t.Fatalf("archive missing the listed brain.db: %v", err)
	}
}

func validDB(t *testing.T) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "v.db")
	createTestDB(t, p)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestVerifyArchive_CorruptDatabaseSnapshot(t *testing.T) {
	db := validDB(t)
	// Old-format archive (no entry hashes) with a good database verifies by
	// the stream checks and quick_check only.
	p := writeSynthetic(t, map[string][]byte{"database/gateway.db": db}, syntheticManifest())
	res, err := VerifyArchive(context.Background(), p, t.TempDir())
	if err != nil || res.Hashed != 0 {
		t.Fatalf("old-format archive: %+v, %v", res, err)
	}
	// Damage a page past the header: quick_check finds it.
	bad := append([]byte(nil), db...)
	for i := 4096; i < len(bad) && i < 8192; i++ {
		bad[i] = 0xa5
	}
	p = writeSynthetic(t, map[string][]byte{"database/gateway.db": bad}, syntheticManifest())
	if _, err := VerifyArchive(context.Background(), p, t.TempDir()); err == nil {
		t.Fatal("corrupt database snapshot verified")
	}
	// A manifest hash that does not match fails even when the bytes are a
	// valid database.
	m := syntheticManifest()
	m.FormatMinor = 1
	m.EntrySHA256 = map[string]string{"database/gateway.db": strings.Repeat("0", 64)}
	p = writeSynthetic(t, map[string][]byte{"database/gateway.db": db}, m)
	if _, err := VerifyArchive(context.Background(), p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("hash mismatch: %v", err)
	}
}

func TestCreateBackup_RefusesOutputInWorkspaceAndSkipsArchives(t *testing.T) {
	f := newFixture(t, false)
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: filepath.Join(f.wsDir, "b.tar.gz")}); err == nil ||
		!strings.Contains(err.Error(), "inside the workspace") {
		t.Fatalf("output in the workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.wsDir, "b.tar.gz")); !os.IsNotExist(err) {
		t.Fatal("archive written into the workspace")
	}
	// Archive artifacts that are already in the workspace are left out.
	name := housekeeping.ArchiveName(time.Now())
	for _, n := range []string{name, name + housekeeping.VerifiedSuffix, name + housekeeping.FailedSuffix} {
		writeFile(t, filepath.Join(f.wsDir, n), "x", 0o600)
	}
	archive := filepath.Join(t.TempDir(), "out.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive}); err != nil {
		t.Fatal(err)
	}
	for n := range archiveEntries(t, archive) {
		if strings.Contains(n, "conduit-backup-") {
			t.Fatalf("archive artifact archived: %s", n)
		}
	}
}
