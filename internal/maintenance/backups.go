package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
	// Workspace is the workspace directory: the archives may not live in
	// it, since the workspace is archived whole.
	Workspace string
	// Now is the clock (tests); nil = time.Now.
	Now func() time.Time
}

// insideDir reports whether path is dir or below it.
func insideDir(path, dir string) bool {
	if dir == "" {
		return false
	}
	ap, err1 := filepath.Abs(path)
	ad, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(ad, ap)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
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
			Description: "Write a backup archive (secrets included unless maintenance.backups.no_secrets), verify it by planning a restore into a temporary directory, then record its SHA-256 next to it",
			Touches:     touches, DryRun: true, Every: every, Policy: createPolicy, Timeout: BackupCreateTimeout,
			Host: housekeeping.HostCLI,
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
	path := filepath.Join(b.Cfg.Dir, housekeeping.ArchiveName(b.now()))
	if dryRun {
		return housekeeping.Result{OK: true, Summary: fmt.Sprintf("would write and verify %s (%s)", path, secrets)}
	}
	if b.ConfigPath == "" {
		return housekeeping.Result{OK: false, Summary: "no config file path: backup_create needs the config the gateway or CLI loaded"}
	}
	if insideDir(b.Cfg.Dir, b.Workspace) {
		return housekeeping.Result{OK: false, Summary: "maintenance.backups.dir is inside the workspace, which every archive includes; choose a directory outside it"}
	}
	var warnings []string
	if err := ensurePrivateDir(b.Cfg.Dir); err != nil {
		return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
	} else if w := dirModeWarning(b.Cfg.Dir); w != "" {
		warnings = append(warnings, w)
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
	sum, plan, err := VerifyArchive(path)
	if err != nil {
		// The archive stays without a verification file: rotation keeps it
		// and the report warns about it.
		return housekeeping.Result{OK: false, Summary: "verify " + filepath.Base(path) + ": " + err.Error(), Err: err, Warnings: warnings}
	}
	if err := housekeeping.MarkVerified(path, sum); err != nil {
		return housekeeping.Result{OK: false, Summary: "write verification file: " + err.Error(), Err: err, Warnings: warnings}
	}
	warnings = append(warnings, res.Warnings...)
	return housekeeping.Result{
		OK: true, Warnings: warnings,
		Summary: fmt.Sprintf("wrote and verified %s: %d files, %s (%s)", filepath.Base(path), res.FileCount, housekeeping.HumanBytes(res.TotalSize), secrets),
		Details: map[string]any{"archive": filepath.Base(path), "files": res.FileCount, "bytes": res.TotalSize,
			"sha256": sum, "plan_writes": plan.Writes, "plan_skipped": plan.Skipped, "no_secrets": b.Cfg.NoSecrets},
	}
}

// VerifyArchive checks an archive the way a restore would read it: the
// whole gzip/tar stream and the manifest are read and a restore is planned
// with every destination in a fresh temporary directory (nothing is
// written there; it is removed afterwards). The plan must write something
// and reject nothing. It returns the archive's SHA-256.
func VerifyArchive(path string) (string, *backup.RestorePlan, error) {
	tmp, err := os.MkdirTemp("", "conduit-backup-verify-*")
	if err != nil {
		return "", nil, err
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
		return "", nil, err
	}
	if plan.Rejected > 0 {
		return "", plan, fmt.Errorf("a restore would reject %d entries", plan.Rejected)
	}
	if plan.Writes == 0 {
		return "", plan, errors.New("a restore would write nothing")
	}
	sum, err := housekeeping.FileSHA256(path)
	if err != nil {
		return "", plan, err
	}
	return sum, plan, nil
}

func (b *BackupTasks) runRotate(ctx context.Context, dryRun bool) housekeeping.Result {
	if !b.Cfg.Enabled() {
		return b.notConfigured()
	}
	list, err := housekeeping.ListArchives(b.Cfg.Dir)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: "list archives: " + err.Error(), Err: err}
	}
	if len(list) == 0 {
		return housekeeping.Result{OK: true, Summary: "no archives"}
	}
	// Rotation follows a verified create: the newest archive must be
	// verified and still match its checksum, else nothing is deleted.
	newest := list[0]
	if !newest.Verified {
		return housekeeping.Result{OK: true, Summary: "nothing deleted: the newest archive " + filepath.Base(newest.Path) + " is not verified",
			Warnings: []string{"rotation skipped: the newest archive has no verification file (backup_create failed or was interrupted)"}}
	}
	if err := housekeeping.CheckVerified(newest.Path); err != nil {
		return housekeeping.Result{OK: false, Summary: "nothing deleted: " + err.Error(), Err: err}
	}
	kept, removed := housekeeping.PlanArchiveRotation(list, b.Cfg.RotationPolicy())
	var bytes int64
	names := make([]string, 0, len(removed))
	for _, a := range removed {
		bytes += a.Size
		names = append(names, filepath.Base(a.Path))
	}
	details := map[string]any{"kept": len(kept), "delete": names}
	if dryRun {
		return housekeeping.Result{OK: true, Details: details,
			Summary: fmt.Sprintf("would delete %d of %d archives (%s); keeping %d", len(removed), len(list), housekeeping.HumanBytes(bytes), len(kept))}
	}
	var (
		deleted  []string
		freed    int64
		warnings []string
	)
	for _, a := range removed {
		if err := ctx.Err(); err != nil {
			warnings = append(warnings, "stopped: "+err.Error())
			break
		}
		if err := removeArchive(a); err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		deleted = append(deleted, filepath.Base(a.Path))
		freed += a.Size
	}
	res := housekeeping.Result{OK: len(warnings) == 0, Reclaimed: freed, Warnings: warnings, Details: details,
		Summary: fmt.Sprintf("deleted %d of %d archives (%s); keeping %d", len(deleted), len(list), housekeeping.HumanBytes(freed), len(kept))}
	if len(deleted) > 0 {
		res.Deleted = []housekeeping.Deletion{{Kind: "backup_archive", IDs: deleted}}
	}
	return res
}

// removeArchive deletes one archive and its verification file, checking
// again that the name is exactly an archive name and the file is a regular
// file (not a link placed since the listing).
func removeArchive(a housekeeping.Archive) error {
	base := filepath.Base(a.Path)
	if _, ok := housekeeping.ParseArchiveName(base); !ok {
		return fmt.Errorf("%s: not an archive name, kept", base)
	}
	st, err := os.Lstat(a.Path)
	if err != nil {
		return fmt.Errorf("%s: %v", base, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file, kept", base)
	}
	if err := os.Remove(a.Path); err != nil {
		return fmt.Errorf("%s: %v", base, err)
	}
	if err := os.Remove(a.Path + housekeeping.VerifiedSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: archive deleted, verification file kept: %v", base, err)
	}
	return nil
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
