package backup

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"conduit/internal/config"
)

// approvedFixture is a fixture whose config was approved the way the
// gateway does it (snapshot next to the config, hash record in
// <data_dir>/config).
func approvedFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, false)
	os.Remove(filepath.Join(f.root, ".config.json.approved")) // the fixture's fake one
	data, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.RecordApproved(f.cfgPath, filepath.Join(f.dataDir, "config"), data); err != nil {
		t.Fatal(err)
	}
	if _, err := config.VerifyApproved(f.cfgPath, filepath.Join(f.dataDir, "config")); err != nil {
		t.Fatalf("fixture not approved: %v", err)
	}
	return f
}

// After a restore to the same paths, the gateway's approval check passes.
func TestRestore_ApprovalSurvivesSamePaths(t *testing.T) {
	f := approvedFixture(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{f.cfgPath, config.ApprovedSnapshotPath(f.cfgPath), filepath.Join(f.dataDir, "config")} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, PlanOutput: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if st, err := config.VerifyApproved(f.cfgPath, filepath.Join(f.dataDir, "config")); err != nil || st != config.ApprovedMatch {
		t.Fatalf("after restore: state %v, err %v", st, err)
	}
}

// --skip-config keeps the current config and its approval: the archived
// approval record for that config must not overwrite the current one.
func TestRestore_SkipConfigKeepsCurrentApproval(t *testing.T) {
	f := approvedFixture(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive}); err != nil {
		t.Fatal(err)
	}
	// The owner changes and approves the config after the backup.
	patchConfig(t, f.cfgPath, map[string]any{"port": 19999})
	data, _ := os.ReadFile(f.cfgPath)
	if err := config.RecordApproved(f.cfgPath, filepath.Join(f.dataDir, "config"), data); err != nil {
		t.Fatal(err)
	}

	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, PlanOutput: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if st, err := config.VerifyApproved(f.cfgPath, filepath.Join(f.dataDir, "config")); err != nil || st != config.ApprovedMatch {
		t.Fatalf("--skip-config broke the current approval: state %v, err %v", st, err)
	}
	// Everything else in the data directory was restored.
	if _, err := os.Stat(filepath.Join(f.dataDir, "auth", "token_secret")); err != nil {
		t.Error("data directory not restored")
	}
}

// Restoring to a different config path and data directory: the snapshot
// lands next to the new config and the gateway accepts it.
func TestRestore_ApprovalAtNewConfigPath(t *testing.T) {
	f := approvedFixture(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := CreateBackup(context.Background(), BackupOptions{ConfigPath: f.cfgPath, OutputPath: archive}); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	newCfg := filepath.Join(dst, "etc", "config.json")
	newDD := filepath.Join(dst, "data")
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, ConfigPath: newCfg, DataDirPath: newDD,
		DatabasePath: filepath.Join(newDD, "gateway.db"), WorkspacePath: filepath.Join(dst, "ws"), PlanOutput: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if _, err := config.VerifyApproved(newCfg, filepath.Join(newDD, "config")); err != nil {
		t.Fatalf("approval at the new path: %v", err)
	}
}
