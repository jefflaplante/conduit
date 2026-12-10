package storetest

import (
	"context"
	"testing"
	"time"

	"conduit/internal/threads"
)

// Due-ness and grace are measured on the trusted clock: a wall clock
// that jumps, runs fast or goes back deletes nothing early; normal
// operation (with restarts) still deletes on schedule; a month of
// downtime recovers by accept-clock.
func TestTrustedClock(t *testing.T) {
	ctx := context.Background()

	t.Run("normal operation deletes on schedule", func(t *testing.T) {
		ss, st := newStores(t)
		dueThread(t, ss, st, "owner", "t-a", 2, 50, 91*day)
		c := newClk()
		enableLongAgo(t, st, c, threads.DeletionOn)
		run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		c.pass(12 * time.Hour)
		c.restart() // a deploy in between
		c.pass(time.Hour)
		run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		c.pass(11*time.Hour + time.Minute)
		if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Deleted != 1 || rep.Clock != "" {
			t.Fatalf("not deleted on schedule: %+v", rep)
		}
	})

	t.Run("+7 days on three consecutive runs deletes nothing", func(t *testing.T) {
		ss, st := newStores(t)
		dueThread(t, ss, st, "owner", "t-a", 2, 50, 85*day) // due only by the wrong clock
		c := newClk()
		enableLongAgo(t, st, c, threads.DeletionOn)
		run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		c.wall = c.wall.Add(7 * day) // the wall clock jumps; no real time passes
		for i := 0; i < 3; i++ {
			c.restart()
			rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
			if rep.Deleted != 0 || rep.Clock == "" || !exists(t, st, "owner", "t-a") {
				t.Fatalf("run %d: %+v", i, rep)
			}
			c.pass(day)
		}
	})

	t.Run("a year fast deletes nothing", func(t *testing.T) {
		ss, st := newStores(t)
		dueThread(t, ss, st, "owner", "t-a", 2, 50, 30*day)
		c := newClk()
		enableLongAgo(t, st, c, threads.DeletionOn)
		run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		c.wall = c.wall.Add(365 * day)
		for i := 0; i < 10; i++ {
			if i%3 == 0 {
				c.restart()
			}
			if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Deleted != 0 || rep.Clock != threads.ClockJump {
				t.Fatalf("run %d: %+v", i, rep)
			}
			c.pass(day)
		}
	})

	t.Run("+47 h between daily runs deletes nothing early", func(t *testing.T) {
		ss, st := newStores(t)
		dueThread(t, ss, st, "owner", "t-a", 2, 50, 88*day) // due in 2 real days
		c := newClk()
		enableLongAgo(t, st, c, threads.DeletionOn)
		p := pruner(st, &fakeSummarizer{}, fakeGate{}, c)
		run(t, p)
		for i := 0; i < 2; i++ {
			c.wall = c.wall.Add(47 * time.Hour) // the wall runs fast
			c.mono += 23 * time.Hour            // a day really passes
			if rep := run(t, p); rep.Deleted != 0 || !exists(t, st, "owner", "t-a") {
				t.Fatalf("run %d: %+v", i, rep)
			}
		}
	})

	t.Run("clock back", func(t *testing.T) {
		ss, st := newStores(t)
		dueThread(t, ss, st, "owner", "t-a", 2, 50, 91*day)
		c := newClk()
		enableLongAgo(t, st, c, threads.DeletionOn)
		run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		c.pass(day + time.Minute)
		c.wall = c.wall.Add(-3 * day)
		c.restart()
		rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		if rep.Clock != threads.ClockBehind || rep.Deleted != 0 || count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due`) != 0 {
			t.Fatalf("clock back: %+v", rep)
		}
	})

	t.Run("month-long downtime recovers by accept-clock", func(t *testing.T) {
		ss, st := newStores(t)
		dueThread(t, ss, st, "owner", "t-a", 2, 50, 60*day) // due after the downtime
		c := newClk()
		enableLongAgo(t, st, c, threads.DeletionOn)
		run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		c.restart()
		c.pass(31 * day)
		if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Clock != threads.ClockJump || rep.Deleted != 0 {
			t.Fatalf("after the downtime: %+v", rep)
		}
		if err := st.AcceptClock(ctx, c.wall); err != nil {
			t.Fatal(err)
		}
		c.restart()
		if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Clock != "" || rep.Deleted != 0 {
			t.Fatalf("right after accept-clock: %+v", rep)
		}
		c.pass(day + time.Minute)
		if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Deleted != 1 {
			t.Fatalf("a day after accept-clock: %+v", rep)
		}
	})
}
