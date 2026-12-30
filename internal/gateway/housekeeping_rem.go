package gateway

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"conduit/internal/brain/rem"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
	"conduit/internal/scheduler"
	"conduit/internal/tools/core"
)

// The REM cron job (initializeREMCycle) is still the trigger, but it no
// longer starts a model turn: the gateway runs the rem_cycle housekeeping
// task, which calls the same deterministic REMCycle.Run the Brain tool's
// rem_cycle action called, with the same explicit phase list
// (core.DefaultREMPhases), so the nightly result is unchanged. A job with a
// Target still gets a result there: the run summary text. The job's
// Command (the old prompt) is not used.

// remLeaseWait bounds how long a REM run waits for this process's current
// housekeeping run and for a CLI maintenance run's lease (a var for tests).
var remLeaseWait = 30 * time.Minute

// remCommandLogged notes the jobs whose hand-edited Command was reported as
// ignored (once per job id per process).
var remCommandLogged sync.Map

// remDefaultCommand is the Command initializeREMCycle writes.
const remDefaultCommand = "brain rem_cycle"

// isREMJob reports whether a cron job is the REM sleep job
// (initializeREMCycle's metadata).
func isREMJob(job *scheduler.Job) bool {
	v, ok := job.Metadata["rem_sleep"].(bool)
	return ok && v
}

// remRunsDirectly reports whether a REM job runs without a model turn.
func (g *Gateway) remRunsDirectly() bool {
	return g.housekeepingSvc != nil && g.housekeepingSvc.runner != nil && remAvailable(g)
}

// remRun runs the owner's REM cycle and remAvailable says whether there is
// one (seams for tests; the gateway's REMCycle otherwise).
var (
	remRun = func(g *Gateway, ctx context.Context, phases []string, dryRun bool) (*rem.REMReport, error) {
		return g.cognition.REMCycle.Run(ctx, phases, dryRun)
	}
	remAvailable = func(g *Gateway) bool { return g.cognition.REMCycle != nil }
	// remDeliver sends the run summary to the job's Target.
	remDeliver = (*Gateway).sendJobTarget
)

// remPhases is the phase list the rem_cycle task passes (a copy).
func remPhases() []string {
	return append([]string(nil), core.DefaultREMPhases...)
}

// runREMJob runs the REM cron job as the rem_cycle task. handled=false
// when housekeeping or REM is unavailable: the job then runs as before (a
// model turn). A run that could not start within remLeaseWait (another run
// in this process or a CLI run holds the lease) is recorded "not run
// (busy)" and is not a job failure.
func (g *Gateway) runREMJob(ctx context.Context, job *scheduler.Job) (bool, error) {
	if !g.remRunsDirectly() {
		return false, nil
	}
	svc := g.housekeepingSvc
	t, ok := svc.runner.Registry.Get(maintenance.TaskREMCycle)
	if !ok {
		return false, nil
	}
	if job.Command != "" && job.Command != remDefaultCommand {
		if _, seen := remCommandLogged.LoadOrStore(job.ID, true); !seen {
			g.logger.Warn("REM job command ignored: the REM cycle runs directly (no model turn) with the default phases",
				"component", "housekeeping", "job_id", job.ID)
		}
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
	var held *housekeeping.LeaseHeldError
	if errors.Is(err, housekeeping.ErrBusy) || errors.As(err, &held) || errors.Is(err, housekeeping.ErrLeaseHeld) {
		g.recordREMNotRun(err)
		return true, nil
	}
	if err != nil {
		return true, err
	}
	svc.invalidate()
	summary := ""
	if len(rep.Runs) > 0 {
		summary = rep.Runs[0].Run.Summary
	}
	if job.Target != "" && summary != "" {
		remDeliver(g, job, summary)
	}
	if rep.Failed() > 0 {
		return true, fmt.Errorf("rem_cycle: %s", summary)
	}
	return true, nil
}

// recordREMNotRun records the night's REM as skipped (busy) in the run
// history, so the report shows it and the cron job does not count a
// failure.
func (g *Gateway) recordREMNotRun(cause error) {
	svc := g.housekeepingSvc
	g.logger.Warn("REM cycle not run: housekeeping busy", "component", "housekeeping", "error", cause)
	if svc == nil || svc.runner == nil || svc.runner.History == nil {
		return
	}
	now := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = svc.runner.History.Record(ctx, housekeeping.Run{
		Task: maintenance.TaskREMCycle, Trigger: housekeeping.TriggerScheduler, Holder: svc.runner.Holder,
		Started: now, Finished: now, Outcome: housekeeping.OutcomeSkipped, Summary: "not run (busy): " + cause.Error(),
	})
	svc.invalidate()
}

// runREMCycle is the rem_cycle task: the owner's brain, then each member's
// (member_rem.go), whatever became of the owner's. The history holds
// counts, never keys, facts or member ids.
func (g *Gateway) runREMCycle(ctx context.Context, dryRun bool) housekeeping.Result {
	res := g.runOwnerREM(ctx, dryRun)
	if remAvailable(g) {
		g.runMembersREM(ctx, dryRun).addTo(&res)
	}
	return res
}

func (g *Gateway) runOwnerREM(ctx context.Context, dryRun bool) housekeeping.Result {
	if !remAvailable(g) {
		return housekeeping.Result{OK: false, Summary: "REM is off (brain.rem_enabled)"}
	}
	r, err := remRun(g, ctx, remPhases(), dryRun)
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
