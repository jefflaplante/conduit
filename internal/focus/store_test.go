package focus

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"conduit/internal/database"
)

func testStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "g.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	return NewStore(db, func() time.Time { return now }), db
}

func change(op string, base int64, at time.Time, s State) Update {
	return Update{OpID: op, BaseRev: base, ActedAt: at.UnixMilli(), DeviceID: "device-" + op, State: s}
}

func TestApply(t *testing.T) {
	st, _ := testStore(t)
	ctx := context.Background()
	if r, err := st.Get(ctx, "owner"); err != nil || r.Rev != 0 {
		t.Fatalf("empty: %+v %v", r, err)
	}
	before, r, err := st.Apply(ctx, "owner", change("a", 0, now, running(time.Minute)))
	if err != nil || r.Rev != 1 || before.Rev != 0 || r.By != "device-a" || r.State != running(time.Minute) {
		t.Fatalf("%+v %v", r, err)
	}
	// The same change again: its answer was lost.
	if b, again, err := st.Apply(ctx, "owner", change("a", 0, now, running(time.Minute))); err != nil || again != r || b != again {
		t.Fatalf("repeat: %+v %v", again, err)
	}
	// From an older revision: refused, with the current state.
	if _, cur, err := st.Apply(ctx, "owner", change("b", 0, now, ready())); !errors.Is(err, ErrConflict) || cur != r {
		t.Fatalf("stale: %+v %v", cur, err)
	}
	// A clock ahead is held to now, one behind still comes after.
	_, r, _ = st.Apply(ctx, "owner", change("c", 1, now.Add(time.Hour), ready()))
	if r.ActedAt != now.UnixMilli()+1 {
		t.Fatalf("acted_at %d", r.ActedAt-now.UnixMilli())
	}
	_, r2, _ := st.Apply(ctx, "owner", change("d", 2, now.Add(-time.Hour), ready()))
	if r2.ActedAt != r.ActedAt+1 || r2.Rev != 3 {
		t.Fatalf("%+v", r2)
	}
	// Another person's is their own.
	if other, _ := st.Get(ctx, "m_x"); other.Rev != 0 {
		t.Fatal("shared between people")
	}
}

func TestCountNeverGoesDownWithinADay(t *testing.T) {
	st, _ := testStore(t)
	ctx := context.Background()
	s := ready()
	s.Completed = 3
	st.Apply(ctx, "owner", change("a", 0, now, s))
	low := ready()
	low.Completed = 2
	if _, r, _ := st.Apply(ctx, "owner", change("b", 1, now, low)); r.State.Completed != 3 {
		t.Fatalf("lost a session: %+v", r.State)
	}
	// Only the count: who changed the timer last, and what it does, stay.
	up := running(time.Minute)
	up.Completed = 5
	u := change("c", 2, now, up)
	u.CountOnly = true
	_, r, err := st.Apply(ctx, "owner", u)
	if err != nil || r.Rev != 3 || r.State.Completed != 5 || r.State.State != Ready || r.By != "device-b" {
		t.Fatalf("%+v %v", r, err)
	}
	u.OpID, u.BaseRev = "d", 3
	if _, r, _ := st.Apply(ctx, "owner", u); r.Rev != 3 {
		t.Fatal("a count that is no higher made a revision")
	}
	// A new day begins again.
	next := ready()
	next.Day = "2026-01-07"
	if _, r, _ := st.Apply(ctx, "owner", change("e", 3, now, next)); r.State.Completed != 0 || r.State.Day != "2026-01-07" {
		t.Fatalf("%+v", r.State)
	}
}

func TestOneOfManyChangesFromOneRevisionWins(t *testing.T) {
	st, _ := testStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := st.Apply(context.Background(), "owner", change(string(rune('a'+i)), 0, now, ready())); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d changes won", won)
	}
}

func TestMarkAlertedOnce(t *testing.T) {
	st, _ := testStore(t)
	ctx := context.Background()
	st.Apply(ctx, "owner", change("a", 0, now, running(time.Minute)))
	if ok, _ := st.MarkAlerted(ctx, "owner", 2, 99); ok {
		t.Fatal("another revision's end")
	}
	if ok, err := st.MarkAlerted(ctx, "owner", 1, 99); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := st.MarkAlerted(ctx, "owner", 1, 99); ok {
		t.Fatal("told twice")
	}
}
