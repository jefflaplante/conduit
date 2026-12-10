package sqltest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

// gatewayDB creates a migrated gateway.db.
func gatewayDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.db")
	db, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.ConfigureDatabase(db); err != nil {
		t.Fatal(err)
	}
	if err := housekeeping.EnsureSchema(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func opener(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", housekeeping.CareDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, db.Ping()
}

func TestSchema_Idempotent(t *testing.T) {
	db, _ := gatewayDB(t)
	ctx := context.Background()
	if err := housekeeping.EnsureSchema(ctx, db); err != nil {
		t.Fatalf("second EnsureSchema: %v", err)
	}
	if !housekeeping.HasSchema(ctx, db) {
		t.Fatal("HasSchema false")
	}
}

func TestHistory_RecordStatesTrim(t *testing.T) {
	db, _ := gatewayDB(t)
	ctx := context.Background()
	h := housekeeping.NewSQLHistory(db)
	t0 := time.Date(2026, 3, 1, 3, 0, 0, 123456789, time.UTC)
	for i := 0; i < housekeeping.KeepRunsPerTask+5; i++ {
		out := housekeeping.OutcomeOK
		if i%2 == 1 {
			out = housekeeping.OutcomeFailed
		}
		if err := h.Record(ctx, housekeeping.Run{Task: "a_task", Trigger: housekeeping.TriggerCLI, Holder: "cli:x:1",
			Started: t0.Add(time.Duration(i) * time.Minute), Finished: t0.Add(time.Duration(i)*time.Minute + time.Second),
			Outcome: out, Summary: fmt.Sprintf("run %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	details, _ := json.Marshal(map[string]any{"details": map[string]int{"n": 7}})
	if err := h.Record(ctx, housekeeping.Run{Task: "inventory", Trigger: housekeeping.TriggerScheduler, Started: t0, Finished: t0,
		Outcome: housekeeping.OutcomeOK, Details: details}); err != nil {
		t.Fatal(err)
	}
	if err := h.Record(ctx, housekeeping.Run{Task: "b_task", Started: t0, Finished: t0, Outcome: housekeeping.OutcomeOK, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM housekeeping_runs WHERE task = 'a_task'`).Scan(&n); err != nil || n != housekeeping.KeepRunsPerTask {
		t.Fatalf("a_task rows = %d (%v), want %d", n, err, housekeeping.KeepRunsPerTask)
	}
	st, err := h.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := st["a_task"]
	last := housekeeping.KeepRunsPerTask + 4 // odd: failed
	if a.LastRun == nil || a.LastRun.Summary != fmt.Sprintf("run %d", last) || a.FailStreak != 1 ||
		a.LastSuccess == nil || a.LastSuccess.Summary != fmt.Sprintf("run %d", last-1) {
		t.Fatalf("state = %+v / %+v / %d", a.LastRun, a.LastSuccess, a.FailStreak)
	}
	if !a.LastRun.Started.Equal(t0.Add(time.Duration(last) * time.Minute)) {
		t.Fatalf("nanosecond time lost: %v", a.LastRun.Started)
	}
	if _, ok := st["b_task"]; ok {
		t.Fatal("a dry run counted for due-ness")
	}
	inv, err := h.Latest(ctx, "inventory")
	if err != nil || inv == nil || !strings.Contains(string(inv.Details), `"n":7`) {
		t.Fatalf("latest inventory = %+v, %v", inv, err)
	}
	if none, err := h.Latest(ctx, "nothing"); none != nil || err != nil {
		t.Fatalf("latest of unknown = %v, %v", none, err)
	}
	recent, err := h.Recent(ctx, 3)
	if err != nil || len(recent) != 3 || recent[0].Task != "b_task" {
		t.Fatalf("recent = %+v, %v", recent, err)
	}
}

func TestLease_SQL(t *testing.T) {
	db, path := gatewayDB(t)
	ctx := context.Background()
	l := housekeeping.NewSQLLease(db, housekeeping.LeaseName)
	now := time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)

	if err := l.Acquire(ctx, "gw:a:1", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Re-acquire by the holder keeps the original acquisition time.
	if err := l.Acquire(ctx, "gw:a:1", now.Add(10*time.Second), time.Minute); err != nil {
		t.Fatal(err)
	}
	cur, err := l.Current(ctx, now.Add(20*time.Second))
	if err != nil || cur == nil || cur.Holder != "gw:a:1" || !cur.Acquired.Equal(now) || !cur.Expires.Equal(now.Add(70*time.Second)) {
		t.Fatalf("current = %+v, %v", cur, err)
	}
	// A second process (own connection pool) is refused while it is live.
	db2, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	l2 := housekeeping.NewSQLLease(db2, housekeeping.LeaseName)
	err = l2.Acquire(ctx, "cli:b:2", now.Add(30*time.Second), time.Minute)
	var held *housekeeping.LeaseHeldError
	if !errors.As(err, &held) || held.Info.Holder != "gw:a:1" {
		t.Fatalf("contended acquire = %v", err)
	}
	if err := l2.Renew(ctx, "cli:b:2", now.Add(30*time.Second), time.Minute); !errors.Is(err, housekeeping.ErrLeaseHeld) {
		t.Fatalf("renew by non-holder = %v", err)
	}
	if err := l.Renew(ctx, "gw:a:1", now.Add(60*time.Second), time.Minute); err != nil {
		t.Fatalf("renew: %v", err)
	}
	// Expired: the other process takes it, and the old holder cannot renew.
	later := now.Add(5 * time.Minute)
	if err := l2.Acquire(ctx, "cli:b:2", later, time.Minute); err != nil {
		t.Fatalf("acquire expired: %v", err)
	}
	if err := l.Renew(ctx, "gw:a:1", later, time.Minute); err == nil {
		t.Fatal("old holder renewed a lease it lost")
	}
	// Release by a non-holder is a no-op; by the holder frees it.
	_ = l.Release(ctx, "gw:a:1")
	if cur, _ := l.Current(ctx, later); cur == nil || cur.Holder != "cli:b:2" {
		t.Fatalf("non-holder release freed it: %+v", cur)
	}
	_ = l2.Release(ctx, "cli:b:2")
	if cur, _ := l.Current(ctx, later); cur != nil {
		t.Fatalf("not released: %+v", cur)
	}
}

func TestLease_ConcurrentAcquireOneWinner(t *testing.T) {
	_, path := gatewayDB(t)
	ctx := context.Background()
	now := time.Now()
	const n = 8
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins []string
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			db, err := sql.Open("sqlite", database.BuildDSN(path))
			if err != nil {
				t.Error(err)
				return
			}
			defer db.Close()
			holder := fmt.Sprintf("p:%d", i)
			if err := housekeeping.NewSQLLease(db, housekeeping.LeaseName).Acquire(ctx, holder, now, time.Minute); err == nil {
				mu.Lock()
				wins = append(wins, holder)
				mu.Unlock()
			} else if !errors.Is(err, housekeeping.ErrLeaseHeld) {
				t.Errorf("%s: %v", holder, err)
			}
		}(i)
	}
	wg.Wait()
	if len(wins) != 1 {
		t.Fatalf("winners = %v, want exactly one", wins)
	}
}

// ftsDB creates a WAL database with an FTS5 table split into many segments.
func ftsDB(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	db, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE VIRTUAL TABLE notes_fts USING fts5(body)`,
		`INSERT INTO notes_fts(notes_fts, rank) VALUES('automerge', 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 200; i++ {
		if _, err := db.Exec(`INSERT INTO notes (body) VALUES (?)`, fmt.Sprintf("row %d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO notes_fts (body) VALUES (?)`, fmt.Sprintf("synthetic text %d alpha", i)); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestDBCare_TasksOnRealDatabases(t *testing.T) {
	gw, gwPath := gatewayDB(t)
	brainPath := ftsDB(t, "brain.db")
	missing := filepath.Join(t.TempDir(), "search.db")
	targets := []housekeeping.DBTarget{
		{Name: "gateway", Kind: housekeeping.KindGateway, Path: gwPath, DB: gw},
		{Name: "brain", Kind: housekeeping.KindBrain, Path: brainPath},
		{Name: "search", Kind: housekeeping.KindSearch, Path: missing},
	}
	care := &housekeeping.DBCare{Targets: func() []housekeeping.DBTarget { return targets }, Open: opener}
	ctx := context.Background()

	segments := func() int {
		db, err := opener(brainPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM notes_fts_data`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := segments()

	dry := (&housekeeping.FTSOptimizeTask{Care: care}).Run(ctx, true)
	if !dry.OK || segments() != before {
		t.Fatalf("dry merge: %+v (segments %d → %d)", dry, before, segments())
	}
	res := (&housekeeping.FTSOptimizeTask{Care: care, StepPages: 8}).Run(ctx, false)
	if !res.OK || !strings.Contains(res.Summary, "merged FTS5 indexes in 2 database(s)") {
		t.Fatalf("merge: %+v", res)
	}
	if after := segments(); after >= before {
		t.Fatalf("merge did not reduce the index rows: %d → %d", before, after)
	}
	// The gateway's messages_fts is found and merged too.
	outs := res.Details.([]housekeeping.DBOutcome)
	if !strings.Contains(outs[0].Detail, "messages_fts") || !outs[2].Skipped {
		t.Fatalf("outcomes = %+v", outs)
	}

	if res := (&housekeeping.OptimizeTask{Care: care}).Run(ctx, false); !res.OK || !strings.Contains(res.Summary, "optimized 2 database(s)") {
		t.Fatalf("optimize: %+v", res)
	}
	// Over the threshold the checkpoint truncates the WAL.
	if res := (&housekeeping.OptimizeTask{Care: &housekeeping.DBCare{Targets: care.Targets, Open: opener, WALTruncateBytes: 1}}).Run(ctx, false); !res.OK {
		t.Fatalf("optimize truncate: %+v", res)
	} else if outs := res.Details.([]housekeeping.DBOutcome); !strings.Contains(outs[0].Detail, "truncate") {
		t.Fatalf("truncate outcome = %+v", outs)
	}
	if res := (&housekeeping.IntegrityTask{Care: care}).Run(ctx, false); !res.OK || !strings.Contains(res.Summary, "checked 2") {
		t.Fatalf("integrity: %+v", res)
	}
	if res := (&housekeeping.IntegrityTask{Care: care, Full: true}).Run(ctx, false); !res.OK {
		t.Fatalf("full integrity: %+v", res)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("a missing database was created")
	}
}

func TestStatDB_CountsWithoutShadowTables(t *testing.T) {
	path := ftsDB(t, "brain.db")
	st := housekeeping.StatDB(context.Background(), housekeeping.DBTarget{Name: "brain", Kind: housekeeping.KindBrain, Path: path}, opener)
	if !st.Present || st.Error != "" || st.PageSize == 0 || st.PageCount == 0 || st.Bytes == 0 {
		t.Fatalf("stat = %+v", st)
	}
	names := map[string]int64{}
	for _, tc := range st.Tables {
		names[tc.Name] = tc.Rows
	}
	if names["notes"] != 200 || len(names) != 1 {
		t.Fatalf("tables = %+v (FTS5 virtual and shadow tables must be left out)", st.Tables)
	}
}

func TestCareDSN_NeverCreatesOrChangesJournalMode(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "none.db")
	if db, err := opener(missing); err == nil {
		db.Close()
		t.Fatal("opened a missing file")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("CareDSN created a file")
	}
	// A rollback-journal database stays one.
	path := filepath.Join(dir, "plain.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (x)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = opener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("journal mode = %q, %v", mode, err)
	}
}

func TestRunner_EndToEndWithSQLHistoryAndLease(t *testing.T) {
	gw, gwPath := gatewayDB(t)
	reg := housekeeping.NewRegistry()
	targets := func() []housekeeping.DBTarget {
		return []housekeeping.DBTarget{{Name: "gateway", Kind: housekeeping.KindGateway, Path: gwPath, DB: gw}}
	}
	care := &housekeeping.DBCare{Targets: targets, Open: opener}
	coll := &housekeeping.Collector{Targets: targets, Open: opener}
	if err := housekeeping.RegisterPhaseA(reg, care, coll); err != nil {
		t.Fatal(err)
	}
	r := &housekeeping.Runner{Registry: reg, History: housekeeping.NewSQLHistory(gw),
		Lease: housekeeping.NewSQLLease(gw, housekeeping.LeaseName), Holder: "test:1"}
	rep, err := r.Run(context.Background(), housekeeping.Request{Trigger: housekeeping.TriggerScheduler})
	if err != nil || len(rep.Runs) != 4 || rep.Failed() != 0 {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	// Second run: nothing due.
	rep, err = r.Run(context.Background(), housekeeping.Request{Trigger: housekeeping.TriggerScheduler})
	if err != nil || len(rep.Runs) != 0 || len(rep.NotDue) != 4 {
		t.Fatalf("second run = %+v, %v", rep, err)
	}
	// The lease was released.
	if cur, _ := housekeeping.NewSQLLease(gw, housekeeping.LeaseName).Current(context.Background(), time.Now()); cur != nil {
		t.Fatalf("lease still held: %+v", cur)
	}
	prev, err := housekeeping.NewSQLHistory(gw).Latest(context.Background(), "inventory")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := housekeeping.DecodeInventory(prev)
	if err != nil || inv == nil || len(inv.Databases) != 1 || inv.Databases[0].Bytes == 0 {
		t.Fatalf("inventory = %+v, %v", inv, err)
	}
	found := false
	for _, tc := range inv.Databases[0].Tables {
		if tc.Name == "housekeeping_runs" {
			found = true
		}
	}
	if !found {
		t.Fatalf("inventory tables = %+v", inv.Databases[0].Tables)
	}
}
