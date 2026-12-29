package database

import "testing"

// Migration 37 adds the house placements by its own row (36 is reserved)
// and replays over tables that hold rows.
func TestMigration37_HousePlacements(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 37`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("37 recorded: %d %v", n, err)
	}
	if _, err := db.Exec(`INSERT INTO house_placements (house, entity, floor, x, y, z, updated_at) VALUES ('home', 'light.a', 'ground', 1, 2, 3, 4)`); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	if err := addHousePlacements(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if err := db.QueryRow(`SELECT COUNT(*) FROM house_placements`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("replay lost rows: %d %v", n, err)
	}
}
