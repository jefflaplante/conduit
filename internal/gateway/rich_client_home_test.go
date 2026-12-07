package gateway

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/database"
	"conduit/internal/scheduler"
	"conduit/internal/surface"
)

func openHomeDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return db
}

// The home screen must survive a restart: what one hub saves, a fresh hub
// over the same database shows.
func TestHomeScreenSurvivesRestart(t *testing.T) {
	db := openHomeDB(t)
	store := homeStore{db: func() *sql.DB { return db }}

	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetHomePersister(store)
	hub.SetRefreshScheduler(nopRefresher{})
	put := func(id string, order int, hidden bool, refresh *surface.Refresh) {
		t.Helper()
		span := 0
		if id == "weather" {
			span = 3
		}
		res, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
			ID: id, Title: "Tile " + id, Order: order, Hidden: hidden, Refresh: refresh, Span: span,
			Root: surface.Node{"type": "metric", "label": "Now", "value": "12"},
		}})
		if err != nil || len(res.Warnings) != 0 {
			t.Fatalf("put %s: %v %+v", id, err, res)
		}
	}
	put("weather", 2, false, &surface.Refresh{Every: "30m", Instructions: "Forecast for the user's town"})
	put("news", 0, true, nil)
	put("gone", 0, false, nil)
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: "gone"}); err != nil {
		t.Fatal(err)
	}

	again := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	again.SetHomePersister(store)
	snap, err := again.HomeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Widgets) != 2 {
		t.Fatalf("restored %d tiles, want 2", len(snap.Widgets))
	}
	byID := map[string]*surface.Widget{}
	for _, w := range snap.Widgets {
		byID[w.ID] = w
	}
	w := byID["weather"]
	if w == nil || w.Title != "Tile weather" || w.Order != 2 || w.Span != 3 || w.Hidden || w.Slot != surface.HomeScope ||
		w.Refresh == nil || w.Refresh.Every != "30m" || w.Refresh.Instructions != "Forecast for the user's town" ||
		w.UpdatedAt == "" || w.Root["value"] != "12" {
		t.Fatalf("weather restored as %+v", w)
	}
	if n := byID["news"]; n == nil || !n.Hidden || n.Refresh != nil {
		t.Fatalf("news restored as %+v", n)
	}
}

type nopRefresher struct{}

func (nopRefresher) SetRefresh(*surface.Widget, string) error { return nil }
func (nopRefresher) ClearRefresh(string) error                { return nil }

func TestHomeStoreWithoutDatabase(t *testing.T) {
	store := homeStore{db: func() *sql.DB { return nil }}
	if _, err := store.LoadHome(); err == nil {
		t.Error("LoadHome with no database should fail, not report an empty home")
	}
	if err := store.SaveHome(nil); err == nil {
		t.Error("SaveHome with no database should fail")
	}
}

// fakeScheduler records the jobs the home refresher manages.
type fakeScheduler struct {
	scheduler.SchedulerInterface
	jobs map[string]*scheduler.Job
	adds int
}

func (f *fakeScheduler) AddJob(job *scheduler.Job) error {
	f.jobs[job.ID] = job
	f.adds++
	return nil
}
func (f *fakeScheduler) GetJob(id string) (*scheduler.Job, error) {
	if j, ok := f.jobs[id]; ok {
		return j, nil
	}
	return nil, fmt.Errorf("job %s not found", id)
}
func (f *fakeScheduler) RemoveJob(id string) error {
	if _, ok := f.jobs[id]; !ok {
		return fmt.Errorf("job %s not found", id)
	}
	delete(f.jobs, id)
	return nil
}

func TestHomeRefresherManagesOneJobPerTile(t *testing.T) {
	sched := &fakeScheduler{jobs: map[string]*scheduler.Job{}}
	r := homeRefresher{g: &Gateway{scheduler: sched}}
	w := &surface.Widget{
		ID: "weather", Title: "Weather\nnow",
		Refresh: &surface.Refresh{Every: "30m", Instructions: "Forecast for the user's town"},
	}
	if err := r.SetRefresh(w, "7,37 * * * *"); err != nil {
		t.Fatal(err)
	}
	job := sched.jobs["home-refresh-weather"]
	if job == nil || job.Type != scheduler.JobTypeGo || !job.Enabled || job.Schedule != "7,37 * * * *" || job.Target != "" {
		t.Fatalf("job = %+v", job)
	}
	if strings.ContainsAny(job.Name, "\r\n") {
		t.Errorf("job name carries a line break: %q", job.Name)
	}
	for _, want := range []string{`"weather"`, "Forecast for the user's town", `slot "home"`, "Do not message anyone"} {
		if !strings.Contains(job.Command, want) {
			t.Errorf("prompt is missing %q", want)
		}
	}

	// Restoring an identical job (startup reconcile) must not replace it,
	// even after the scheduler normalized the schedule to six fields.
	job.Schedule = "0 7,37 * * * *"
	if err := r.SetRefresh(w, "7,37 * * * *"); err != nil || sched.adds != 1 {
		t.Fatalf("identical job re-added: adds=%d err=%v", sched.adds, err)
	}
	// A changed schedule does replace it.
	if err := r.SetRefresh(w, "12 * * * *"); err != nil || sched.adds != 2 {
		t.Fatalf("changed schedule not applied: adds=%d err=%v", sched.adds, err)
	}

	if err := r.ClearRefresh("weather"); err != nil || len(sched.jobs) != 0 {
		t.Fatalf("clear: %v, jobs=%v", err, sched.jobs)
	}
	if err := r.ClearRefresh("weather"); err != nil {
		t.Errorf("clearing a job that is already gone should not fail: %v", err)
	}
	if err := (homeRefresher{g: &Gateway{}}).SetRefresh(w, "12 * * * *"); err == nil {
		t.Error("SetRefresh without a scheduler should fail")
	}
}
