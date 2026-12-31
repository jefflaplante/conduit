package index

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/jefflaplante/vecgo/internal/mathutil"
	"github.com/jefflaplante/vecgo/storage"
)

func randomVectors(r *rand.Rand, n, dims, clusters int) []storage.Vector {
	centers := make([][]float32, clusters)
	for i := range centers {
		centers[i] = make([]float32, dims)
		for j := range centers[i] {
			centers[i][j] = float32(r.NormFloat64()) * 3
		}
	}
	out := make([]storage.Vector, n)
	for i := range out {
		v := make([]float32, dims)
		for j := range v {
			v[j] = float32(r.NormFloat64())
			if clusters > 0 {
				v[j] += centers[i*clusters/n][j] // one cluster after the other
			}
		}
		out[i] = storage.Vector{ID: fmt.Sprint(i), Embedding: v}
	}
	return out
}

// recall is the share of the true k nearest that Search finds.
func recall(t *testing.T, h *HNSW, all, queries []storage.Vector, k int) float64 {
	t.Helper()
	hit, want := 0, 0
	for _, q := range queries {
		exact := append([]storage.Vector(nil), all...)
		sort.Slice(exact, func(i, j int) bool {
			return mathutil.CosineDistance(q.Embedding, exact[i].Embedding) < mathutil.CosineDistance(q.Embedding, exact[j].Embedding)
		})
		near := map[string]bool{}
		for _, v := range exact[:min(k, len(exact))] {
			near[v.ID] = true
		}
		got, err := h.Search(q.Embedding, k)
		if err != nil {
			t.Fatal(err)
		}
		for i, g := range got {
			if near[g.ID] {
				hit++
			}
			if i > 0 && g.Distance < got[i-1].Distance {
				t.Fatal("results are not in order")
			}
		}
		want += len(near)
	}
	return float64(hit) / float64(want)
}

func TestHNSW_Recall(t *testing.T) {
	for _, c := range []struct{ n, clusters int }{{100, 0}, {500, 0}, {2000, 0}, {2000, 20}} {
		t.Run(fmt.Sprintf("%d in %d", c.n, c.clusters), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(1))
			all := randomVectors(r, c.n+40, 64, c.clusters)
			r.Shuffle(len(all), func(i, j int) {
				if c.clusters == 0 {
					all[i], all[j] = all[j], all[i]
				}
			})
			var queries, docs []storage.Vector
			for i, v := range all {
				if i%(len(all)/40) == 0 && len(queries) < 40 {
					queries = append(queries, v)
				} else {
					docs = append(docs, v)
				}
			}
			h := NewHNSW(HNSWConfig{})
			if err := h.Add(docs); err != nil {
				t.Fatal(err)
			}
			if got := recall(t, h, docs, queries, 10); got < 0.95 {
				t.Errorf("recall@10 = %.3f", got)
			}
		})
	}
}

// Editing and removing files must neither cut parts of the graph off nor
// leave anything behind, and a stored graph is the same one.
func TestHNSW_Churn(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	all := randomVectors(r, 1200, 48, 12)
	h := NewHNSW(HNSWConfig{})
	if err := h.Add(all); err != nil {
		t.Fatal(err)
	}
	// Three quarters go, whole groups among them; some come back changed.
	var gone []string
	live := map[string]storage.Vector{}
	for i, v := range all {
		if i < 300 || i%2 == 1 && i < 1100 {
			gone = append(gone, v.ID)
		} else {
			live[v.ID] = v
		}
	}
	for len(gone) > 0 {
		n := min(17, len(gone))
		h.Remove(gone[:n])
		gone = gone[n:]
	}
	for i, v := range randomVectors(r, 1200, 48, 12)[:250] {
		if i%5 == 0 { // replaces one that is there
			v.ID = fmt.Sprint(1100 + i/5)
		}
		live[v.ID] = v
		if err := h.Add([]storage.Vector{v}); err != nil {
			t.Fatal(err)
		}
	}
	if h.Len() != len(live) {
		t.Fatalf("%d vectors, want %d", h.Len(), len(live))
	}
	var docs []storage.Vector
	for _, v := range live {
		docs = append(docs, v)
	}
	if got := recall(t, h, docs, docs[:60], 10); got < 0.95 {
		t.Errorf("recall@10 = %.3f", got)
	}

	data, err := h.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	again := NewHNSW(HNSWConfig{})
	if err := again.Unmarshal(data, docs[1:]); err == nil {
		t.Fatal("a graph over other vectors was accepted")
	}
	if err := again.Unmarshal(data, docs); err != nil {
		t.Fatal(err)
	}
	for _, q := range docs[:20] {
		a, _ := h.Search(q.Embedding, 5)
		b, _ := again.Search(q.Embedding, 5)
		if fmt.Sprint(a) != fmt.Sprint(b) {
			t.Fatalf("%v after a restart, not %v", b, a)
		}
	}
	for _, v := range docs {
		again.Remove([]string{v.ID})
	}
	if got, err := again.Search(docs[0].Embedding, 5); again.Len() != 0 || len(got) != 0 || err != nil {
		t.Fatal(got, err)
	}
	if err := again.Add([]storage.Vector{{ID: "x", Embedding: []float32{1, 0}}}); err != nil {
		t.Fatal("an emptied index takes vectors of any length:", err)
	}
}

func BenchmarkHNSW_Add(b *testing.B) {
	docs := randomVectors(rand.New(rand.NewSource(1)), 5000, 2560, 50)
	for b.Loop() {
		h := NewHNSW(HNSWConfig{})
		h.Add(docs)
	}
}
