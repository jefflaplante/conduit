package sqltest

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

// filledDB makes a database at path (INCREMENTAL when incremental), fills
// it and deletes everything, leaving free pages.
func filledDB(t *testing.T, path string, incremental bool) {
	t.Helper()
	if incremental {
		if err := database.CreateIncremental(path); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE t (x BLOB)`,
		`INSERT INTO t SELECT randomblob(4000) FROM (WITH RECURSIVE r(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM r WHERE i < 300) SELECT i FROM r)`,
		`DELETE FROM t`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func freePages(t *testing.T, path string) int64 {
	t.Helper()
	db, err := opener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int64
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// db_optimize frees at most IncrementalPages free pages of an INCREMENTAL
// database per run, leaves a NONE database's free pages alone, and the
// inventory reports each database's mode.
func TestOptimize_IncrementalVacuumBounded(t *testing.T) {
	dir := t.TempDir()
	inc, none := filepath.Join(dir, "new.db"), filepath.Join(dir, "old.db")
	filledDB(t, inc, true)
	filledDB(t, none, false)
	incFree, noneFree := freePages(t, inc), freePages(t, none)
	if incFree < 200 || noneFree < 200 {
		t.Fatalf("free pages: incremental %d, none %d", incFree, noneFree)
	}
	targets := func() []housekeeping.DBTarget {
		return []housekeeping.DBTarget{{Name: "new", Kind: housekeeping.KindSearch, Path: inc}, {Name: "old", Kind: housekeeping.KindBrain, Path: none}}
	}
	care := &housekeeping.DBCare{Targets: targets, Open: opener, IncrementalPages: 100}
	task := &housekeeping.OptimizeTask{Care: care}
	ctx := context.Background()
	if res := task.Run(ctx, true); !res.OK || !strings.Contains(res.Summary, "would optimize") || freePages(t, inc) != incFree {
		t.Fatalf("dry = %+v", res)
	}
	res := task.Run(ctx, false)
	if !res.OK {
		t.Fatalf("run = %+v", res)
	}
	outs := res.Details.([]housekeeping.DBOutcome)
	if !strings.Contains(outs[0].Detail, "incremental vacuum freed 100 page(s)") || strings.Contains(outs[1].Detail, "incremental") {
		t.Fatalf("outcomes = %+v", outs)
	}
	if got := freePages(t, inc); got != incFree-100 {
		t.Fatalf("incremental free pages %d -> %d, want -100", incFree, got)
	}
	if got := freePages(t, none); got != noneFree {
		t.Fatalf("NONE database changed: %d -> %d", noneFree, got)
	}
	inv := (&housekeeping.Collector{Targets: targets, Open: opener}).Collect(ctx)
	modes := map[string]string{}
	for _, d := range inv.Databases {
		modes[d.Name] = d.AutoVacuum
	}
	if modes["new"] != "incremental" || modes["old"] != "none" {
		t.Fatalf("modes = %v", modes)
	}
}
