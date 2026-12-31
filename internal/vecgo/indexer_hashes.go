package vecgo

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"

	_ "modernc.org/sqlite"
)

// --- Persistent hash storage ---

// initHashDB opens a SQLite connection for the file_hashes table.
func (idx *Indexer) initHashDB(dbPath string) error {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode%%3Dwal&_pragma=busy_timeout%%3D5000&_pragma=synchronous%%3Dnormal", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open hash db: %w", err)
	}
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS file_hashes (
		path TEXT PRIMARY KEY,
		hash TEXT NOT NULL,
		indexed_at TEXT NOT NULL
	)`)
	if err != nil {
		db.Close()
		return fmt.Errorf("create file_hashes table: %w", err)
	}

	idx.hashDB = db
	return nil
}

// loadHashes populates the in-memory hash map from SQLite. The hash of a file
// the index has nothing of is left out, so the file is indexed again: that is
// how an index that was started over (another embedding model) fills up.
func (idx *Indexer) loadHashes(ctx context.Context) error {
	rows, err := idx.hashDB.QueryContext(ctx, "SELECT path, hash FROM file_hashes")
	if err != nil {
		return fmt.Errorf("query file_hashes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var path, hash string
		if err := rows.Scan(&path, &hash); err != nil {
			return fmt.Errorf("scan file_hashes row: %w", err)
		}
		if idx.svc == nil || idx.svc.Has(path) {
			idx.hashes[path] = hash
		}
	}
	idx.tracked.Store(int64(len(idx.hashes)))
	return rows.Err()
}

// persistHash writes a file hash to SQLite.
func (idx *Indexer) persistHash(ctx context.Context, relPath, hash string) error {
	_, err := idx.hashDB.ExecContext(ctx,
		"INSERT OR REPLACE INTO file_hashes (path, hash, indexed_at) VALUES (?, ?, ?)",
		relPath, hash, time.Now().UTC().Format(time.RFC3339))
	return err
}

// deleteHash removes a file hash from SQLite.
func (idx *Indexer) deleteHash(ctx context.Context, relPath string) error {
	_, err := idx.hashDB.ExecContext(ctx, "DELETE FROM file_hashes WHERE path = ?", relPath)
	return err
}

// deleteHashQuiet removes a persisted hash, logging errors without returning them.
func (idx *Indexer) deleteHashQuiet(ctx context.Context, relPath string) {
	if idx.hashDB == nil {
		return
	}
	if err := idx.deleteHash(ctx, relPath); err != nil {
		log.Printf("vecgo indexer: failed to delete hash for %s: %v", relPath, err)
	}
}
