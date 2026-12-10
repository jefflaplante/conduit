package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
	"conduit/internal/media"
	"conduit/internal/scheduler"
	"conduit/internal/threads"
)

// The gateway's own housekeeping tasks (maintenance.GatewayTaskSpecs):
// surface_sessions_prune and media_sweep replace the untracked daily
// pruneMedia timer (same rules, plus chat messages' media ids in the keep
// set), uploads_sweep reports upload copies nothing needs (policy report),
// and rem_cycle runs the REM cycle when its cron job fires, without a
// model turn. They run through the housekeeping runner: recorded in the
// run history, deletions in the deletion audit, under the lease.

// sweepTick is how often the gateway checks whether its sweeps are due
// (they are daily; the history decides).
const sweepTick = time.Hour

// uploadsMaxAge is how old an unreferenced upload copy must be before
// uploads_sweep deletes it (owner decision: 90 days).
const uploadsMaxAge = 90 * 24 * time.Hour

// remLeaseWait bounds how long a REM run waits for a CLI maintenance run.
const remLeaseWait = 30 * time.Minute

// gatewayTasks builds the real tasks for the gateway's registry.
func (g *Gateway) gatewayTasks() []housekeeping.Task {
	run := map[string]func(context.Context, bool) housekeeping.Result{
		maintenance.TaskSurfaceSessionsPrune: g.sweepSurfaces,
		maintenance.TaskMediaSweep:           g.sweepMedia,
		maintenance.TaskUploadsSweep:         g.sweepUploads,
		maintenance.TaskREMCycle:             g.runREMCycle,
	}
	var out []housekeeping.Task
	for _, s := range maintenance.GatewayTaskSpecs() {
		out = append(out, &housekeeping.FuncTask{S: s, F: run[s.Name]})
	}
	return out
}

// startHousekeepingSweeps runs the daily sweeps through the runner, at
// start and whenever due. False when housekeeping is unavailable: the
// caller then keeps the old timer.
func (g *Gateway) startHousekeepingSweeps(ctx context.Context) bool {
	svc := g.housekeepingSvc
	if svc == nil || svc.runner == nil {
		return false
	}
	go func() {
		ticker := time.NewTicker(sweepTick)
		defer ticker.Stop()
		for {
			rep, err := svc.runner.Run(ctx, housekeeping.Request{
				Trigger: housekeeping.TriggerScheduler, Host: housekeeping.HostGateway,
				Only: maintenance.GatewaySweepTasks,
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

// sweepSurfaces deletes saved session surfaces unchanged for 30 days.
// The audit names a session by a hash of its key (keys embed chat ids).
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
		ids := make([]string, len(keys))
		for i, k := range keys {
			ids[i] = sessionAuditID(k)
		}
		res.Deleted = []housekeeping.Deletion{{Kind: "surface_session", IDs: ids}}
	}
	return res
}

func sessionAuditID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "session_" + hex.EncodeToString(sum[:6])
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

// sweepMedia deletes stored images older than mediaPruneAge that nothing
// refers to (mediaKeepSet), then forgets owner records of images gone.
func (g *Gateway) sweepMedia(ctx context.Context, dryRun bool) housekeeping.Result {
	if g.media == nil {
		return housekeeping.Result{OK: true, Summary: "media store is off"}
	}
	keep, err := g.mediaKeepSet(ctx)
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

// uploadPathRe finds upload paths named in message text ("saved at
// uploads/<day>/<id><ext>").
var uploadPathRe = regexp.MustCompile(`uploads/[0-9A-Za-z_-]+/[0-9a-f]{12}(\.[a-z]+)?`)

// sweepUploads deletes (policy report by default: lists) the copies under
// <workspace>/uploads older than 90 days whose image is no longer in the
// media store or the keep set and whose path no message names.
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
	keep, err := g.mediaKeepSet(ctx)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: "keep set: " + err.Error(), Err: err}
	}
	named, err := g.uploadPathsNamed(ctx)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: "messages: " + err.Error(), Err: err}
	}
	stored := map[string]bool{}
	if g.media != nil {
		if entries, err := os.ReadDir(g.media.Dir()); err == nil {
			for _, e := range entries {
				if media.ValidID(e.Name()) && len(e.Name()) >= 12 {
					stored[e.Name()[:12]] = true
				}
			}
		}
	}
	for id := range keep {
		if len(id) >= 12 {
			stored[id[:12]] = true
		}
	}
	cutoff := time.Now().Add(-uploadsMaxAge)
	var victims []string
	total := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		total++
		rel, _ := filepath.Rel(ws, path)
		rel = filepath.ToSlash(rel)
		base := filepath.Base(path)
		short := strings.TrimSuffix(base, filepath.Ext(base))
		if len(short) != 12 || stored[short] || named[rel] {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil
		}
		victims = append(victims, rel)
		return nil
	})
	if err != nil {
		return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
	}
	if dryRun {
		return housekeeping.Result{OK: true, Summary: fmt.Sprintf("would delete %d of %d upload copies (older than 90 days, image gone, named by no message)", len(victims), total)}
	}
	var deleted, warnings []string
	for _, rel := range victims {
		if err := os.Remove(filepath.Join(ws, filepath.FromSlash(rel))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			warnings = append(warnings, err.Error())
			continue
		}
		deleted = append(deleted, rel)
	}
	res := housekeeping.Result{OK: len(warnings) == 0, Warnings: warnings,
		Summary: fmt.Sprintf("deleted %d of %d upload copies", len(deleted), total)}
	if len(deleted) > 0 {
		res.Deleted = []housekeeping.Deletion{{Kind: "upload", IDs: deleted}}
	}
	return res
}

// uploadPathsNamed returns the upload paths that message text names.
func (g *Gateway) uploadPathsNamed(ctx context.Context) (map[string]bool, error) {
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
		for _, m := range uploadPathRe.FindAllString(c, -1) {
			out[m] = true
		}
	}
	return out, rows.Err()
}

// isREMJob reports whether a cron job is the REM sleep job
// (initializeREMCycle's metadata).
func isREMJob(job *scheduler.Job) bool {
	v, ok := job.Metadata["rem_sleep"].(bool)
	return ok && v
}

// runREMJob runs the REM cron job as the rem_cycle task: the REM cycle
// itself is deterministic, so no model turn is needed (before, the job was
// an LLM turn that called the Brain tool's rem_cycle action). Returns
// handled=false when housekeeping is unavailable: the job then runs as
// before.
func (g *Gateway) runREMJob(ctx context.Context) (bool, error) {
	svc := g.housekeepingSvc
	if svc == nil || svc.runner == nil || g.cognition == nil || g.cognition.REMCycle == nil {
		return false, nil
	}
	t, ok := svc.runner.Registry.Get(maintenance.TaskREMCycle)
	if !ok {
		return false, nil
	}
	spec := svc.runner.Spec(t)
	if spec.Policy == housekeeping.PolicyOff {
		g.logger.Info("REM cycle skipped: maintenance.scheduler.tasks.rem_cycle.policy is off", "component", "housekeeping")
		return true, nil
	}
	rep, err := svc.runner.Run(ctx, housekeeping.Request{
		Trigger: housekeeping.TriggerScheduler, Host: housekeeping.HostGateway,
		Tasks: []string{maintenance.TaskREMCycle}, Apply: spec.Policy == housekeeping.PolicyOn,
		LeaseWait: remLeaseWait,
	})
	if err != nil {
		return true, err
	}
	svc.invalidate()
	if rep.Failed() > 0 {
		return true, fmt.Errorf("rem_cycle: %s", rep.Runs[0].Run.Summary)
	}
	return true, nil
}

// runREMCycle is the rem_cycle task: the owner's brain only (members get
// brain_expired_purge). The history holds counts, never keys or facts.
func (g *Gateway) runREMCycle(ctx context.Context, dryRun bool) housekeeping.Result {
	if g.cognition == nil || g.cognition.REMCycle == nil {
		return housekeeping.Result{OK: false, Summary: "REM is off (brain.rem_enabled)"}
	}
	r, err := g.cognition.REMCycle.Run(ctx, nil, dryRun)
	if err != nil {
		return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
	}
	counts := map[string]int{}
	removed := 0
	if r.Triage != nil {
		counts["new_facts"], counts["updated_facts"], counts["stale_candidates"] = len(r.Triage.NewFacts), len(r.Triage.UpdatedFacts), len(r.Triage.StaleCandidates)
	}
	if r.Consolidation != nil {
		counts["promoted"], counts["merged"] = len(r.Consolidation.Promoted), len(r.Consolidation.Merged)
	}
	if r.Pruning != nil {
		counts["archived"], counts["expired_deleted"], counts["reflections_groomed"] = len(r.Pruning.Archived), r.Pruning.ExpiredDeleted, r.Pruning.ReflectionsGroomed
		counts["cold_evicted"], counts["edges_removed"] = r.Pruning.ColdEvicted, r.Pruning.EdgesRemoved
		removed = r.Pruning.ExpiredDeleted + r.Pruning.ColdEvicted
	}
	if r.Integration != nil {
		counts["relationships_created"] = r.Integration.RelationshipsCreated
	}
	if r.Reflect != nil {
		counts["patterns_promoted"] = r.Reflect.PatternsPromoted
	}
	verb := "REM cycle"
	if dryRun {
		verb = "REM cycle (dry run)"
	}
	res := housekeeping.Result{OK: true, Details: counts,
		Summary: fmt.Sprintf("%s: %d expired deleted, %d archived, %d promoted, %d merged; no model call",
			verb, counts["expired_deleted"], counts["archived"], counts["promoted"], counts["merged"])}
	if !dryRun {
		res.Removed = removed
	}
	return res
}
