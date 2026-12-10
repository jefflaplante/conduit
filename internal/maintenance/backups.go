package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"conduit/internal/backup"
	"conduit/internal/config"
	"conduit/internal/housekeeping"
)

// Scheduled backups (maintenance.backups, docs/housekeeping.md "Scheduled
// backups"): backup_create writes an archive with the same code as
// `conduit backup create`, verifies it and marks it verified;
// backup_rotate deletes old verified archives. Both reuse internal/backup.

// BackupCreateTimeout bounds one backup_create run (archive + verify).
const BackupCreateTimeout = 60 * time.Minute

// BackupTasks builds the two scheduled backup tasks.
type BackupTasks struct {
	// ConfigPath is the config file the archive is made from (CreateBackup
	// loads it again, as `conduit backup create` does).
	ConfigPath string
	Cfg        config.MaintenanceBackupsConfig
	// Now is the clock (tests); nil = time.Now.
	Now func() time.Time
}

func (b *BackupTasks) now() time.Time {
	if b.Now != nil {
		return b.Now().UTC()
	}
	return time.Now().UTC()
}

// Tasks returns backup_create then backup_rotate (the runner keeps the
// order, so rotation runs after the day's create). Both run only from the
// CLI (`conduit maintenance run`, the nightly timer): the gateway lists them
// in its report but never archives in process.
func (b *BackupTasks) Tasks() []housekeeping.Task {
	every := b.Cfg.EffectiveEvery()
	// Off until maintenance.backups.dir is set: an install that configures
	// nothing gets no archive and no rotation runs.
	createPolicy, rotatePolicy := housekeeping.PolicyOn, housekeeping.PolicyReport
	if !b.Cfg.Enabled() {
		createPolicy, rotatePolicy = housekeeping.PolicyOff, housekeeping.PolicyOff
	}
	touches := []string{"maintenance.backups.dir (not set)"}
	if b.Cfg.Enabled() {
		touches = []string{b.Cfg.Dir}
	}
	create := &housekeeping.FuncTask{
		S: housekeeping.Spec{
			Name:        "backup_create",
			Description: "Write a backup archive (secrets included unless maintenance.backups.no_secrets), verify it (full gzip/tar read, per-entry SHA-256, gateway DB quick_check, restore plan), then record its SHA-256 next to it; a failed archive is quarantined",
			Touches:     touches, DryRun: true, Every: every, Policy: createPolicy, Timeout: BackupCreateTimeout,
			Host: housekeeping.HostCLI, OwnBudget: true,
		},
		F: b.runCreate,
	}
	rotate := &housekeeping.FuncTask{
		S: housekeeping.Spec{
			Name:        "backup_rotate",
			Description: "Delete verified backup archives beyond the daily/weekly/monthly keep counts and max_total_gb; never the newest verified archive, never an unverified one, only exact conduit-backup-<time>.tar.gz names",
			Touches:     touches, Destructive: true, DryRun: true, Every: every, Policy: rotatePolicy,
			Host: housekeeping.HostCLI,
		},
		F: b.runRotate,
	}
	return []housekeeping.Task{create, rotate}
}

func (b *BackupTasks) notConfigured() housekeeping.Result {
	return housekeeping.Result{OK: false, Summary: "maintenance.backups.dir is not set; scheduled backups are off"}
}

func (b *BackupTasks) runCreate(ctx context.Context, dryRun bool) housekeeping.Result {
	if !b.Cfg.Enabled() {
		return b.notConfigured()
	}
	secrets := "secrets included"
	if b.Cfg.NoSecrets {
		secrets = "secrets left out"
	}
	now := b.now()
	path := filepath.Join(b.Cfg.Dir, housekeeping.ArchiveName(now))
	if b.ConfigPath == "" {
		return housekeeping.Result{OK: false, Summary: "no config file path: backup_create needs the config the gateway or CLI loaded"}
	}
	// The archive must not land in a tree it includes, resolved exactly as
	// CreateBackup resolves them (relative to the config, ~, symlinks).
	trees, err := backup.ResolveTrees(b.ConfigPath)
	if err != nil {
		return fail(err)
	}
	if err := trees.CheckOutput(path, true); err != nil {
		return fail(err)
	}
	list, err := housekeeping.ListArchives(b.Cfg.Dir)
	if err != nil {
		return fail(err)
	}
	if len(list) > 0 && list[0].Time.After(now) {
		return housekeeping.Result{OK: false, Summary: fmt.Sprintf(
			"clock: the newest archive %s is dated after now (%s); fix the system clock (or move that archive away) before backing up",
			filepath.Base(list[0].Path), now.Format(time.RFC3339))}
	}
	if dryRun {
		return housekeeping.Result{OK: true, Summary: fmt.Sprintf("would write and verify %s (%s)", path, secrets)}
	}
	var warnings []string
	if err := ensurePrivateDir(b.Cfg.Dir); err != nil {
		return fail(err)
	} else if w := dirModeWarning(b.Cfg.Dir); w != "" {
		warnings = append(warnings, w)
	}
	if err := freeSpaceCheck(b.Cfg.Dir, list); err != nil {
		return housekeeping.Result{OK: false, Summary: err.Error(), Err: err, Warnings: warnings}
	}
	if _, err := os.Lstat(path); err == nil {
		return housekeeping.Result{OK: false, Summary: fmt.Sprintf("%s already exists", filepath.Base(path))}
	}
	res, err := backup.CreateBackup(ctx, backup.BackupOptions{ConfigPath: b.ConfigPath, OutputPath: path, NoSecrets: b.Cfg.NoSecrets})
	if err != nil {
		return housekeeping.Result{OK: false, Summary: "create: " + err.Error(), Err: err, Warnings: warnings}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		warnings = append(warnings, "chmod 0600: "+err.Error())
	}
	vr, plan, err := VerifyArchive(ctx, path)
	if err != nil {
		out := housekeeping.Result{OK: false, Summary: "verify " + filepath.Base(path) + ": " + err.Error(), Err: err, Warnings: warnings}
		b.quarantine(path, &out)
		return out
	}
	if err := housekeeping.MarkVerified(path, vr.SHA256); err != nil {
		return housekeeping.Result{OK: false, Summary: "write verification file: " + err.Error(), Err: err, Warnings: warnings}
	}
	warnings = append(warnings, res.Warnings...)
	return housekeeping.Result{
		OK: true, Warnings: warnings,
		Summary: fmt.Sprintf("wrote and verified %s: %d files, %s (%s)", filepath.Base(path), res.FileCount, housekeeping.HumanBytes(res.TotalSize), secrets),
		Details: map[string]any{"archive": filepath.Base(path), "files": res.FileCount, "bytes": res.TotalSize,
			"sha256": vr.SHA256, "entries_hashed": vr.Hashed, "plan_writes": plan.Writes, "plan_skipped": plan.Skipped,
			"no_secrets": b.Cfg.NoSecrets},
	}
}

// quarantine renames an archive that failed verification to
// <name>.failed (never listed as an archive, never rotated), keeps the
// newest KeepFailed quarantines and deletes older ones (audited).
func (b *BackupTasks) quarantine(path string, res *housekeeping.Result) {
	if err := os.Rename(path, path+housekeeping.FailedSuffix); err != nil {
		res.Warnings = append(res.Warnings, "quarantine: "+err.Error())
		return
	}
	res.Summary += "; quarantined as " + filepath.Base(path) + housekeeping.FailedSuffix
	failed, err := housekeeping.ListFailed(b.Cfg.Dir)
	if err != nil || len(failed) <= housekeeping.KeepFailed {
		return
	}
	var gone []string
	for _, f := range failed[housekeeping.KeepFailed:] {
		if err := os.Remove(f.Path); err != nil {
			res.Warnings = append(res.Warnings, err.Error())
			continue
		}
		gone = append(gone, filepath.Base(f.Path))
	}
	if len(gone) > 0 {
		res.Deleted = append(res.Deleted, housekeeping.Deletion{Kind: "backup_quarantine", IDs: gone})
	}
}

// freeSpaceCheck needs 1.5x the newest verified archive free in dir (no
// archive yet: no check). CreateBackup's VACUUM INTO snapshots go to
// $TMPDIR, which needs room for the databases too.
func freeSpaceCheck(dir string, list []housekeeping.Archive) error {
	var last int64
	for _, a := range list {
		if a.Verified {
			last = a.Size
			break
		}
	}
	if last == 0 {
		return nil
	}
	d := housekeeping.DiskOf(dir)
	need := last + last/2
	if d.TotalBytes > 0 && int64(d.FreeBytes) < need {
		return fmt.Errorf("not enough free space in %s: %s free, need about %s (1.5x the last archive)",
			dir, housekeeping.HumanBytes(int64(d.FreeBytes)), housekeeping.HumanBytes(need))
	}
	return nil
}

// VerifyArchive checks an archive (backup.VerifyArchive: the whole gzip
// stream and its CRC/length trailer, every tar member read in full,
// per-entry SHA-256 against the manifest when it records them, the gateway
// database present and passing quick_check, the brain database present
// when listed), then plans a restore with every destination in a fresh
// temporary directory (nothing written; removed afterwards): the plan must
// write something and reject nothing.
func VerifyArchive(ctx context.Context, path string) (*backup.VerifyResult, *backup.RestorePlan, error) {
	vr, err := backup.VerifyArchive(ctx, path, "")
	if err != nil {
		return nil, nil, err
	}
	tmp, err := os.MkdirTemp("", "conduit-backup-plan-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tmp)
	plan, err := backup.PlanRestore(backup.RestoreOptions{
		BackupPath:    path,
		DryRun:        true,
		ConfigPath:    filepath.Join(tmp, "config.json"),
		DatabasePath:  filepath.Join(tmp, "gateway.db"),
		WorkspacePath: filepath.Join(tmp, "workspace"),
		DataDirPath:   filepath.Join(tmp, "data"),
	})
	if err != nil {
		return nil, nil, err
	}
	if plan.Rejected > 0 {
		return nil, plan, fmt.Errorf("a restore would reject %d entries", plan.Rejected)
	}
	if plan.Writes == 0 {
		return nil, plan, errors.New("a restore would write nothing")
	}
	return vr, plan, nil
}

func fail(err error) housekeeping.Result {
	return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
}

// ensurePrivateDir creates dir 0700 when missing; an existing directory is
// left as it is (dirModeWarning reports a wider mode).
func ensurePrivateDir(dir string) error {
	st, err := os.Stat(dir)
	switch {
	case err == nil && !st.IsDir():
		return fmt.Errorf("%s exists and is not a directory", dir)
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

func dirModeWarning(dir string) string {
	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm()&0o077 == 0 {
		return ""
	}
	return fmt.Sprintf("%s is %v; archives include secrets, chmod 700 it", dir, st.Mode().Perm())
}
