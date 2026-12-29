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

// Migration 38 adds what a device is drawn as to rows that are there, and
// replays over it.
func TestMigration38_HousePlacementShows(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	// As migration 37 left it, with a device in it.
	for _, stmt := range []string{
		`ALTER TABLE house_placements DROP COLUMN shows`,
		`DELETE FROM schema_migrations WHERE version = 38`,
		`INSERT INTO house_placements (house, entity, floor, x, y, z, label, updated_at) VALUES ('home', 'switch.a', 'ground', 1, 2, 3, 'Lamp', 4)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE house_placements SET shows = 'switch' WHERE shows = ''`); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	if err := addHousePlacementShows(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	var label, shows string
	if err := db.QueryRow(`SELECT label, shows FROM house_placements`).Scan(&label, &shows); err != nil || label != "Lamp" || shows != "switch" {
		t.Fatalf("row = %q %q %v", label, shows, err)
	}
}

// Migration 39 adds how far outside a device is to rows that are there, and
// replays over it.
func TestMigration39_HousePlacementOutside(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE house_placements DROP COLUMN ox`,
		`ALTER TABLE house_placements DROP COLUMN oy`,
		`DELETE FROM schema_migrations WHERE version = 39`,
		`INSERT INTO house_placements (house, entity, floor, x, y, z, shows, updated_at) VALUES ('home', 'light.a', 'ground', 1, 2, 3, 'light', 4)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var inside bool
	var shows string
	if err := db.QueryRow(`SELECT ox IS NULL AND oy IS NULL, shows FROM house_placements`).Scan(&inside, &shows); err != nil || !inside || shows != "light" {
		t.Fatalf("row = %v %q %v", inside, shows, err)
	}
	if _, err := db.Exec(`UPDATE house_placements SET ox = 0.5, oy = -1`); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	if err := addHousePlacementOutside(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	var ox, oy float64
	if err := db.QueryRow(`SELECT ox, oy FROM house_placements`).Scan(&ox, &oy); err != nil || ox != 0.5 || oy != -1 {
		t.Fatalf("replay changed it: %v %v %v", ox, oy, err)
	}
}

// Migration 40 adds the camera chosen for a door to rows that are there, and
// replays over it.
func TestMigration40_HousePlacementCamera(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE house_placements DROP COLUMN camera`,
		`DELETE FROM schema_migrations WHERE version = 40`,
		`INSERT INTO house_placements (house, entity, floor, x, y, z, ox, oy, updated_at) VALUES ('home', 'lock.a', 'ground', 1, 2, 3, 0.5, -1, 4)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE house_placements SET camera = 'none' WHERE camera = '' AND ox = 0.5`); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	if err := addHousePlacementCamera(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	var camera string
	if err := db.QueryRow(`SELECT camera FROM house_placements`).Scan(&camera); err != nil || camera != "none" {
		t.Fatalf("row = %q %v", camera, err)
	}
}
