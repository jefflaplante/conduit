package database

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// New databases are created with auto_vacuum = INCREMENTAL (owner decision
// 2026-12-10: new databases yes, existing ones only on the owner's
// request). Then housekeeping's db_optimize can return free pages to the
// file system with a bounded PRAGMA incremental_vacuum instead of a full
// VACUUM.
//
// Why a separate step before the normal open: SQLite stores auto_vacuum in
// the file header, and it can only be chosen before the header is written.
// The normal DSN sets journal_mode=WAL on connect, which writes the header
// of a new file, so a DSN-level auto_vacuum after it would do nothing; and
// putting auto_vacuum on every connection would convert an EXISTING
// database at its next VACUUM (database_maintenance runs one), which the
// decision forbids. So the file is created here, once: auto_vacuum set,
// then, inside an IMMEDIATE transaction that first checks the schema is
// empty, a throwaway table is created and dropped, which writes the header
// with the setting. If another process created tables first, nothing is
// changed and the file stays as that process made it.

// CreateIncremental creates the SQLite file at path with auto_vacuum =
// INCREMENTAL when it does not exist yet, so the caller's normal open finds
// a new, empty database with that setting. An existing file (of any size)
// is never touched. Paths that are not plain files (":memory:", "file:"
// URIs, "") and a missing parent directory are left to the caller's open.
// Errors are returned for logging; the caller's open then creates the file
// as before (auto_vacuum NONE), so a failure here never stops a start.
func CreateIncremental(path string) error {
	// '?', '#' and '%' change what a "file:" DSN names; such a path is
	// left to the normal open, so nothing here can name another file.
	if path == "" || strings.HasPrefix(path, "file:") || strings.Contains(path, ":memory:") || strings.ContainsAny(path, "?#%") {
		return nil
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil // exists (or cannot be inspected): never ours to change
	}
	if st, err := os.Stat(filepath.Dir(path)); err != nil || !st.IsDir() {
		return nil
	}
	// The normal opener's DSN builder, without its pragmas (journal_mode
	// WAL would write the header first).
	db, err := sql.Open("sqlite", dsnFor(path, url.Values{"_pragma": []string{"busy_timeout=5000"}}))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	commit := false
	defer func() {
		if !commit {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil // someone else created it first: leave it as it is
	}
	for _, q := range []string{`CREATE TABLE conduit_init_av (x)`, `DROP TABLE conduit_init_av`, `COMMIT`} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	commit = true
	return nil
}
