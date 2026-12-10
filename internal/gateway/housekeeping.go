package gateway

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"conduit/internal/config"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
)

// Housekeeping in the gateway (docs/housekeeping.md, Phase A):
//
//   - GET /api/housekeeping (owner tokens) serves the housekeeping report:
//     sizes, row counts, growth, last runs, warnings and a tile-sized
//     summary (?summary=1). It reads; it never writes.
//   - With maintenance.scheduler.enabled the gateway also runs the
//     non-destructive tasks (inventory, db_optimize, fts_optimize,
//     db_integrity) when due, inside the window, never while a turn is
//     processing or the gateway drains, under the same lease in gateway.db
//     as `conduit maintenance run`. Off by default: then nothing is written
//     and no goroutine runs.

// housekeepingReportTTL is how long a computed report is served from
// memory: measuring counts every row of every table.
const housekeepingReportTTL = time.Minute

// housekeepingService holds the runner, the optional scheduler and the
// cached report.
type housekeepingService struct {
	env    maintenance.HousekeepingEnv
	runner *housekeeping.Runner
	sched  *housekeeping.Scheduler // nil when the scheduler is off
	info   housekeeping.SchedulerInfo

	mu       sync.Mutex // serializes report builds
	cached   *housekeeping.Report
	cachedAt time.Time
}

// initHousekeeping builds the service and, when enabled, starts the
// scheduler on ctx. Failures leave housekeeping off with a warning; they
// never stop the gateway.
func (g *Gateway) initHousekeeping(ctx context.Context, cfg *config.Config) {
	db := g.gatewayDB()
	if db == nil || cfg == nil {
		return
	}
	env := maintenance.HousekeepingEnv{Cfg: cfg, DBPath: cfg.Database.Path, DB: db, BackupDir: cfg.Maintenance.BackupDir}
	sc := cfg.Maintenance.Scheduler
	runner, err := maintenance.NewHousekeepingRunner(ctx, env, housekeeping.HolderID("gateway"), sc.Enabled)
	if err != nil {
		g.logger.Warn("housekeeping disabled", "component", "housekeeping", "error", err)
		return
	}
	runner.Logf = func(format string, args ...any) {
		g.logger.Info(fmt.Sprintf(format, args...), "component", "housekeeping")
	}
	svc := &housekeepingService{env: env, runner: runner}
	if sc.Enabled {
		window, err := maintenance.SchedulerWindow(cfg)
		if err != nil {
			// Validate refuses a bad window at load; this is belt and braces.
			g.logger.Warn("housekeeping scheduler off: bad window", "component", "housekeeping", "error", err)
		} else {
			svc.info = housekeeping.SchedulerInfo{Enabled: true, Window: window.String()}
			svc.sched = &housekeeping.Scheduler{
				Runner: runner, Window: window, Busy: g.housekeepingBusy,
				After: func(rep *housekeeping.RunReport, err error) { svc.afterRun(g, rep, err) },
			}
			svc.sched.Start(ctx)
			g.logger.Info("housekeeping scheduler started", "component", "housekeeping", "window", window.String(),
				"tasks", housekeeping.PhaseATaskNames)
		}
	}
	g.housekeepingSvc = svc
}

// housekeepingBusy says why housekeeping must wait: the gateway drains, or
// turns are processing (a checkpoint or merge would compete with them).
func (g *Gateway) housekeepingBusy() string {
	if g.isDraining() {
		return "gateway draining"
	}
	if g.sessions != nil {
		if n := g.sessions.GetSessionStateMetrics().ProcessingSessions; n > 0 {
			return fmt.Sprintf("%d turn(s) processing", n)
		}
	}
	return ""
}

// afterRun logs a scheduled run and drops the cached report.
func (s *housekeepingService) afterRun(g *Gateway, rep *housekeeping.RunReport, err error) {
	s.mu.Lock()
	s.cached = nil
	s.mu.Unlock()
	if err != nil {
		g.logger.Warn("housekeeping run failed", "component", "housekeeping", "error", err)
		return
	}
	if rep == nil {
		return
	}
	g.logger.Info("housekeeping run finished", "component", "housekeeping",
		"tasks", len(rep.Runs), "failed", rep.Failed(), "stopped", rep.Stopped,
		"duration", rep.Finished.Sub(rep.Started).Round(time.Millisecond))
}

// report returns the cached report or builds one (single-flight).
func (s *housekeepingService) report(ctx context.Context, refresh bool) *housekeeping.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != nil && !refresh && time.Since(s.cachedAt) < housekeepingReportTTL {
		return s.cached
	}
	rep := maintenance.BuildHousekeepingReport(ctx, s.env, maintenance.ReportInput{Runner: s.runner, Scheduler: s.info})
	s.cached, s.cachedAt = rep, time.Now()
	return rep
}

// handleHousekeeping serves GET /api/housekeeping (owner tokens: it names
// paths and members' store sizes). ?summary=1 returns the summary block
// only; ?refresh=1 skips the one-minute cache.
func (g *Gateway) handleHousekeeping(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	svc := g.housekeepingSvc
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "housekeeping is not available")
		return
	}
	// Detached from the request: a client that goes away does not leave a
	// half-measured report in the cache.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rep := svc.report(ctx, r.URL.Query().Get("refresh") == "1")
	if r.URL.Query().Get("summary") == "1" {
		writeJSON(w, http.StatusOK, rep.Summary)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}
