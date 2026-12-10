package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"conduit/internal/housekeeping"
)

// runRotate is backup_rotate. Nothing is deleted while an archive is dated
// in the future (the clock went back) or the newest verified archive no
// longer matches its checksum. An unverified newest archive does not stop
// rotation: the planner keeps it and every other unverified archive.
func (b *BackupTasks) runRotate(ctx context.Context, dryRun bool) housekeeping.Result {
	if !b.Cfg.Enabled() {
		return b.notConfigured()
	}
	list, err := housekeeping.ListArchives(b.Cfg.Dir)
	if err != nil {
		return fail(err)
	}
	orphans := housekeeping.OrphanSidecars(b.Cfg.Dir)
	if len(list) == 0 && len(orphans) == 0 {
		return housekeeping.Result{OK: true, Summary: "no archives"}
	}
	var warnings []string
	now := b.now()
	future := 0
	for _, a := range list {
		if a.Time.After(now.Add(housekeeping.FutureSlack)) {
			future++
		}
	}
	if future > 0 {
		warnings = append(warnings, fmt.Sprintf("%d archive(s) dated after now: the clock went back; nothing deleted", future))
		dryRun = true
	}
	var newestVerified *housekeeping.Archive
	for i := range list {
		if list[i].Verified && !list[i].Time.After(now.Add(housekeeping.FutureSlack)) {
			newestVerified = &list[i]
			break
		}
	}
	if newestVerified != nil {
		if err := housekeeping.CheckVerified(newestVerified.Path); err != nil {
			return housekeeping.Result{OK: false, Summary: "nothing deleted: " + err.Error(), Err: err}
		}
	} else if len(list) > 0 {
		warnings = append(warnings, "no verified archive: nothing deleted")
		dryRun = true
	}
	kept, removed := housekeeping.PlanArchiveRotation(list, b.Cfg.RotationPolicy())
	var bytes int64
	names := make([]string, 0, len(removed))
	for _, a := range removed {
		bytes += a.Size
		names = append(names, filepath.Base(a.Path))
	}
	details := map[string]any{"kept": len(kept), "delete": names, "orphan_sidecars": len(orphans)}
	if dryRun {
		return housekeeping.Result{OK: true, Details: details, Warnings: warnings,
			Summary: fmt.Sprintf("would delete %d of %d archives (%s) and %d orphaned verification files; keeping %d",
				len(removed), len(list), housekeeping.HumanBytes(bytes), len(orphans), len(kept))}
	}
	var deleted, sidecars []string
	var freed int64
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
	for _, p := range orphans {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			warnings = append(warnings, err.Error())
			continue
		}
		sidecars = append(sidecars, filepath.Base(p))
	}
	res := housekeeping.Result{OK: len(warnings) == 0, Reclaimed: freed, Warnings: warnings, Details: details,
		Summary: fmt.Sprintf("deleted %d of %d archives (%s) and %d orphaned verification files; keeping %d",
			len(deleted), len(list), housekeeping.HumanBytes(freed), len(sidecars), len(kept))}
	if len(deleted) > 0 {
		res.Deleted = append(res.Deleted, housekeeping.Deletion{Kind: "backup_archive", IDs: deleted})
	}
	if len(sidecars) > 0 {
		res.Deleted = append(res.Deleted, housekeeping.Deletion{Kind: "backup_sidecar", IDs: sidecars})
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
