package housekeeping

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestRetentionTasks_SpecsAndNames(t *testing.T) {
	reg := NewRegistry()
	brain := &BrainArchiveRetentionTask{Care: &DBCare{Targets: func() []DBTarget { return nil }}, Days: DefaultBrainArchiveDays}
	table := &TableRetention{S: Spec{Name: "dlq_retention", Description: "d", Destructive: true, DryRun: true, Policy: PolicyReport}}
	for _, task := range []Task{brain, table} {
		if err := reg.Register(task); err != nil {
			t.Fatal(err)
		}
		s := task.Spec()
		if !s.Destructive || !s.DryRun || s.Policy != PolicyReport {
			t.Errorf("%s: spec %+v: destructive, dry run and report by default required", s.Name, s)
		}
		if _, ok := task.(RetentionPlanner); !ok {
			t.Errorf("%s is not a RetentionPlanner", s.Name)
		}
	}
	// A retention task may not default to deleting.
	on := table.S
	on.Policy = PolicyOn
	if err := Validate(on); err == nil {
		t.Fatal("a retention task defaulting to on was accepted")
	}
	names := ConfigurableTaskNames()
	for _, n := range RetentionTaskNames {
		if !slices.Contains(names, n) {
			t.Errorf("%s not configurable", n)
		}
	}
	if slices.Contains(names, "thread_memo_retention") {
		t.Error("thread memos are kept forever: no task")
	}
}

func TestRetention_KeepForeverDeletesNothing(t *testing.T) {
	ctx := context.Background()
	brain := &BrainArchiveRetentionTask{Care: &DBCare{Targets: func() []DBTarget {
		t.Fatal("days 0 must not open any database")
		return nil
	}}}
	if res := brain.Run(ctx, false); !res.OK || res.Removed != 0 || len(res.Deleted) != 0 {
		t.Fatalf("brain days 0 = %+v", res)
	}
	table := &TableRetention{S: Spec{Name: "x"}, Table: "ingest_dlq"} // no DB: must not be touched
	if res := table.Run(ctx, false); !res.OK || len(res.Deleted) != 0 {
		t.Fatalf("table days 0 = %+v", res)
	}
}

func TestRetryBusy(t *testing.T) {
	calls := 0
	err := RetryBusy(context.Background(), func() error {
		calls++
		if calls < 3 {
			return errors.New("database is locked (5) (SQLITE_BUSY)")
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
	calls = 0
	if err := RetryBusy(context.Background(), func() error { calls++; return errors.New("no such table") }); err == nil || calls != 1 {
		t.Fatalf("a non-busy error was retried: %v, %d", err, calls)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = RetryBusy(ctx, func() error { return errors.New("database is locked") })
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("busy forever: err = %v after %v", err, time.Since(start))
	}
}

func TestRetentionPlan_SetOldest(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var p RetentionPlan
	p.SetOldest(time.Time{}, now)
	if p.Oldest != nil {
		t.Fatal("zero time set")
	}
	p.SetOldest(now.AddDate(0, 0, -200), now)
	if p.Oldest == nil || p.OldestAgeDays != 200 {
		t.Fatalf("plan = %+v", p)
	}
}

func TestAutoVacuumName(t *testing.T) {
	for v, want := range map[int]string{0: "none", 1: "full", 2: "incremental", 7: "unknown(7)"} {
		if got := AutoVacuumName(v); got != want {
			t.Errorf("%d = %q", v, got)
		}
	}
}
