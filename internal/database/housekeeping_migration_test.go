package database

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Migration 24 creates the housekeeping tables; replaying it is a no-op.
func TestMigration24_Housekeeping(t *testing.T) {
	db, err := sql.Open("sqlite", BuildDSN(filepath.Join(t.TempDir(), "gateway.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := ConfigureDatabase(db); err != nil {
		t.Fatal(err)
	}
	tables := func() int {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('housekeeping_runs', 'housekeeping_lease')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if tables() != 2 {
		t.Fatal("migration 24 did not create the housekeeping tables")
	}
	if _, err := db.Exec(`INSERT INTO housekeeping_runs (task, via, started_ns, finished_ns, outcome) VALUES ('inventory', 'cli', 1, 2, 'ok')`); err != nil {
		t.Fatal(err)
	}
	// Replay: the row survives, nothing fails.
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 24`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("replay: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM housekeeping_runs`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("replay lost data: %d, %v", n, err)
	}
}

// A migration numbered below the highest applied one, but above
// gaplessThrough, still runs when its row is missing (migration 23 landing
// after 24); up to gaplessThrough the highest applied version decides, as
// before.
func TestMigrationPending_ToleratesAGapAboveGaplessThrough(t *testing.T) {
	applied := map[int]bool{}
	for v := 1; v <= 22; v++ {
		applied[v] = true
	}
	applied[24] = true
	cases := []struct {
		v, current int
		want       bool
	}{
		{23, 24, true},  // the reserved number lands later: runs
		{24, 24, false}, // recorded
		{25, 24, true},  // new
		{5, 22, false},  // old database without every row: max decides
		{22, 22, false},
	}
	delete(applied, 5)
	for _, c := range cases {
		if got := migrationPending(c.v, c.current, applied); got != c.want {
			t.Errorf("migrationPending(%d, %d) = %v, want %v", c.v, c.current, got, c.want)
		}
	}
}
