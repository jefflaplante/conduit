// Package memberindex is the search-by-meaning index of one household
// member: a small SQLite file in the member's own directory with one
// embedding per piece of their notes, facts and messages. It holds no text,
// only which piece an embedding belongs to and a hash of it; whoever shows
// a hit reads the text from the member's own store and checks the hash, so
// something deleted or changed since is never shown. The file can be
// deleted at any time: it is built again.
//
// Only database/sql is used; the caller registers the driver.
package memberindex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

// FileName is the index's name inside a member's directory.
const FileName = "search-index.db"

// IsFile reports whether base names the index or one of its sidecars.
func IsFile(base string) bool {
	return base == FileName || strings.HasPrefix(base, FileName+"-")
}

// What an embedding is of.
const (
	KindNote    = "note"
	KindFact    = "fact"
	KindMessage = "message"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta (id INTEGER PRIMARY KEY CHECK (id = 1), model TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS vectors (
	kind TEXT NOT NULL, ref TEXT NOT NULL, part INTEGER NOT NULL,
	hash BLOB NOT NULL, vec BLOB NOT NULL,
	PRIMARY KEY (kind, ref, part)) WITHOUT ROWID;`

// Index is an open index file.
type Index struct{ db *sql.DB }

// Open opens the index at path for embeddings of model, creating it when
// create is set (os.ErrNotExist otherwise). An index of another model is
// emptied: its numbers mean nothing to this one.
func Open(ctx context.Context, path, model string, create bool, dsn func(string) string) (*Index, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil && !info.Mode().IsRegular():
		return nil, errors.New("the search index is not a plain file")
	case errors.Is(err, os.ErrNotExist) && create:
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		f.Close()
	case err != nil:
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	x := &Index{db: db}
	if err := x.prepare(ctx, model); err != nil {
		db.Close()
		return nil, err
	}
	return x, nil
}

func (x *Index) prepare(ctx context.Context, model string) error {
	if _, err := x.db.ExecContext(ctx, "PRAGMA secure_delete=ON"); err != nil {
		return err
	}
	if _, err := x.db.ExecContext(ctx, schema); err != nil {
		return err
	}
	var have string
	err := x.db.QueryRowContext(ctx, "SELECT model FROM meta WHERE id = 1").Scan(&have)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if have == model {
		return nil
	}
	return x.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM vectors"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO meta (id, model) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET model = excluded.model", model)
		return err
	})
}

// Close closes the file.
func (x *Index) Close() error { return x.db.Close() }

func (x *Index) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := x.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Hash is the hash of the whole text parts was cut from.
func Hash(parts []string) []byte {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return h.Sum(nil)[:16]
}

// Stored returns the hash of every indexed thing of kind, by ref.
func (x *Index) Stored(ctx context.Context, kind string) (map[string]string, error) {
	rows, err := x.db.QueryContext(ctx, "SELECT ref, hash FROM vectors WHERE kind = ? AND part = 0", kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var ref string
		var hash []byte
		if err := rows.Scan(&ref, &hash); err != nil {
			return nil, err
		}
		out[ref] = string(hash)
	}
	return out, rows.Err()
}

// Remove deletes the embeddings of refs.
func (x *Index) Remove(ctx context.Context, kind string, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	return x.tx(ctx, func(tx *sql.Tx) error {
		for _, ref := range refs {
			if _, err := tx.ExecContext(ctx, "DELETE FROM vectors WHERE kind = ? AND ref = ?", kind, ref); err != nil {
				return err
			}
		}
		return nil
	})
}

// Put replaces the embeddings of ref: one vector per part.
func (x *Index) Put(ctx context.Context, kind, ref string, hash []byte, vecs [][]float32) error {
	return x.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM vectors WHERE kind = ? AND ref = ?", kind, ref); err != nil {
			return err
		}
		for i, v := range vecs {
			if _, err := tx.ExecContext(ctx, "INSERT INTO vectors (kind, ref, part, hash, vec) VALUES (?, ?, ?, ?, ?)", kind, ref, i, hash, pack(v)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Hit is one indexed thing near a query, with its nearest part.
type Hit struct {
	Ref   string
	Part  int
	Hash  string
	Score float64 // cosine similarity
}

// Search returns the limit things of kind nearest to query, best first,
// none less similar than floor.
func (x *Index) Search(ctx context.Context, kind string, query []float32, floor float64, limit int) ([]Hit, error) {
	q := pack(query)
	rows, err := x.db.QueryContext(ctx, "SELECT ref, part, hash, vec FROM vectors WHERE kind = ?", kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	best := map[string]Hit{}
	for rows.Next() {
		var ref string
		var part int
		var hash, vec sql.RawBytes
		if err := rows.Scan(&ref, &part, &hash, &vec); err != nil {
			return nil, err
		}
		score := similarity(q, vec)
		if score < floor {
			continue
		}
		if b, ok := best[ref]; !ok || score > b.Score {
			best[ref] = Hit{Ref: ref, Part: part, Hash: string(hash), Score: score}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Hit, 0, len(best))
	for _, h := range best {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Ref < out[j].Ref
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// pack stores a vector as one signed byte per dimension, scaled to its
// largest one. That loses nothing a ranking would notice and is a quarter
// of the size.
func pack(v []float32) []byte {
	top := 0.0
	for _, f := range v {
		if a := math.Abs(float64(f)); a > top && !math.IsInf(a, 0) {
			top = a
		}
	}
	out := make([]byte, len(v))
	if top == 0 {
		return out
	}
	for i, f := range v {
		if r := math.Round(float64(f) / top * 127); r >= -127 && r <= 127 {
			out[i] = byte(int8(r))
		}
	}
	return out
}

func similarity(a, b []byte) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return -1
	}
	var dot, aa, bb int64
	for i := range a {
		x, y := int64(int8(a[i])), int64(int8(b[i]))
		dot += x * y
		aa += x * x
		bb += y * y
	}
	if aa == 0 || bb == 0 {
		return -1
	}
	return float64(dot) / math.Sqrt(float64(aa)*float64(bb))
}
