package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func autoVacuum(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// A new database is created INCREMENTAL, the normal open and the
// migrations then work on it (WAL included), and the throwaway table is
// gone.
func TestCreateIncremental_NewDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	if err := CreateIncremental(path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := ConfigureDatabase(db); err != nil {
		t.Fatal(err)
	}
	var mode string
	var av, leftover int
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v", mode, err)
	}
	if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&av); err != nil || av != 2 {
		t.Fatalf("auto_vacuum = %d, %v", av, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'conduit_init_av'`).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("throwaway table left: %d, %v", leftover, err)
	}
}

// An existing database is never converted: not by CreateIncremental, and
// not by a later VACUUM on the normal DSN (no auto_vacuum on connect).
func TestCreateIncremental_ExistingDatabaseUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (x)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateIncremental(path); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("CreateIncremental changed an existing file")
	}
	db, err = sql.Open("sqlite", BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if v := autoVacuum(t, path); v != 0 {
		t.Fatalf("existing database converted to %d", v)
	}
	// An empty existing file is not ours either.
	empty := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CreateIncremental(empty); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(empty); fi.Size() != 0 {
		t.Fatal("an existing empty file was written")
	}
}

func TestCreateIncremental_SkipsNonFiles(t *testing.T) {
	for _, p := range []string{"", ":memory:", "file::memory:?cache=shared", filepath.Join(t.TempDir(), "missing", "x.db")} {
		if err := CreateIncremental(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	if _, err := os.Stat(":memory:"); err == nil {
		t.Fatal("a file named :memory: was created")
	}
}
