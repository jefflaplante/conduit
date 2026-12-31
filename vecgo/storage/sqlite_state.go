package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Change is what a save writes, all of it or nothing.
type Change struct {
	Put    []Vector
	Delete []string
	Graph  []byte
	Model  string // what made the embeddings
}

// addState brings a file from before texts and the model were stored up to
// date. Its entries stay without a text, which Complete tells.
func (s *SQLite) addState() error {
	if _, err := s.db.Exec("CREATE TABLE IF NOT EXISTS vector_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		return err
	}
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('vectors') WHERE name = 'content'").Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := s.db.Exec("ALTER TABLE vectors ADD COLUMN content TEXT")
	return err
}

// Apply writes a change in one transaction.
func (s *SQLite) Apply(ctx context.Context, c Change) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := deleteVectors(ctx, tx, c.Delete); err != nil {
			return err
		}
		if err := putVectors(ctx, tx, c.Put); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO hnsw_graph (id, data) VALUES (1, ?)", c.Graph); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO vector_meta (key, value) VALUES ('model', ?)", c.Model)
		return err
	})
}

// Model returns what made the stored embeddings, "" when that is not known,
// and whether every one of them has its text.
func (s *SQLite) Model(ctx context.Context) (model string, complete bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT value FROM vector_meta WHERE key = 'model'").Scan(&model)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	var without bool
	err = s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM vectors WHERE content IS NULL)").Scan(&without)
	return model, !without, err
}

// Reset deletes every vector and the graph.
func (s *SQLite) Reset(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM vectors; DELETE FROM hnsw_graph; DELETE FROM vector_meta")
		return err
	})
}

func (s *SQLite) tx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func putVectors(ctx context.Context, tx *sql.Tx, vectors []Vector) error {
	stmt, err := tx.PrepareContext(ctx,
		"INSERT OR REPLACE INTO vectors (id, embedding, metadata, content) VALUES (?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, v := range vectors {
		var meta []byte
		if v.Metadata != nil {
			if meta, err = json.Marshal(v.Metadata); err != nil {
				return fmt.Errorf("metadata of %s: %w", v.ID, err)
			}
		}
		if _, err := stmt.ExecContext(ctx, v.ID, encodeFloat32Slice(v.Embedding), meta, v.Content); err != nil {
			return err
		}
	}
	return nil
}

func deleteVectors(ctx context.Context, tx *sql.Tx, ids []string) error {
	stmt, err := tx.PrepareContext(ctx, "DELETE FROM vectors WHERE id = ?")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			return err
		}
	}
	return nil
}
