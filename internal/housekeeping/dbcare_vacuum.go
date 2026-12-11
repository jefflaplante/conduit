package housekeeping

import (
	"context"
	"database/sql"
	"fmt"
)

// Incremental vacuum (Phase C): databases created by this version have
// auto_vacuum = INCREMENTAL (database.CreateIncremental); existing ones
// keep NONE unless the owner converts them. For an INCREMENTAL database
// db_optimize returns at most DefaultIncrementalPages free pages per run
// to the file system with PRAGMA incremental_vacuum(N): one short write,
// unlike VACUUM, which rewrites the whole file. A NONE or FULL database is
// left alone (FULL never keeps free pages).

// DefaultIncrementalPages bounds one incremental vacuum (8 MiB at 4 KiB
// pages).
const DefaultIncrementalPages = 2048

// AutoVacuumName names PRAGMA auto_vacuum's value.
func AutoVacuumName(v int) string {
	switch v {
	case 0:
		return "none"
	case 1:
		return "full"
	case 2:
		return "incremental"
	}
	return fmt.Sprintf("unknown(%d)", v)
}

// incrementalVacuum frees up to limit free pages of an INCREMENTAL
// database. It returns the pages freed (0 for any other mode) and, for a
// dry run, the pages it would free.
func incrementalVacuum(ctx context.Context, db *sql.DB, limit int64, dry bool) (mode string, freed int64, err error) {
	var av int
	if err := db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&av); err != nil {
		return "", 0, err
	}
	mode = AutoVacuumName(av)
	if av != 2 {
		return mode, 0, nil
	}
	var before int64
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&before); err != nil {
		return mode, 0, err
	}
	n := min(before, limit)
	if n <= 0 || dry {
		return mode, n, nil
	}
	// The pragma frees one page per step: read it to the end so every
	// step runs (a single step would free one page).
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, n))
	if err != nil {
		return mode, 0, fmt.Errorf("incremental_vacuum: %w", err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return mode, 0, fmt.Errorf("incremental_vacuum: %w", err)
	}
	rows.Close()
	var after int64
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&after); err != nil {
		return mode, 0, err
	}
	return mode, before - after, nil
}
