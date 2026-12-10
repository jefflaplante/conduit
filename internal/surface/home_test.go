package surface

import (
	"errors"
	"strings"
	"testing"
)

type memPersister struct {
	saved   []*Widget
	saves   int
	loadErr error
	saveErr error
}

func (m *memPersister) LoadHome() ([]*Widget, error) { return m.saved, m.loadErr }
func (m *memPersister) SaveHome(w []*Widget) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	m.saves++
	m.saved = nil
	for _, x := range w {
		c := *x
		m.saved = append(m.saved, &c)
	}
	return nil
}

type fakeRefresher struct {
	set     map[string]string // id -> cron
	sets    int
	cleared []string
}

func (f *fakeRefresher) SetRefresh(w *Widget, cron string) error {
	if f.set == nil {
		f.set = map[string]string{}
	}
	f.set[w.ID] = cron
	f.sets++
	return nil
}
func (f *fakeRefresher) ClearRefresh(id string) error {
	delete(f.set, id)
	f.cleared = append(f.cleared, id)
	return nil
}

func homePut(id string, refresh *Refresh) *Op {
	return &Op{Op: OpWidgetPut, Widget: &Widget{
		ID: id, Title: "T", Refresh: refresh,
		Root: Node{"type": "metric", "label": "a", "value": "1"},
	}}
}

func TestHomePersistsAndSurvivesRestart(t *testing.T) {
	p := &memPersister{}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	delivered := 0
	hub.SetHomeDeliverer(func(HomeChange) int { delivered++; return 2 })

	res, err := hub.ApplyHome(homePut("weather", nil))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if res.Delivered != 2 || delivered != 1 || p.saves != 1 || len(res.Warnings) != 0 {
		t.Fatalf("res=%+v delivered=%d saves=%d", res, delivered, p.saves)
	}
	if w, ok := hub.HomeWidget("weather"); !ok || w.Slot != HomeScope || w.UpdatedAt == "" {
		t.Fatalf("stored widget = %+v", w)
	}

	// A new hub over the same storage is the gateway after a restart.
	again := NewHub(NewStore(DefaultLimits(), 0))
	again.SetHomePersister(p)
	snap, err := again.HomeSnapshot()
	if err != nil || len(snap.Widgets) != 1 || snap.Widgets[0].ID != "weather" || snap.Rev == 0 {
		t.Fatalf("after restart: %+v, %v", snap, err)
	}
	if snap.Widgets[0].UpdatedAt == "" {
		t.Error("restore lost the timestamp")
	}

	// The home screen is separate from every session.
	if got := again.Store().Snapshot("some-session"); len(got.Widgets) != 0 {
		t.Errorf("home leaked into a session: %+v", got.Widgets)
	}
	if _, err := again.ApplyHome(&Op{Op: OpCanvasClear}); err == nil {
		t.Error("a canvas op was accepted on the home screen")
	}
}

func TestHomeLoadAndSaveFailures(t *testing.T) {
	p := &memPersister{loadErr: errors.New("db not ready")}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	if _, err := hub.ApplyHome(homePut("a", nil)); err == nil {
		t.Fatal("put succeeded although the saved home could not be read; it would have overwritten it")
	}
	p.loadErr = nil // the load is retried, not given up on
	if _, err := hub.ApplyHome(homePut("a", nil)); err != nil {
		t.Fatalf("put after recovery: %v", err)
	}
	p.saveErr = errors.New("disk full")
	res, err := hub.ApplyHome(homePut("b", nil))
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "could not be saved") {
		t.Fatalf("save failure: res=%+v err=%v", res, err)
	}
}

func TestRestoreDropsWidgetsThatNoLongerValidate(t *testing.T) {
	p := &memPersister{saved: []*Widget{
		{ID: "ok", Root: Node{"type": "divider"}},
		{ID: "stale", Root: Node{"type": "no-such-node"}},
	}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	snap, _ := hub.HomeSnapshot()
	if len(snap.Widgets) != 1 || snap.Widgets[0].ID != "ok" {
		t.Fatalf("restored = %+v", snap.Widgets)
	}
}

func TestHomeRefreshLifecycle(t *testing.T) {
	r := &fakeRefresher{}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(&memPersister{})
	hub.SetRefreshScheduler(r)

	if _, err := hub.ApplyHome(homePut("weather", &Refresh{Every: "30m"})); err == nil {
		t.Fatal("refresh without instructions was accepted")
	}
	if _, err := hub.ApplyHome(homePut("weather", &Refresh{Every: "1m", Instructions: "x"})); err == nil {
		t.Fatal("a one-minute refresh was accepted")
	}
	if _, err := hub.ApplyHome(homePut("weather", &Refresh{Every: "30m", Instructions: "Forecast for the user's town"})); err != nil {
		t.Fatalf("put with refresh: %v", err)
	}
	if r.sets != 1 || !strings.HasSuffix(r.set["weather"], " * * * *") {
		t.Fatalf("scheduled = %+v", r.set)
	}

	// The refreshing turn updates the tile without naming a schedule: the
	// schedule is kept and the job is not re-created.
	if _, err := hub.ApplyHome(homePut("weather", nil)); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("weather"); w.Refresh == nil || w.Refresh.Every != "30m" {
		t.Fatalf("schedule lost on a plain update: %+v", w)
	}
	if r.sets != 1 {
		t.Errorf("job re-created on a plain update (%d sets)", r.sets)
	}

	// Changing the interval alone keeps the instructions and reschedules.
	if _, err := hub.ApplyHome(homePut("weather", &Refresh{Every: "1h"})); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("weather"); w.Refresh.Instructions != "Forecast for the user's town" || r.sets != 2 {
		t.Fatalf("after interval change: %+v sets=%d", w.Refresh, r.sets)
	}

	// Hiding, switching off and removing each drop the job.
	hidden := homePut("weather", nil)
	hidden.Widget.Hidden = true
	if _, err := hub.ApplyHome(hidden); err != nil {
		t.Fatal(err)
	}
	if _, on := r.set["weather"]; on {
		t.Error("a hidden tile still has a refresh job")
	}
	if _, err := hub.ApplyHome(homePut("news", &Refresh{Every: "6h", Instructions: "Top stories"})); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(homePut("news", &Refresh{Every: "off"})); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("news"); w.Refresh != nil {
		t.Errorf("off did not clear the schedule: %+v", w.Refresh)
	}
	if _, on := r.set["news"]; on {
		t.Error("off left the job in place")
	}
	if _, err := hub.ApplyHome(homePut("markets", &Refresh{Every: "15m", Instructions: "Indexes"})); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "markets"}); err != nil {
		t.Fatal(err)
	}
	if len(r.set) != 0 {
		t.Errorf("jobs left after remove: %+v", r.set)
	}
}

func TestReconcileRefreshRestoresJobs(t *testing.T) {
	p := &memPersister{saved: []*Widget{
		{ID: "weather", Slot: HomeScope, Refresh: &Refresh{Every: "30m", Instructions: "x"}, Root: Node{"type": "divider"}},
		{ID: "news", Slot: HomeScope, Hidden: true, Refresh: &Refresh{Every: "1h", Instructions: "x"}, Root: Node{"type": "divider"}},
		{ID: "plain", Slot: HomeScope, Root: Node{"type": "divider"}},
	}}
	r := &fakeRefresher{}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	hub.SetRefreshScheduler(r)
	if err := hub.ReconcileRefresh(); err != nil {
		t.Fatal(err)
	}
	if len(r.set) != 1 || r.set["weather"] == "" {
		t.Fatalf("reconciled = %+v", r.set)
	}
}

func TestRefreshSchedule(t *testing.T) {
	for _, every := range []string{"5m", "10m", "15m", "20m", "30m", "1h", "2h", "6h", "12h", "1d", "0 7 * * 1-5", "*/15 9-17 * * *"} {
		cron, err := RefreshSchedule(every, "weather")
		if err != nil {
			t.Errorf("%q rejected: %v", every, err)
			continue
		}
		if len(strings.Fields(cron)) != 5 {
			t.Errorf("%q -> %q is not five fields", every, cron)
		}
	}
	if c, _ := RefreshSchedule("15m", "weather"); len(strings.Split(strings.Fields(c)[0], ",")) != 4 {
		t.Errorf("15m should fire four times an hour, got %q", c)
	}
	// Same interval, different tiles: deterministic, and not all in one minute.
	a, _ := RefreshSchedule("1h", "weather")
	b, _ := RefreshSchedule("1h", "weather")
	if a != b {
		t.Error("schedule is not deterministic")
	}
	distinct := map[string]bool{}
	for _, id := range []string{"weather", "calendar", "markets", "news", "system", "deploys"} {
		c, _ := RefreshSchedule("1h", id)
		distinct[c] = true
	}
	if len(distinct) < 2 {
		t.Error("tiles on the same interval all fire in the same minute")
	}
	for _, every := range []string{"", "1m", "3m", "7h", "2d", "* * * * *", "*/2 * * * *", "0 7 * * mon", "0 7 * *", "0 7 * * * ; rm", "weekly"} {
		if _, err := RefreshSchedule(every, "x"); err == nil {
			t.Errorf("%q accepted, want rejection", every)
		}
	}
}

func TestHomeTileSpan(t *testing.T) {
	p := &memPersister{}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)

	wide := homePut("markets", nil)
	wide.Widget.Span = 2
	if _, err := hub.ApplyHome(wide); err != nil {
		t.Fatalf("put with span: %v", err)
	}
	// A plain update (no span) keeps the width.
	if _, err := hub.ApplyHome(homePut("markets", nil)); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("markets"); w == nil || w.Span != 2 {
		t.Fatalf("span after a plain update = %+v", w)
	}
	// An explicit span changes it.
	narrow := homePut("markets", nil)
	narrow.Widget.Span = 1
	if _, err := hub.ApplyHome(narrow); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("markets"); w.Span != 1 {
		t.Fatalf("span = %d, want 1", w.Span)
	}
	for _, bad := range []int{-1, MaxHomeSpan + 1} {
		op := homePut("markets", nil)
		op.Widget.Span = bad
		if _, err := hub.ApplyHome(op); err == nil {
			t.Errorf("span %d was accepted", bad)
		}
	}
	// The width survives a restart.
	again := NewHub(NewStore(DefaultLimits(), 0))
	again.SetHomePersister(p)
	if snap, err := again.HomeSnapshot(); err != nil || len(snap.Widgets) != 1 || snap.Widgets[0].Span != 1 {
		t.Fatalf("after restart: %+v, %v", snap, err)
	}
}
