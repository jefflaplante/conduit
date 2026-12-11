package searchdb

import (
	"database/sql"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"

	"conduit/internal/database"
	_ "modernc.org/sqlite"
)

// SearchDB owns a dedicated search.db for FTS5 indices and optional vector storage.
// This separates search concerns from the main gateway.db, allowing:
// - Independent search index rebuilds without affecting core data
// - Graceful degradation if search DB is unavailable
// - Future vector search integration
type SearchDB struct {
	db        *sql.DB
	path      string
	gatewayDB *sql.DB // Read-only reference for message sync
	mu        sync.RWMutex
}

// NewSearchDB creates a new search database at the given path.
// If searchPath is empty, it derives the path from gatewayDBPath (e.g., gateway.db → gateway.search.db).
func NewSearchDB(searchPath, gatewayDBPath string, gatewayDB *sql.DB) (*SearchDB, error) {
	if searchPath == "" {
		searchPath = deriveSearchDBPath(gatewayDBPath)
	}

	// A new search.db is created with auto_vacuum=INCREMENTAL; an
	// existing one is never changed.
	if err := database.CreateIncremental(searchPath); err != nil {
		log.Printf("search database: created without incremental auto_vacuum: %v", err)
	}
	db, err := sql.Open("sqlite", database.BuildDSN(searchPath))
	if err != nil {
		return nil, fmt.Errorf("failed to open search database: %w", err)
	}

	sdb := &SearchDB{
		db:        db,
		path:      searchPath,
		gatewayDB: gatewayDB,
	}

	sdb.configurePool()

	if err := sdb.runMigrations(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to run search migrations: %w", err)
	}

	log.Printf("SearchDB initialized at %s", searchPath)
	return sdb, nil
}

// DB returns the underlying database connection for use by indexers and searchers.
func (s *SearchDB) DB() *sql.DB {
	return s.db
}

// GatewayDB returns the gateway database reference for message sync.
func (s *SearchDB) GatewayDB() *sql.DB {
	return s.gatewayDB
}

// Path returns the database file path.
func (s *SearchDB) Path() string {
	return s.path
}

// Close closes the database connection.
func (s *SearchDB) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// IsAvailable checks if the search database is operational.
func (s *SearchDB) IsAvailable() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return false
	}
	return s.db.Ping() == nil
}

// configurePool sets connection pool limits. PRAGMAs come from the DSN.
func (s *SearchDB) configurePool() {
	s.db.SetMaxOpenConns(4)
	s.db.SetMaxIdleConns(2)
	s.db.SetConnMaxLifetime(0)
}

// ResolvePath returns the search.db path the gateway opens: searchPath when
// set, otherwise derived from the gateway.db path. conduit-2cxu: used by the
// maintenance CLI to drop pruned sessions from the mirrored messages_fts.
func ResolvePath(searchPath, gatewayDBPath string) string {
	if searchPath != "" {
		return searchPath
	}
	return deriveSearchDBPath(gatewayDBPath)
}

// deriveSearchDBPath creates a search.db path from the gateway.db path.
// Examples:
//   - gateway.db → gateway.search.db
//   - config.telegram.db → config.telegram.search.db
//   - /path/to/data.db → /path/to/data.search.db
func deriveSearchDBPath(gatewayDBPath string) string {
	ext := filepath.Ext(gatewayDBPath)
	base := strings.TrimSuffix(gatewayDBPath, ext)
	return base + ".search" + ext
}
