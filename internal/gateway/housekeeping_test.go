package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/housekeeping"
	"conduit/internal/sessions"
)

func newHousekeepingGateway(t *testing.T, enabled bool) *Gateway {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CONDUIT_DATA_DIR", filepath.Join(dir, "data"))
	dbPath := filepath.Join(dir, "gateway.db")
	store, err := sessions.NewStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.Workspace.ContextDir = filepath.Join(dir, "workspace")
	cfg.Maintenance.Scheduler.Enabled = enabled
	cfg.Maintenance.Scheduler.Window = "00:00-23:59"
	return &Gateway{config: cfg, sessions: store, logger: slog.New(slog.DiscardHandler)}
}

func TestHousekeepingEndpoint_ReportAndSummary(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := httptest.NewRecorder()
	g.handleHousekeeping(rec, httptest.NewRequest(http.MethodGet, "/api/housekeeping", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("before init: %d", rec.Code)
	}

	g.initHousekeeping(ctx, g.config)
	if g.housekeepingSvc == nil || g.housekeepingSvc.sched != nil {
		t.Fatal("scheduler started while disabled")
	}
	// Disabled: nothing is written to gateway.db.
	var n int
	if err := g.sessions.DB().QueryRow(`SELECT COUNT(*) FROM housekeeping_runs`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("runs recorded with the scheduler off: %d, %v", n, err)
	}

	rec = httptest.NewRecorder()
	g.handleHousekeeping(rec, httptest.NewRequest(http.MethodGet, "/api/housekeeping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	var rep housekeeping.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Scheduler.Enabled || len(rep.Tasks) != 22 || rep.Inventory == nil || len(rep.Inventory.Databases) == 0 ||
		rep.Inventory.Databases[0].Name != "gateway" || !rep.Inventory.Databases[0].Present {
		t.Fatalf("report = %+v", rep)
	}
	// Phase C: what each retention task would delete now, and the memos.
	plans := map[string]housekeeping.RetentionPlan{}
	for _, p := range rep.Retention {
		plans[p.Task] = p
	}
	for _, name := range append(append([]string(nil), housekeeping.RetentionTaskNames...), "thread_memos") {
		if _, ok := plans[name]; !ok {
			t.Errorf("report retention lacks %s: %+v", name, rep.Retention)
		}
	}
	if p := plans["dlq_retention"]; p.Policy != housekeeping.PolicyReport || p.Days != 30 || p.Error != "" {
		t.Errorf("dlq plan = %+v", p)
	}
	if p := plans["session_retention_human"]; p.Policy != housekeeping.PolicyOff || p.Configured {
		t.Errorf("human session plan = %+v", p)
	}

	rec = httptest.NewRecorder()
	g.handleHousekeeping(rec, httptest.NewRequest(http.MethodGet, "/api/housekeeping?summary=1", nil))
	var sum housekeeping.Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil || sum.State == "" || sum.TotalBytes == 0 {
		t.Fatalf("summary = %s (%v)", rec.Body.String(), err)
	}
	if strings.Contains(rec.Body.String(), "inventory") {
		t.Fatalf("summary carries the full report: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	g.handleHousekeeping(rec, httptest.NewRequest(http.MethodPost, "/api/housekeeping", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
}

func TestHousekeeping_SchedulerEnabledRunsAndRecords(t *testing.T) {
	g := newHousekeepingGateway(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.initHousekeeping(ctx, g.config)
	svc := g.housekeepingSvc
	if svc == nil || svc.sched == nil || !svc.info.Enabled {
		t.Fatal("scheduler not started")
	}
	// One tick, driven directly (the loop's first tick is minutes away),
	// with a window that is always open.
	svc.sched.Window = housekeeping.Window{Inside: func(time.Time) bool { return true }}
	rep, err := svc.sched.RunOnce(ctx)
	if err != nil || rep == nil || len(rep.Runs) != 10 || rep.Failed() != 0 {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	report := svc.report(ctx, true)
	for _, ts := range report.Tasks {
		if ts.Spec.Legacy || ts.Spec.Host == housekeeping.HostCLI || ts.Spec.Manual || ts.Spec.Policy == housekeeping.PolicyOff {
			// The existing CLI tasks, the CLI-only tasks (scheduled
			// backups, gateway.db retention) and tasks that are off
			// (session_retention_human) are listed, never run here.
			if ts.LastRun != nil {
				t.Errorf("%s ran in the gateway: %+v", ts.Spec.Name, ts.LastRun)
			}
			continue
		}
		if ts.LastRun == nil || ts.LastRun.Trigger != housekeeping.TriggerScheduler {
			t.Errorf("%s not recorded: %+v", ts.Spec.Name, ts.LastRun)
		}
	}
	// Shutdown waits for the loop and leaves the lease free.
	g.stopHousekeeping()
	cur, err := housekeeping.NewSQLLease(g.sessions.DB(), housekeeping.LeaseName).Current(context.Background(), time.Now())
	if err != nil || cur != nil {
		t.Fatalf("lease after shutdown: %+v, %v", cur, err)
	}
	if busy := g.housekeepingBusy(); busy != "" {
		t.Fatalf("idle gateway busy: %q", busy)
	}
}

// ?refresh=1 rebuilds at most once a minute; plain requests use the cache.
func TestHousekeepingReport_RefreshRateLimited(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	g.initHousekeeping(context.Background(), g.config)
	svc := g.housekeepingSvc
	first := svc.report(context.Background(), false)
	if again := svc.report(context.Background(), true); again != first {
		t.Fatal("refresh within a minute rebuilt the report")
	}
	svc.mu.Lock()
	svc.cachedAt = time.Now().Add(-2 * time.Minute)
	svc.mu.Unlock()
	if plain := svc.report(context.Background(), false); plain != first {
		t.Fatal("a two-minute-old report was rebuilt without refresh")
	}
	if fresh := svc.report(context.Background(), true); fresh == first {
		t.Fatal("refresh after a minute did not rebuild")
	}
}
