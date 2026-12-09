package entities

import (
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

type histClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *histClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *histClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func reading(id, state string, at time.Time) Entity {
	return Entity{ID: id, State: state, Available: true, UpdatedAt: at}
}

const power = "sensor.desk_plug_power"

func TestHistoryAppendsOnChangeOnly(t *testing.T) {
	clk := &histClock{t: time.Unix(1000, 0)}
	h := NewHistory(HistoryOptions{Now: clk.Now})
	t0 := clk.Now()
	// Not tracked yet: ignored.
	h.Record([]Entity{reading(power, "1", t0)})
	if h.Points(power) != nil {
		t.Fatal("recorded an untracked entity")
	}
	if added := h.Reference([]string{power}); !reflect.DeepEqual(added, []string{power}) {
		t.Fatalf("added %v", added)
	}
	for i, st := range []string{"10", "10", "10.0", "11", "on", "unknown", "11", "NaN", "Inf", "12"} {
		h.Record([]Entity{reading(power, st, t0.Add(time.Duration(i)*time.Second))})
	}
	// Unavailable readings are not recorded.
	h.Record([]Entity{{ID: power, State: "99", UpdatedAt: t0.Add(time.Minute)}})
	if got := h.Points(power); !reflect.DeepEqual(got, []float64{10, 11, 12}) {
		t.Fatalf("points %v", got)
	}
	// An older reading arriving late is not put last.
	h.Record([]Entity{reading(power, "5", t0)})
	if got := h.Points(power); !reflect.DeepEqual(got, []float64{10, 11, 12}) {
		t.Fatalf("late reading appended: %v", got)
	}
	// Points is a copy.
	h.Points(power)[0] = 42
	if h.Points(power)[0] != 10 {
		t.Fatal("Points shares its slice")
	}
}

func TestHistoryCapsPoints(t *testing.T) {
	clk := &histClock{t: time.Unix(1000, 0)}
	h := NewHistory(HistoryOptions{Now: clk.Now})
	h.Reference([]string{power})
	for i := 0; i < 300; i++ {
		h.Record([]Entity{reading(power, strconv.Itoa(i), clk.Now().Add(time.Duration(i)))})
	}
	got := h.Points(power)
	if len(got) != DefaultHistoryPoints || got[0] != 180 || got[len(got)-1] != 299 {
		t.Fatalf("len %d first %v last %v", len(got), got[0], got[len(got)-1])
	}
}

func TestHistoryGraceAndExpiry(t *testing.T) {
	clk := &histClock{t: time.Unix(1000, 0)}
	h := NewHistory(HistoryOptions{Now: clk.Now, Grace: 10 * time.Minute})
	h.Reference([]string{power})
	h.Record([]Entity{reading(power, "1", clk.Now())})
	// Left out (a tab switch): kept through the grace period.
	clk.Add(9 * time.Minute)
	if added := h.Reference(nil); added != nil {
		t.Fatalf("added %v", added)
	}
	if h.Points(power) == nil {
		t.Fatal("dropped within the grace period")
	}
	// Referenced again: the grace restarts, the series is not re-added.
	if added := h.Reference([]string{power}); added != nil {
		t.Fatalf("re-added %v", added)
	}
	clk.Add(10 * time.Minute)
	h.Reference(nil)
	if h.Points(power) == nil {
		t.Fatal("dropped at exactly the grace period")
	}
	clk.Add(time.Second)
	h.Reference(nil)
	if h.Points(power) != nil || h.Tracked() != 0 {
		t.Fatal("kept after the grace period")
	}
}

func TestHistoryEntityCap(t *testing.T) {
	clk := &histClock{t: time.Unix(1000, 0)}
	h := NewHistory(HistoryOptions{Now: clk.Now, MaxEntities: 3})
	ids := func(names ...string) []string {
		var out []string
		for _, n := range names {
			out = append(out, "sensor."+n)
		}
		return out
	}
	h.Reference(ids("a", "b", "c"))
	clk.Add(time.Second)
	h.Reference(ids("b", "c")) // a is now the least recently referenced
	clk.Add(time.Second)
	if added := h.Reference(ids("b", "c", "d")); !reflect.DeepEqual(added, ids("d")) {
		t.Fatalf("added %v", added)
	}
	if h.Tracked() != 3 {
		t.Fatalf("tracked %d", h.Tracked())
	}
	h.Record([]Entity{reading("sensor.a", "1", clk.Now()), reading("sensor.d", "1", clk.Now())})
	if h.Points("sensor.a") != nil || h.Points("sensor.d") == nil {
		t.Fatal("evicted the wrong series")
	}
	// More ids in one call than the cap: those in the call are never
	// evicted for each other; the rest are not tracked, deterministically.
	added := h.Reference(ids("b", "c", "d", "e", "f"))
	if added != nil || h.Tracked() != 3 {
		t.Fatalf("added %v tracked %d", added, h.Tracked())
	}
	// Repeating the call does not thrash.
	h.Reference(ids("b", "c", "d", "e", "f"))
	if h.Points("sensor.d") == nil {
		t.Fatal("thrashed")
	}
	// Invalid ids are never tracked.
	h2 := NewHistory(HistoryOptions{Now: clk.Now})
	if added := h2.Reference([]string{"Not An Id"}); added != nil {
		t.Fatalf("added %v", added)
	}
}

// The registry subscriber path records, and the registry never stores a
// history a source tried to set.
func TestHistoryFromRegistry(t *testing.T) {
	clock := newClock()
	src := &fakeSource{name: "a"}
	r := newTestRegistry(t, RegistryOptions{Now: clock.Now}, src)
	h := NewHistory(HistoryOptions{Now: clock.Now})
	r.Subscribe(h.OnChange)
	rec := recordBatches(t, r)
	h.Reference([]string{power})
	for _, v := range []string{"3", "4", "4", "5"} {
		must(t, r.Apply("a", []Entity{{ID: power, State: v, Available: true, History: []float64{99}}}, nil))
		rec.all() // wait for delivery
	}
	if got := h.Points(power); !reflect.DeepEqual(got, []float64{3, 4, 5}) {
		t.Fatalf("points %v", got)
	}
	if e := mustGet(t, r, power); e.History != nil {
		t.Fatalf("registry kept a source's history: %v", e.History)
	}
	if snap := r.Snapshot([]string{power}); snap[0].History != nil {
		t.Fatalf("snapshot carries history: %v", snap[0].History)
	}
}

// Record on the dispatcher, Reference and Points on the pusher: run them
// together under -race.
func TestHistoryConcurrent(t *testing.T) {
	clk := &histClock{t: time.Unix(1000, 0)}
	h := NewHistory(HistoryOptions{Now: clk.Now, MaxEntities: 8})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				id := fmt.Sprintf("sensor.s%d", i%12)
				h.Record([]Entity{reading(id, strconv.Itoa(i), time.Unix(int64(i), 0))})
			}
		}(w)
	}
	for i := 0; i < 2000; i++ {
		var ids []string
		for j := 0; j < 10; j++ {
			ids = append(ids, fmt.Sprintf("sensor.s%d", (i+j)%12))
		}
		h.Reference(ids)
		for _, id := range ids {
			if p := h.Points(id); len(p) > DefaultHistoryPoints {
				t.Errorf("%s has %d points", id, len(p))
			}
		}
		clk.Add(time.Second)
	}
	close(stop)
	wg.Wait()
	if h.Tracked() > 8 {
		t.Fatalf("tracked %d", h.Tracked())
	}
}
