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
	"conduit/internal/sessions"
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

// A computed report is served from memory for housekeepingReportTTL;
// ?refresh=1 forces a new one at most once per housekeepingRefreshEvery.
// Measuring counts every row of every table.
const (
	housekeepingReportTTL    = 5 * time.Minute
	housekeepingRefreshEvery = time.Minute
)

// housekeepingStopWait bounds how long shutdown waits for a scheduled run
// to stop (its task is cancelled; the lease is released on the way out).
const housekeepingStopWait = 5 * time.Second

// housekeepingService holds the runner, the optional scheduler and the
// cached report.
type housekeepingService struct {
	env    maintenance.HousekeepingEnv
	runner *housekeeping.Runner
	sched  *housekeeping.Scheduler // nil when the scheduler is off
	info   housekeeping.SchedulerInfo
	cancel context.CancelFunc
	wait   func() // waits for the scheduler loop; nil when off
	close  func() // closes the lease connection
	// ctx is the service's context (cancelled by stopHousekeeping); the
	// sweeps run on it and sweepWait waits for their goroutine.
	ctx       context.Context
	sweepWait func()
	keep      sweepKeep

	mu       sync.Mutex // guards the fields below, never held while measuring
	cached   *housekeeping.Report
	cachedAt time.Time
	building chan struct{} // closed when the build in progress ends
}

// initHousekeeping builds the service and, when enabled, starts the
// scheduler on ctx. Failures leave housekeeping off with a warning; they
// never stop the gateway.
func (g *Gateway) initHousekeeping(ctx context.Context, cfg *config.Config) {
	db := g.gatewayDB()
	if db == nil || cfg == nil {
		return
	}
	env := maintenance.HousekeepingEnv{Cfg: cfg, DBPath: cfg.Database.Path, DB: db, BackupDir: cfg.Maintenance.BackupDir,
		Logf: func(format string, args ...any) {
			g.logger.Warn(fmt.Sprintf(format, args...), "component", "housekeeping")
		},
		SessionBusy: g.sessionBusyForRetention}
	sc := cfg.Maintenance.Scheduler
	// The existing CLI tasks are registered as stubs: the report shows
	// their last runs (from the history); the scheduler never runs them.
	runner, closeRunner, err := maintenance.NewHousekeepingRunner(ctx, env, housekeeping.HolderID("gateway"), true,
		append(maintenance.LegacyStubs(), g.gatewayTasks()...)...)
	if err != nil {
		closeRunner()
		g.logger.Warn("housekeeping disabled", "component", "housekeeping", "error", err)
		return
	}
	runner.Logf = func(format string, args ...any) {
		g.logger.Info(fmt.Sprintf(format, args...), "component", "housekeeping")
	}
	ctx, cancel := context.WithCancel(ctx)
	svc := &housekeepingService{env: env, runner: runner, cancel: cancel, close: closeRunner, ctx: ctx}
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
			svc.wait = svc.sched.Start(ctx)
			g.logger.Info("housekeeping scheduler started", "component", "housekeeping", "window", window.String(),
				"tasks", housekeeping.PhaseATaskNames)
		}
	}
	g.housekeepingSvc = svc
}

// stopHousekeeping cancels a scheduled run, waits (bounded) for the
// scheduler loop to end, so the run releases its lease, and closes the
// lease connection. Called from stopAll.
func (g *Gateway) stopHousekeeping() {
	svc := g.housekeepingSvc
	if svc == nil {
		return
	}
	svc.cancel()
	deadline := time.After(housekeepingStopWait)
	for _, wait := range []func(){svc.wait, svc.sweepWait} {
		if wait == nil {
			continue
		}
		done := make(chan struct{})
		go func() { wait(); close(done) }()
		select {
		case <-done:
		case <-deadline:
			g.logger.Warn("housekeeping did not stop in time; its lease expires on its own", "component", "housekeeping")
			return // a run still uses the lease connection
		}
	}
	svc.close()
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

// sessionBusyForRetention reports whether session_retention_human must
// leave a session alone now: a turn processing, queued or admitted and not
// finished (TurnRunner.InFlight), a WebSocket client that has the session
// open, or an approval pending for it.
func (g *Gateway) sessionBusyForRetention(key string) bool {
	if g.sessions != nil {
		if st, ok := g.sessions.GetSessionState(key); ok && st == sessions.SessionStateProcessing {
			return true
		}
	}
	if g.turns().InFlight(key) {
		return true
	}
	if g.ws != nil {
		g.ws.ClientMu.RLock()
		for _, c := range g.ws.Clients {
			if c.Watches(key) {
				g.ws.ClientMu.RUnlock()
				return true
			}
		}
		g.ws.ClientMu.RUnlock()
	}
	return g.approvals != nil && len(g.approvals.Pending(key)) > 0
}

// invalidate drops the cached report after a run changed the history.
func (s *housekeepingService) invalidate() {
	s.mu.Lock()
	s.cached, s.cachedAt = nil, time.Time{}
	s.mu.Unlock()
}

// afterRun logs a scheduled run and drops the cached report.
func (s *housekeepingService) afterRun(g *Gateway, rep *housekeeping.RunReport, err error) {
	s.invalidate()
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

// report returns the cached report or builds one. One build at a time:
// others wait for it. The mutex is never held while measuring. refresh
// skips the cache once the cached report is a minute old.
func (s *housekeepingService) report(ctx context.Context, refresh bool) *housekeeping.Report {
	for {
		s.mu.Lock()
		age := time.Since(s.cachedAt)
		fresh := age < housekeepingReportTTL
		if refresh {
			fresh = age < housekeepingRefreshEvery
		}
		if s.cached != nil && fresh {
			rep := s.cached
			s.mu.Unlock()
			return rep
		}
		if s.building != nil {
			ch := s.building
			s.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return s.lastOrEmpty()
			}
		}
		ch := make(chan struct{})
		s.building = ch
		s.mu.Unlock()

		rep := maintenance.BuildHousekeepingReport(ctx, s.env, maintenance.ReportInput{Runner: s.runner, Scheduler: s.info})

		s.mu.Lock()
		s.cached, s.cachedAt, s.building = rep, time.Now(), nil
		s.mu.Unlock()
		close(ch)
		return rep
	}
}

func (s *housekeepingService) lastOrEmpty() *housekeeping.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != nil {
		return s.cached
	}
	return housekeeping.Build(housekeeping.BuildInput{Now: time.Now(), Thresholds: housekeeping.DefaultThresholds()})
}

// handleHousekeeping serves GET /api/housekeeping (owner tokens: it names
// paths; members' databases appear folded, never by id). ?summary=1 returns the summary block
// only; ?refresh=1 skips the five-minute cache, at most once a minute.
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
