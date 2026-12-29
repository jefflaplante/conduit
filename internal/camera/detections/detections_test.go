package detections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"conduit/internal/database"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "g.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func put(t *testing.T, s *Store, e Event, now int64) (Detection, bool) {
	t.Helper()
	d, _, changed, err := s.Put(context.Background(), e, now)
	if err != nil {
		t.Fatal(err)
	}
	return d, changed
}

func TestPutFollowsAnEvent(t *testing.T) {
	s := NewStore(testDB(t))
	d, _ := put(t, s, Event{ID: "e1", Camera: "camA", Kinds: []string{"face"}, Start: 100}, 110)
	if d.Kind != "person" || d.Start != 100 || d.End != 0 {
		t.Fatalf("new: %+v", d)
	}
	// The same again, and the feed's repeats, change nothing.
	if again, changed := put(t, s, Event{ID: "e1", Camera: "camA", Kinds: []string{"person"}, Start: 100}, 111); changed || again.ID != d.ID {
		t.Fatalf("repeat: %+v %v", again, changed)
	}
	// One event may come to name several kinds; the most important leads.
	d2, changed := put(t, s, Event{ID: "e1", Kinds: []string{"licensePlate", "unheard-of"}}, 112)
	if !changed || d2.ID != d.ID || d2.Kind != "person" || !reflect.DeepEqual(d2.Kinds, []string{"person", "vehicle"}) {
		t.Fatalf("second kind: %+v", d2)
	}
	d3, _ := put(t, s, Event{ID: "e1", End: 150}, 160)
	if d3.End != 150 || d3.EndUnknown {
		t.Fatalf("end: %+v", d3)
	}
	// A late update without an end does not open it again.
	if d4, changed := put(t, s, Event{ID: "e1", Kinds: []string{"person"}}, 170); changed || d4.End != 150 {
		t.Fatalf("after its end: %+v", d4)
	}
	// Nothing is recorded of an event that names no camera or no kind.
	for _, e := range []Event{{ID: "x", Kinds: []string{"person"}}, {ID: "y", Camera: "camA", Kinds: []string{"smoke"}}, {ID: "z", End: 5}} {
		if d, _, _, err := s.Put(context.Background(), e, 200); err != nil || d.ID != 0 {
			t.Errorf("%+v recorded as %+v (%v)", e, d, err)
		}
	}
	// A console whose clock is ahead, and an end before the start.
	if d, _ := put(t, s, Event{ID: "e2", Camera: "camA", Kinds: []string{"animal"}, Start: 9999, End: 50}, 300); d.Start != 300 || d.End != 300 {
		t.Errorf("clocks: %+v", d)
	}
}

func TestCloseOpenAndGoOn(t *testing.T) {
	s, ctx := NewStore(testDB(t)), context.Background()
	put(t, s, Event{ID: "old", Camera: "camA", Kinds: []string{"person"}, Start: 100}, 100)
	put(t, s, Event{ID: "new", Camera: "camB", Kinds: []string{"person"}, Start: 500}, 500)
	closed, err := s.CloseOpen(ctx, 400, 0)
	if err != nil || len(closed) != 1 || closed[0].Camera != "camA" || closed[0].End != 100 || !closed[0].EndUnknown {
		t.Fatalf("silent: %+v %v", closed, err)
	}
	// It is heard of again, and then ends.
	if d, _ := put(t, s, Event{ID: "old", Kinds: []string{"person"}}, 600); d.End != 0 {
		t.Fatalf("goes on: %+v", d)
	}
	if d, _ := put(t, s, Event{ID: "old", End: 650}, 700); d.End != 650 || d.EndUnknown {
		t.Fatalf("its end: %+v", d)
	}
}

func TestListPagesAndFilters(t *testing.T) {
	s, ctx := NewStore(testDB(t)), context.Background()
	for i := range 10 {
		cam, kind := "camA", "person"
		if i%2 == 1 {
			cam, kind = "camB", "vehicle"
		}
		// Two at a time share a start: the page must not lose one.
		put(t, s, Event{ID: fmt.Sprint(i), Camera: cam, Kinds: []string{kind}, Start: int64(100 + i/2*10), End: int64(105 + i/2*10)}, 1000)
	}
	var got []int64
	q := Query{Limit: 3}
	for range 10 {
		p, err := s.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range p.Detections {
			got = append(got, d.ID)
		}
		if q.Before = p.Next; q.Before == "" {
			break
		}
	}
	if !reflect.DeepEqual(got, []int64{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}) {
		t.Fatalf("pages: %v", got)
	}
	count := func(q Query) int {
		p, err := s.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return len(p.Detections)
	}
	for _, tc := range []struct {
		name string
		q    Query
		want int
	}{
		{"camera", Query{Cameras: []string{"camB"}}, 5},
		{"kind", Query{Kinds: []string{"person"}}, 5},
		{"kinds", Query{Kinds: []string{"person", "vehicle"}}, 10},
		{"no such kind", Query{Kinds: []string{"animal"}}, 0},
		{"from inside one", Query{From: 122}, 6},
		{"to is not in it", Query{To: 120}, 4},
		{"both", Query{From: 110, To: 120, Cameras: []string{"camA"}}, 1},
	} {
		if n := count(tc.q); n != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, n, tc.want)
		}
	}
	if _, err := s.List(ctx, Query{Before: "junk"}); !errors.Is(err, ErrCursor) {
		t.Errorf("a bad cursor: %v", err)
	}
	if last, err := s.Latest(ctx); err != nil || len(last) != 2 {
		t.Errorf("latest: %+v %v", last, err)
	}
}

// world is a recorder with a clock, a picture source and what it told.
type world struct {
	mu    sync.Mutex
	at    time.Time
	told  []Detection
	takes int
	take  func(camera string) ([]byte, error)
}

func (w *world) now() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.at }
func (w *world) pass(d time.Duration) {
	w.mu.Lock()
	w.at = w.at.Add(d)
	w.mu.Unlock()
}

func start(t *testing.T, db *sql.DB, w *world, opt Options) *Recorder {
	t.Helper()
	opt.DB, opt.Now = db, w.now
	opt.Changed = func(d Detection) { w.mu.Lock(); w.told = append(w.told, d); w.mu.Unlock() }
	opt.Take = func(_ context.Context, cam string, _ time.Time) ([]byte, error) {
		w.mu.Lock()
		w.takes++
		w.mu.Unlock()
		return w.take(cam)
	}
	r, err := Start(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func TestRecorderKeepsTheHistoryHonest(t *testing.T) {
	db := testDB(t)
	w := &world{at: time.UnixMilli(1_000_000_000), take: func(string) ([]byte, error) { return nil, errors.New("throttled") }}
	r := start(t, db, w, Options{Dir: filepath.Join(t.TempDir(), DirName)})
	t0 := ms(w.now())
	r.Feed(true)
	eventually(t, "listening", r.IsListening)
	r.Event(Event{ID: "e1", Camera: "camA", Kinds: []string{"person"}, Start: t0})
	eventually(t, "stored", func() bool { p, _ := r.List(context.Background(), Query{}); return len(p.Detections) == 1 })
	w.pass(time.Minute)
	r.Feed(false)
	eventually(t, "not listening", func() bool { return !r.IsListening() })
	// The event was cut short, and says so.
	p, _ := r.List(context.Background(), Query{})
	if d := p.Detections[0]; d.End != t0+60_000 || !d.EndUnknown || d.Still {
		t.Fatalf("after a break: %+v", d)
	}
	// Ten minutes nobody listened are a gap.
	w.pass(10 * time.Minute)
	r.Feed(true)
	eventually(t, "listening again", r.IsListening)
	r.Event(Event{ID: "e2", Camera: "camA", Kinds: []string{"vehicle"}, Start: ms(w.now())})
	w.pass(time.Minute)
	r.Close()
	spans, err := r.Watched(context.Background(), t0, ms(w.now())+1)
	want := []Span{{t0, t0 + 60_000}, {t0 + 660_000, t0 + 720_000}}
	if err != nil || !reflect.DeepEqual(spans, want) {
		t.Fatalf("watched %v, want %v (%v)", spans, want, err)
	}

	// A crash leaves an event open: the next start closes it at the last
	// moment the gateway is known to have listened.
	if _, err := db.Exec(`UPDATE camera_detections SET ended_at = 0 WHERE event_id = 'e2'`); err != nil {
		t.Fatal(err)
	}
	w.pass(time.Hour)
	r = start(t, db, w, Options{})
	defer r.Close()
	p, _ = r.List(context.Background(), Query{})
	if d := p.Detections[0]; d.End != t0+720_000 || !d.EndUnknown {
		t.Fatalf("after a crash: %+v", d)
	}
}

func TestStillsAreTakenBoundedAndPruned(t *testing.T) {
	db := testDB(t)
	dir := filepath.Join(t.TempDir(), DirName)
	w := &world{at: time.UnixMilli(1_800_000_000_000), take: func(cam string) ([]byte, error) {
		if cam == "camX" {
			return nil, errors.New("throttled")
		}
		return make([]byte, 100), nil
	}}
	r := start(t, db, w, Options{Dir: dir, StillBytes: 250, Days: 30})
	defer r.Close()
	ctx := context.Background()
	add := func(id, cam string) {
		r.Event(Event{ID: id, Camera: cam, Kinds: []string{"person"}, Start: ms(w.now())})
		n := 0
		eventually(t, id+" handled", func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			n = w.takes
			return n > 0
		})
		w.mu.Lock()
		w.takes = 0
		w.mu.Unlock()
	}
	add("a", "camA")
	add("b", "camX") // throttled: the event stands without a picture
	add("c", "camA")
	add("d", "camA")
	stills := func() (out []int64) {
		p, _ := r.List(ctx, Query{})
		for _, d := range p.Detections {
			if d.Still {
				out = append(out, d.ID)
			}
		}
		return out
	}
	// Room for two: the oldest went, its detection stayed.
	eventually(t, "two stills", func() bool { return reflect.DeepEqual(stills(), []int64{4, 3}) })
	if _, err := r.Still(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("the still that went: %v", err)
	}
	if data, err := r.Still(ctx, 4); err != nil || len(data) != 100 {
		t.Errorf("a still: %d %v", len(data), err)
	}
	info, err := os.Stat(filepath.Join(dir, "4.jpg"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v %v", info, err)
	}
	if info, err = os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("directory mode %v %v", info, err)
	}

	// An update of an old event, told late, gets no picture.
	r.Event(Event{ID: "late", Camera: "camA", Kinds: []string{"person"}, Start: ms(w.now().Add(-time.Hour))})
	eventually(t, "late stored", func() bool { p, _ := r.List(ctx, Query{}); return len(p.Detections) == 5 })

	w.pass(31 * 24 * time.Hour)
	add("fresh", "camA")
	eventually(t, "its still", func() bool { return len(stills()) > 0 && stills()[0] == 6 })
	for name, body := range map[string]string{"999.jpg": "x", "notes.txt": "mine"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if gone, _, err := r.PrunePlan(ctx); err != nil || gone != 5 {
		t.Fatalf("plan: %d %v", gone, err)
	}
	gone, _, err := r.Prune(ctx)
	if err != nil || len(gone) != 5 {
		t.Fatalf("pruned %v %v", gone, err)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !reflect.DeepEqual(names, []string{"6.jpg", "notes.txt"}) {
		t.Errorf("left: %v", names)
	}
}
