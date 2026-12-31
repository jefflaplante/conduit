package embedding

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jefflaplante/vecgo/embedder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryPrefix(t *testing.T) {
	for _, m := range []string{"Qwen3-Embedding-4B-4bit-DWQ", "qwen3-embedding:0.6b", "harrier-oss-v1-0.6b"} {
		assert.True(t, strings.HasSuffix(QueryPrefix("", m), "\nQuery: "), m)
		assert.Empty(t, QueryPrefix(NoQueryPrefix, m))
		assert.Equal(t, "q: ", QueryPrefix("q: ", m))
	}
	for _, m := range []string{"", "nomic-embed-text", "text-embedding-3-small", "qwen3-32b"} {
		assert.Empty(t, QueryPrefix("", m), m)
	}
}

// Both embedders put the prefix before a query and nothing before a text, and
// send a query once.
func TestEmbedQuery(t *testing.T) {
	var got []string
	calls, fail := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var in struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = in.Input
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{map[string]any{"embedding": []float32{1, 0}}}, "embeddings": [][]float32{{1, 0}},
		})
	}))
	defer srv.Close()
	a, b := NewCompatibleEmbedder(srv.URL, "", "m", 2), NewOllamaEmbedder(srv.URL, "m", 2)
	a.UseQueryPrefix("q: ")
	b.UseQueryPrefix("q: ")
	for _, e := range []embedder.Embedder{a, b} {
		fail = false
		v, err := embedder.Query(context.Background(), e, "x")
		require.NoError(t, err)
		assert.Equal(t, []float32{1, 0}, v)
		assert.Equal(t, []string{"q: x"}, got)
		_, err = e.Embed(context.Background(), []string{"x"})
		require.NoError(t, err)
		assert.Equal(t, []string{"x"}, got)

		calls, fail = 0, true
		_, err = embedder.Query(context.Background(), e, "x")
		assert.ErrorIs(t, err, embedder.ErrUnavailable)
		assert.Equal(t, 1, calls)
	}
	srv.Close()
	_, err := embedder.Query(context.Background(), a, "x")
	assert.ErrorIs(t, err, embedder.ErrUnavailable, "connection refused")
}
