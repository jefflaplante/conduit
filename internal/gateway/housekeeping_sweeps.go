package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"conduit/internal/backup/statedir"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
	"conduit/internal/media"
	"conduit/internal/threads"
)

// The gateway's own housekeeping tasks (maintenance.GatewayTaskSpecs):
// surface_sessions_prune and media_sweep replace the untracked daily
// pruneMedia timer (same rules; the keep set also holds chat messages',
// saved views' and memos' images), uploads_sweep reports upload copies
// nothing needs (policy report), and rem_cycle (housekeeping_rem.go) runs
// the REM cycle when its cron job fires, without a model turn. They run
// through the housekeeping runner whether or not maintenance.scheduler is
// enabled: recorded in the run history, deletions in the deletion audit,
// under the lease, yielding to a waiting CLI run between tasks.

// sweepTick is how often the gateway checks whether its sweeps are due
// (they are daily; the history decides).
const sweepTick = time.Hour

// uploadsMaxAge is how old an unreferenced upload copy must be before
// uploads_sweep deletes it (owner decision: 90 days).
const uploadsMaxAge = 90 * 24 * time.Hour

// keepSetTTL is how long one keep set serves the sweeps of one run (it is
// built at most once per run: media_sweep and uploads_sweep share it).
const keepSetTTL = 10 * time.Minute

// sweepKeep caches the media keep set for one sweep run.
type sweepKeep struct {
	mu  sync.Mutex
	at  time.Time
	set map[string]bool
}

// gatewayTasks builds the real tasks for the gateway's registry.
func (g *Gateway) gatewayTasks() []housekeeping.Task {
	run := map[string]func(context.Context, bool) housekeeping.Result{
		maintenance.TaskSurfaceSessionsPrune: g.sweepSurfaces,
		maintenance.TaskMediaSweep:           g.sweepMedia,
		maintenance.TaskUploadsSweep:         g.sweepUploads,
		maintenance.TaskListActionsRetention: g.sweepListActions,
		maintenance.TaskCameraDetections:     g.sweepDetections,
		maintenance.TaskREMCycle:             g.runREMCycle,
	}
	var out []housekeeping.Task
	for _, s := range maintenance.GatewayTaskSpecs() {
		out = append(out, &housekeeping.FuncTask{S: s, F: run[s.Name]})
	}
	return out
}

// startHousekeepingSweeps runs the daily sweeps through the runner, at
// start and whenever due, on the housekeeping service's context (stopped
// by stopHousekeeping, which waits for it). False when housekeeping is
// unavailable: the caller then keeps the old timer, never both.
func (g *Gateway) startHousekeepingSweeps() bool {
	svc := g.housekeepingSvc
	if svc == nil || svc.runner == nil || svc.ctx == nil {
		return false
	}
	ctx := svc.ctx
	var wg sync.WaitGroup
	wg.Add(1)
	svc.sweepWait = wg.Wait
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(sweepTick)
		defer ticker.Stop()
		for {
			svc.keep.reset()
			rep, err := svc.runner.Run(ctx, housekeeping.Request{
				Trigger: housekeeping.TriggerScheduler, Host: housekeeping.HostGateway,
				Only: maintenance.GatewaySweepTasks, Gate: housekeeping.WaiterGate(svc.runner),
			})
			switch {
			case err == nil:
				if rep != nil && len(rep.Runs) > 0 {
					svc.invalidate()
				}
			case errors.Is(err, housekeeping.ErrBusy), errors.Is(err, housekeeping.ErrLeaseHeld):
				// Another run holds it; try at the next tick.
			default:
				g.logger.Warn("housekeeping sweeps failed", "component", "housekeeping", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return true
}

func (k *sweepKeep) reset() {
	if k == nil {
		return
	}
	k.mu.Lock()
	k.set, k.at = nil, time.Time{}
	k.mu.Unlock()
}

// sweepKeepSet is mediaKeepSet built once per sweep run.
func (g *Gateway) sweepKeepSet(ctx context.Context) (map[string]bool, error) {
	svc := g.housekeepingSvc
	if svc == nil {
		return g.mediaKeepSet(ctx)
	}
	k := &svc.keep
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.set != nil && time.Since(k.at) < keepSetTTL {
		return k.set, nil
	}
	set, err := g.mediaKeepSet(ctx)
	if err != nil {
		return nil, err
	}
	k.set, k.at = set, time.Now()
	return set, nil
}

// auditKey keys the deletion audit's references (maintenance.AuditRef).
func (g *Gateway) auditKey() []byte {
	if g.auth == nil || g.auth.AuthStorage == nil {
		return nil
	}
	return g.auth.AuthStorage.DeriveKey(maintenance.AuditRefPurpose)
}

// sweepSurfaces deletes saved session surfaces unchanged for 30 days. The
// audit names a session by a keyed reference to its key (keys embed chat
// ids).
func (g *Gateway) sweepSurfaces(ctx context.Context, dryRun bool) housekeeping.Result {
	if g.surface == nil {
		return housekeeping.Result{OK: true, Summary: "rich-client surfaces are off"}
	}
	keys, err := g.surfaceStore().pruneKeys(ctx, dryRun)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
	}
	if dryRun {
		return housekeeping.Result{OK: true, Summary: fmt.Sprintf("would delete %d saved surfaces unchanged for 30 days", len(keys))}
	}
	res := housekeeping.Result{OK: true, Summary: fmt.Sprintf("deleted %d saved surfaces unchanged for 30 days", len(keys))}
	if len(keys) > 0 {
		key := g.auditKey()
		ids := make([]string, len(keys))
		for i, k := range keys {
			ids[i] = maintenance.AuditRef(key, "session", k)
		}
		res.Deleted = []housekeeping.Deletion{{Kind: "surface_session", IDs: ids}}
	}
	return res
}

// pruneKeys deletes (or, dry, lists) the surfaces unchanged for
// surfaceSessionMaxAge, in one transaction.
func (s surfaceStore) pruneKeys(ctx context.Context, dryRun bool) ([]string, error) {
	db := s.db()
	if db == nil {
		return nil, errNoSurfaceDB
	}
	cutoff := database.FormatStoredTime(time.Now().Add(-surfaceSessionMaxAge))
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT session_key FROM surface_sessions WHERE updated_at < ?`, cutoff)
	if err != nil {
		return nil, err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil || dryRun {
		return keys, err
	}
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM surface_sessions WHERE session_key = ? AND updated_at < ?`, k, cutoff); err != nil {
			return nil, err
		}
	}
	return keys, tx.Commit()
}

// messageMediaIDs returns the media ids chat messages carry
// (threads.MetadataMediaIDs, written by the WS chat path): thread history
// shows them, so they are kept as long as the message exists.
func messageMediaIDs(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT json_extract(metadata, '$.`+threads.MetadataMediaIDs+`')
		FROM messages WHERE metadata LIKE '%`+threads.MetadataMediaIDs+`%' AND json_valid(metadata)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var v sql.NullString
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		ids = append(ids, threads.MediaIDs(v.String, media.ValidID)...)
	}
	return ids, rows.Err()
}

// sweepMedia deletes stored images older than mediaPruneAge that nothing
// refers to (mediaKeepSet), then forgets owner records of images gone.
func (g *Gateway) sweepMedia(ctx context.Context, dryRun bool) housekeeping.Result {
	if g.media == nil {
		return housekeeping.Result{OK: true, Summary: "media store is off"}
	}
	keep, err := g.sweepKeepSet(ctx)
	if err != nil {
		// Without the full keep set nothing is safe to delete.
		return housekeeping.Result{OK: false, Summary: "keep set: " + err.Error(), Err: err}
	}
	ids, err := g.media.PruneIDs(mediaPruneAge, func(id string) bool { return keep[id] }, dryRun)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
	}
	if dryRun {
		return housekeeping.Result{OK: true, Summary: fmt.Sprintf("would delete %d unreferenced images older than 7 days; %d referenced", len(ids), len(keep))}
	}
	g.pruneMediaOwners()
	res := housekeeping.Result{OK: true, Summary: fmt.Sprintf("deleted %d unreferenced images older than 7 days; %d referenced", len(ids), len(keep))}
	if len(ids) > 0 {
		res.Deleted = []housekeeping.Deletion{{Kind: "media", IDs: ids}}
	}
	return res
}

// uploadIDRe is the 12-hex short media id at the start of an upload copy's
// name (uploadRelPath: uploads/<day>/<short id><ext>).
var uploadIDRe = regexp.MustCompile(`^([0-9a-f]{12})(\.[A-Za-z0-9]+)?$`)

// uploadRefRe finds short ids of upload copies named in message text
// ("saved at uploads/<day>/<short id><ext>").
var uploadRefRe = regexp.MustCompile(`uploads/[^/\s]+/([0-9a-f]{12})`)

// sweepUploads deletes (policy report by default: lists) the copies under
// <workspace>/uploads older than 90 days whose short media id is neither
// in the media store, nor in the keep set, nor named by any message. A
// directory that cannot be read fails the task (never "all gone"). Every
// removal is a regular file whose resolved path is inside the uploads
// directory.
func (g *Gateway) sweepUploads(ctx context.Context, dryRun bool) housekeeping.Result {
	ws := ""
	if g.config != nil {
		ws = g.config.Workspace.ContextDir
	}
	if ws == "" {
		return housekeeping.Result{OK: true, Summary: "no workspace"}
	}
	root := filepath.Join(ws, uploadsDirName)
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return housekeeping.Result{OK: true, Summary: "no uploads"}
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return failResult(err)
	}
	keep, err := g.sweepKeepSet(ctx)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: "keep set: " + err.Error(), Err: err}
	}
	named, err := g.uploadIDsNamed(ctx)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: "messages: " + err.Error(), Err: err}
	}
	stored := map[string]bool{}
	if g.media != nil {
		entries, err := os.ReadDir(g.media.Dir())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return housekeeping.Result{OK: false, Summary: "media store: " + err.Error(), Err: err}
		}
		for _, e := range entries {
			if media.ValidID(e.Name()) && len(e.Name()) >= 12 {
				stored[e.Name()[:12]] = true
			}
		}
	}
	for id := range keep {
		if len(id) >= 12 {
			stored[id[:12]] = true
		}
	}
	victims, total, err := uploadCandidates(root, realRoot, stored, named, time.Now().Add(-uploadsMaxAge))
	if err != nil {
		return failResult(err)
	}
	if dryRun {
		return housekeeping.Result{OK: true, Summary: fmt.Sprintf("would delete %d of %d upload copies (older than 90 days, image gone, named by no message)", len(victims), total)}
	}
	var deleted, warnings []string
	for _, rel := range victims {
		if err := removeUpload(realRoot, filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		deleted = append(deleted, filepath.ToSlash(filepath.Join(uploadsDirName, rel)))
	}
	res := housekeeping.Result{OK: len(warnings) == 0, Warnings: warnings,
		Summary: fmt.Sprintf("deleted %d of %d upload copies", len(deleted), total)}
	if len(deleted) > 0 {
		res.Deleted = []housekeeping.Deletion{{Kind: "upload", IDs: deleted}}
	}
	return res
}

// uploadCandidates walks root (symlinks are not followed: only regular
// files count) and returns the copies to delete, relative to root, and how
// many copies there are.
func uploadCandidates(root, realRoot string, stored, named map[string]bool, cutoff time.Time) ([]string, int, error) {
	var victims []string
	total := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err // an unreadable directory fails the sweep
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		total++
		m := uploadIDRe.FindStringSubmatch(d.Name())
		if m == nil || stored[m[1]] || named[m[1]] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(cutoff) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		victims = append(victims, filepath.ToSlash(rel))
		return nil
	})
	return victims, total, err
}

// removeUpload deletes path only when it is still a regular file whose
// resolved location is inside realRoot.
func removeUpload(realRoot, path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file, kept", filepath.Base(path))
	}
	if !statedir.Within(realRoot, statedir.Resolve(path)) {
		return fmt.Errorf("%s: outside the uploads directory, kept", filepath.Base(path))
	}
	return os.Remove(path)
}

// uploadIDsNamed returns the short ids of the upload copies message text
// names.
func (g *Gateway) uploadIDsNamed(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	db := g.gatewayDB()
	if db == nil {
		return nil, errors.New("no gateway database")
	}
	rows, err := db.QueryContext(ctx, `SELECT content FROM messages WHERE content LIKE '%`+uploadsDirName+`/%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		for _, m := range uploadRefRe.FindAllStringSubmatch(c, -1) {
			out[m[1]] = true
		}
	}
	return out, rows.Err()
}

func failResult(err error) housekeeping.Result {
	return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
}
