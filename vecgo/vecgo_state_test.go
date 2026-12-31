package vecgo

import (
	"context"
	"database/sql"
	"errors"
	"hash/fnv"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wordEmbedder gives every word its own direction, so texts that share words
// are near each other. It stands in for a model of a given name and length.
type wordEmbedder struct {
	name    string
	dims    int
	queries []string
	fail    error
	slow    time.Duration
}

func (w *wordEmbedder) Name() string    { return w.name }
func (w *wordEmbedder) Dimensions() int { return w.dims }
func (w *wordEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	time.Sleep(w.slow)
	if w.fail != nil {
		return nil, w.fail
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, w.dims)
		for _, word := range strings.Fields(strings.ToLower(t)) {
			h := fnv.New64a()
			h.Write([]byte(word))
			r := rand.New(rand.NewSource(int64(h.Sum64())))
			for j := range v {
				v[j] += float32(r.NormFloat64())
			}
		}
		out[i] = v
	}
	return out, nil
}

func openAt(t *testing.T, path string, e *wordEmbedder) *Pipeline {
	t.Helper()
	p, err := NewBuilder().WithSQLite(path).WithEmbedder(e).Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	if err := p.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return p
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func contents(t *testing.T, p *Pipeline, query string) []string {
	t.Helper()
	rs, err := p.Search(context.Background(), query, 20)
	must(t, err)
	var out []string
	for _, r := range rs {
		out = append(out, r.Content)
	}
	return out
}

func rowCount(t *testing.T, path string) (n int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	must(t, db.QueryRow("SELECT COUNT(*) FROM vectors").Scan(&n))
	return n
}

func TestTextSurvivesRestart(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "v.db")
	p := openAt(t, path, &wordEmbedder{name: "m", dims: 32})
	must(t, p.Add(ctx, "a", "red apples", map[string]string{"path": "a"}))
	must(t, p.Save(ctx))
	must(t, p.Close())

	got := contents(t, openAt(t, path, &wordEmbedder{name: "m", dims: 32}), "apples")
	if len(got) != 1 || got[0] != "red apples" {
		t.Fatalf("after a restart: %q", got)
	}
}

func TestEditAndRemoveLeaveNothingBehind(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "v.db")
	e := &wordEmbedder{name: "m", dims: 32}
	p := openAt(t, path, e)
	must(t, p.Add(ctx, "a", "# One\n\nred apples\n\n# Two\n\ngreen pears\n", nil))
	must(t, p.Add(ctx, "b", "blue plums", nil))
	must(t, p.Save(ctx))
	must(t, p.Add(ctx, "a", "yellow lemons", nil))
	if got := contents(t, p, "apples"); len(got) != 2 {
		t.Fatalf("after an edit: %q", got)
	}
	must(t, p.Save(ctx))
	must(t, p.Close())
	if n := rowCount(t, path); n != 2 {
		t.Fatalf("%d rows after an edit", n)
	}

	// Removing works on what an earlier run stored.
	p = openAt(t, path, e)
	must(t, p.Remove(ctx, "a"))
	if got := contents(t, p, "lemons"); len(got) != 1 || got[0] != "blue plums" {
		t.Fatalf("after a removal: %q", got)
	}
	must(t, p.Save(ctx))
	must(t, p.Close())
	if got := contents(t, openAt(t, path, e), "lemons"); len(got) != 1 {
		t.Fatalf("removed entries came back: %q", got)
	}
}

func TestAnotherModelStartsOver(t *testing.T) {
	for _, next := range []*wordEmbedder{
		{name: "m", dims: 48},     // longer: used to panic
		{name: "m", dims: 16},     // shorter
		{name: "other", dims: 32}, // same length: used to mix
	} {
		ctx, path := context.Background(), filepath.Join(t.TempDir(), "v.db")
		p := openAt(t, path, &wordEmbedder{name: "m", dims: 32})
		must(t, p.Add(ctx, "a", "red apples", nil))
		must(t, p.Save(ctx))
		must(t, p.Close())

		p = openAt(t, path, next)
		if got := contents(t, p, "apples"); len(got) != 0 {
			t.Fatalf("%s/%d sees the old model's entries: %q", next.name, next.dims, got)
		}
		must(t, p.Add(ctx, "b", "blue plums", nil))
		must(t, p.Save(ctx))
		must(t, p.Close())
		if got := contents(t, openAt(t, path, next), "plums"); len(got) != 1 || rowCount(t, path) != 1 {
			t.Fatalf("%s/%d after a restart: %q", next.name, next.dims, got)
		}
	}
}

// A file from before the text was stored holds a badly built graph and
// entries without text: it is built again.
func TestOldFileStartsOver(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "v.db")
	db, err := sql.Open("sqlite", path)
	must(t, err)
	for _, q := range []string{
		"CREATE TABLE vectors (id TEXT PRIMARY KEY, embedding BLOB NOT NULL, metadata TEXT)",
		"CREATE TABLE hnsw_graph (id INTEGER PRIMARY KEY CHECK (id = 1), data BLOB NOT NULL)",
		"INSERT INTO vectors VALUES ('a#0', zeroblob(128), '{\"doc_id\":\"a\"}')",
		"INSERT INTO hnsw_graph VALUES (1, x'0102')",
	} {
		_, err := db.Exec(q)
		must(t, err)
	}
	must(t, db.Close())
	p := openAt(t, path, &wordEmbedder{name: "m", dims: 32})
	if p.HasDocument("a") {
		t.Fatal("the old entry was kept")
	}
	must(t, p.Add(ctx, "a", "red apples", nil))
	must(t, p.Save(ctx))
	if got := contents(t, p, "apples"); len(got) != 1 || got[0] != "red apples" {
		t.Fatalf("%q", got)
	}
}

// The graph is derived: without it, or with a damaged one, it is made anew.
func TestDamagedGraphIsRebuilt(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "v.db")
	e := &wordEmbedder{name: "m", dims: 32}
	p := openAt(t, path, e)
	must(t, p.Add(ctx, "a", "red apples", nil))
	must(t, p.Add(ctx, "b", "blue plums", nil))
	must(t, p.Save(ctx))
	must(t, p.Close())
	db, err := sql.Open("sqlite", path)
	must(t, err)
	_, err = db.Exec("UPDATE hnsw_graph SET data = x'00ff00'")
	must(t, err)
	must(t, db.Close())
	if got := contents(t, openAt(t, path, e), "plums"); len(got) != 2 || got[0] != "blue plums" {
		t.Fatalf("%q", got)
	}
}

func TestFailedEmbeddingKeepsTheOldEntry(t *testing.T) {
	ctx := context.Background()
	e := &wordEmbedder{name: "m", dims: 32}
	p, err := NewBuilder().WithEmbedder(e).Build()
	must(t, err)
	must(t, p.Add(ctx, "a", "red apples", nil))
	e.fail = errors.New("away")
	if p.Add(ctx, "a", "yellow lemons", nil) == nil {
		t.Fatal("no error")
	}
	e.fail = nil
	if got := contents(t, p, "apples"); len(got) != 1 || got[0] != "red apples" {
		t.Fatalf("%q", got)
	}
}

func TestVectorsOfAnotherLengthAreRefused(t *testing.T) {
	ctx := context.Background()
	e := &wordEmbedder{name: "m", dims: 32}
	p, err := NewBuilder().WithEmbedder(e).Build()
	must(t, err)
	must(t, p.Add(ctx, "a", "red apples", nil))
	e.dims = 48
	if err := p.Add(ctx, "b", "blue plums", nil); !errors.Is(err, ErrDimMismatch) {
		t.Fatal(err)
	}
	if _, err := p.Search(ctx, "plums", 3); !errors.Is(err, ErrDimMismatch) {
		t.Fatal(err)
	}
}

// Searches do not wait for a file that is being embedded.
func TestSearchWhileEmbedding(t *testing.T) {
	ctx := context.Background()
	e := &wordEmbedder{name: "m", dims: 32}
	p, err := NewBuilder().WithEmbedder(&splitEmbedder{e}).Build()
	must(t, err)
	must(t, p.Add(ctx, "a", "red apples", nil))
	e.slow = time.Second
	done := make(chan error, 1)
	go func() { done <- p.Add(ctx, "b", "blue plums", nil) }()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	_, err = p.Search(ctx, "apples", 1)
	must(t, err)
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("the search waited %v", d)
	}
	must(t, <-done)
	if len(e.queries) != 1 || e.queries[0] != "apples" {
		t.Fatalf("queries are not embedded as queries: %q", e.queries)
	}
}

// splitEmbedder embeds queries on their own path, without the delay.
type splitEmbedder struct{ *wordEmbedder }

func (s *splitEmbedder) EmbedQuery(ctx context.Context, q string) ([]float32, error) {
	s.queries = append(s.queries, q)
	v, err := (&wordEmbedder{dims: s.dims}).Embed(ctx, []string{q})
	return v[0], err
}
