package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/brain/rem"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
	"conduit/internal/media"
	"conduit/internal/scheduler"
	"conduit/internal/surface"
	"conduit/internal/threads"
	"conduit/internal/tools/core"
)

func agedMedia(t *testing.T, g *Gateway, n int) []string {
	t.Helper()
	if g.media == nil {
		store, err := media.NewStore(filepath.Join(t.TempDir(), "media"), 0)
		if err != nil {
			t.Fatal(err)
		}
		g.media = store
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	var ids []string
	for i := 0; i < n; i++ {
		item, err := g.media.Put(mediaTestPNG(t, 2+i, 2), "", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(g.media.Dir(), item.ID), old, old); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, item.ID)
	}
	return ids
}

// media_sweep keeps images a chat message or a saved view refers to and
// deletes old unreferenced ones, naming them for the audit.
func TestSweepMedia_KeepsMessageAndViewMedia(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	ids := agedMedia(t, g, 3)
	inChat, inView, orphan := ids[0], ids[1], ids[2]
	sess, err := g.sessions.GetOrCreateSession("ws", "ws_owner_sweep")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.sessions.AddMessage(sess.Key, "user", "look", map[string]string{threads.MetadataMediaIDs: inChat}); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"v","kind":"canvas","canvas":{"root":{"type":"stack","children":[{"type":"image","media":"` + inView + `"}]}}}`
	if _, err := g.sessions.DB().Exec(`INSERT INTO surface_views (name, kind, body) VALUES ('v', 'canvas', ?)`, body); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if res := g.sweepMedia(ctx, true); !res.OK || len(res.Deleted) != 0 || !strings.Contains(res.Summary, "would delete 1 ") {
		t.Fatalf("dry = %+v", res)
	}
	res := g.sweepMedia(ctx, false)
	if !res.OK || len(res.Deleted) != 1 || res.Deleted[0].IDs[0] != orphan {
		t.Fatalf("sweep = %+v", res)
	}
	for _, id := range []string{inChat, inView} {
		if _, err := g.media.Stat(id); err != nil {
			t.Fatalf("%s (referenced) was deleted", id)
		}
	}
}

// Any keep-set source that cannot be read fails the sweep: nothing is
// deleted.
func TestMediaKeepSet_FailsClosed(t *testing.T) {
	for name, poison := range map[string]string{
		"saved surface": `INSERT INTO surface_sessions (session_key, snapshot, updated_at) VALUES ('s1', '{not json', '')`,
		"member home":   `INSERT INTO surface_home_widgets (id, root, principal) VALUES ('m_alpha:t1', '{not json', 'm_alpha')`,
		"saved view":    `INSERT INTO surface_views (name, kind, body) VALUES ('bad', 'canvas', '{not json')`,
	} {
		t.Run(name, func(t *testing.T) {
			g := newHousekeepingGateway(t, false)
			g.surface = surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
			ids := agedMedia(t, g, 1)
			if _, err := g.sessions.DB().Exec(poison); err != nil {
				t.Fatal(err)
			}
			if _, err := g.mediaKeepSet(context.Background()); err == nil {
				t.Fatal("keep set built over an unreadable source")
			}
			if res := g.sweepMedia(context.Background(), false); res.OK || len(res.Deleted) != 0 {
				t.Fatalf("sweep = %+v", res)
			}
			if _, err := g.media.Stat(ids[0]); err != nil {
				t.Fatal("an image was deleted with an incomplete keep set")
			}
		})
	}
}

// surface_sessions_prune through the gateway runner: recorded, deletes the
// old surface, audits a keyed reference (never the session key).
func TestSurfaceSessionsPrune_ThroughRunner(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	g.surface = surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	old := database.FormatStoredTime(time.Now().Add(-40 * 24 * time.Hour))
	if _, err := g.sessions.DB().Exec(`INSERT INTO surface_sessions (session_key, snapshot, updated_at) VALUES ('telegram_123456789_x', '{}', ?), ('fresh', '{}', ?)`,
		old, database.FormatStoredTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	g.initHousekeeping(context.Background(), g.config)
	defer g.stopHousekeeping()
	rep, err := g.housekeepingSvc.runner.Run(context.Background(), housekeeping.Request{
		Trigger: housekeeping.TriggerScheduler, Host: housekeeping.HostGateway, Only: []string{maintenance.TaskSurfaceSessionsPrune},
	})
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Removed != 1 {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	var n int
	_ = g.sessions.DB().QueryRow(`SELECT COUNT(*) FROM surface_sessions`).Scan(&n)
	if n != 1 {
		t.Fatalf("surfaces left %d", n)
	}
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("CONDUIT_DATA_DIR"), "logs", housekeeping.DeletionLogFile))
	if !strings.Contains(string(raw), "session_") || strings.Contains(string(raw), "123456789") {
		t.Fatalf("audit = %s", raw)
	}
}

// The sweeps run through the runner when housekeeping is up (and the old
// timer is not started); stop waits for them.
func TestStartHousekeepingSweeps(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	if g.startHousekeepingSweeps() {
		t.Fatal("sweeps started without housekeeping: the caller must keep the old timer")
	}
	g.initHousekeeping(context.Background(), g.config)
	if !g.startHousekeepingSweeps() {
		t.Fatal("sweeps not started")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := g.housekeepingSvc.runner.States(context.Background())
		if st[maintenance.TaskMediaSweep].LastRun != nil && st[maintenance.TaskSurfaceSessionsPrune].LastRun != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sweeps not recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	g.stopHousekeeping()
}

// The REM job runs rem_cycle directly with the tool's explicit phases,
// delivers the summary to the job's target, and a busy runner is "not
// run", not a failure.
func TestREMJob(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	var phases []string
	oldRun, oldAvail, oldDeliver, oldWait := remRun, remAvailable, remDeliver, remLeaseWait
	defer func() { remRun, remAvailable, remDeliver, remLeaseWait = oldRun, oldAvail, oldDeliver, oldWait }()
	remAvailable = func(*Gateway) bool { return true }
	remRun = func(_ *Gateway, _ context.Context, p []string, _ bool) (*rem.REMReport, error) {
		phases = p
		return &rem.REMReport{Pruning: &rem.PruneResult{ExpiredDeleted: 2}}, nil
	}
	var delivered string
	remDeliver = func(_ *Gateway, job *scheduler.Job, text string) { delivered = job.Target + "|" + text }
	g.initHousekeeping(context.Background(), g.config)
	defer g.stopHousekeeping()

	job := &scheduler.Job{ID: "rem_sleep_nightly", Command: "brain rem_cycle", Target: "telegram:123456789", Metadata: map[string]interface{}{"rem_sleep": true}}
	handled, err := g.runREMJob(context.Background(), job)
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if strings.Join(phases, ",") != strings.Join(core.DefaultREMPhases, ",") || len(phases) == 0 {
		t.Fatalf("phases = %v, want the tool's explicit list %v", phases, core.DefaultREMPhases)
	}
	if !strings.HasPrefix(delivered, "telegram:123456789|") || !strings.Contains(delivered, "2 expired deleted") {
		t.Fatalf("delivered = %q", delivered)
	}

	// Another holder has the lease: not run, recorded, no job failure.
	if err := housekeeping.NewSQLLease(g.sessions.DB(), housekeeping.LeaseName).Acquire(context.Background(), "cli:h:1:aa", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	remLeaseWait = 50 * time.Millisecond
	handled, err = g.runREMJob(context.Background(), job)
	if !handled || err != nil {
		t.Fatalf("busy: handled=%v err=%v", handled, err)
	}
	// Recorded as skipped (skipped rows never count as a failure streak).
	var outcome, summary string
	if err := g.sessions.DB().QueryRow(`SELECT outcome, summary FROM housekeeping_runs WHERE task = ? ORDER BY id DESC LIMIT 1`,
		maintenance.TaskREMCycle).Scan(&outcome, &summary); err != nil {
		t.Fatal(err)
	}
	if outcome != string(housekeeping.OutcomeSkipped) || !strings.Contains(summary, "not run (busy)") {
		t.Fatalf("last row = %s %q", outcome, summary)
	}
	st, _ := g.housekeepingSvc.runner.States(context.Background())
	if st[maintenance.TaskREMCycle].FailStreak != 0 {
		t.Fatalf("busy REM counted as a failure: %+v", st[maintenance.TaskREMCycle])
	}
}

func TestUploadsSweep(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	ws := g.config.Workspace.ContextDir
	day := filepath.Join(ws, uploadsDirName, "2026-01-01")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-120 * 24 * time.Hour)
	write := func(name string) string {
		p := filepath.Join(day, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	orphan := write("aaaaaaaaaaaa.png")
	named := write("bbbbbbbbbbbb.jpg")
	other := write("notes.txt")
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(day, "cccccccccccc.png")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	sess, _ := g.sessions.GetOrCreateSession("ws", "ws_owner_up")
	if _, err := g.sessions.AddMessage(sess.Key, "user", "saved at uploads/2026-01-01/bbbbbbbbbbbb.png", nil); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if res := g.sweepUploads(ctx, true); !res.OK || !strings.Contains(res.Summary, "would delete 1 of 3") {
		t.Fatalf("dry = %+v", res)
	}
	res := g.sweepUploads(ctx, false)
	if !res.OK || len(res.Deleted) != 1 || !strings.HasSuffix(res.Deleted[0].IDs[0], "aaaaaaaaaaaa.png") {
		t.Fatalf("sweep = %+v", res)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Error("orphan kept")
	}
	for _, p := range []string{named, other, link, outside} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s deleted", p)
		}
	}
	// A path that resolves outside the uploads directory is never removed.
	real, _ := filepath.EvalSymlinks(filepath.Join(ws, uploadsDirName))
	if err := removeUpload(real, link); err == nil {
		t.Fatal("removed a symlink")
	}
	// An unreadable media store fails the sweep instead of "all gone".
	store, err := media.NewStore(filepath.Join(t.TempDir(), "media"), 0)
	if err != nil {
		t.Fatal(err)
	}
	g.media = store
	if err := os.Chmod(store.Dir(), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(store.Dir(), 0o700)
	if os.Geteuid() != 0 {
		if res := g.sweepUploads(ctx, true); res.OK {
			t.Fatalf("unreadable media store: %+v", res)
		}
	}
}
