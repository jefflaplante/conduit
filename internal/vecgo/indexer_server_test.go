package vecgo

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/vecgo/embedding"

	"github.com/jefflaplante/vecgo/embedder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modelServer speaks OpenAI's embeddings API with vectors of dims numbers.
type modelServer struct {
	*httptest.Server
	down   atomic.Bool // see gate
	mu     sync.Mutex
	inputs []string
}

func newModelServer(t *testing.T, dims int) *modelServer {
	s := &modelServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		var data []map[string]any
		for _, text := range in.Input {
			v := make([]float32, dims)
			_, query, _ := strings.Cut(text, "\nQuery: ")
			for _, c := range []byte(cmp.Or(query, text)) {
				v[int(c)%dims]++
			}
			data = append(data, map[string]any{"embedding": v})
		}
		s.mu.Lock()
		s.inputs = append(s.inputs, in.Input...)
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *modelServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.inputs...)
}

// gate is the embedder with a server that can be away, without the pauses
// between the tries of the real one.
type gate struct {
	*embedding.OpenAIEmbedder
	down *atomic.Bool
}

func (g gate) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if g.down.Load() {
		return nil, embedder.ErrUnavailable
	}
	return g.OpenAIEmbedder.Embed(ctx, texts)
}

func (g gate) EmbedQuery(ctx context.Context, q string) ([]float32, error) {
	if g.down.Load() {
		return nil, embedder.ErrUnavailable
	}
	return g.OpenAIEmbedder.EmbedQuery(ctx, q)
}

func startWith(t *testing.T, s *modelServer, model string, dims int, db, workspace string) (*Service, *Indexer) {
	t.Helper()
	e := embedding.NewCompatibleEmbedder(s.URL+"/v1", "", model, dims)
	e.UseQueryPrefix(embedding.QueryPrefix("", model))
	svc, err := NewService(Config{DBPath: db, Embedder: gate{e, &s.down}})
	require.NoError(t, err)
	idx := NewIndexer(svc, IndexerConfig{WorkspaceDir: workspace, DBPath: db, PollInterval: 50 * time.Millisecond})
	require.NoError(t, idx.Start(context.Background()))
	t.Cleanup(func() { idx.Stop(); svc.Close() })
	return svc, idx
}

// Down at the start, the server is asked until it answers; then everything
// is indexed without a restart.
func TestIndexer_ServerDownAtStart(t *testing.T) {
	s := newModelServer(t, 8)
	s.down.Store(true)
	dir := t.TempDir()
	writeTestFile(t, dir, "a.md", "red apples")
	writeTestFile(t, dir, "b.md", "blue plums")
	svc, idx := startWith(t, s, "Qwen3-Embedding-4B", 8, filepath.Join(t.TempDir(), "v.db"), dir)

	require.Eventually(t, func() bool { return idx.Status().Unavailable != "" }, 20*time.Second, 20*time.Millisecond)
	assert.Zero(t, idx.Status().TrackedFiles)
	s.down.Store(false)
	waitForTrackedFiles(t, idx, 2, 20*time.Second)
	assert.Empty(t, idx.Status().Unavailable)

	got, err := svc.Search(context.Background(), "red apples", 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "red apples", got[0].Content)
	for _, in := range s.seen() {
		if strings.HasPrefix(in, "Instruct: ") != strings.HasSuffix(in, "\nQuery: red apples") {
			t.Errorf("sent %q", in)
		}
	}
	last := s.seen()[len(s.seen())-1]
	assert.True(t, strings.HasPrefix(last, "Instruct: "), last)

	// Away later, one search finds out and the next do not wait for it.
	s.down.Store(true)
	_, err = svc.Search(context.Background(), "x", 1)
	require.Error(t, err)
	s.down.Store(false)
	_, err = svc.Search(context.Background(), "x", 1)
	require.ErrorContains(t, err, "not available")
}

// Another model, also one with longer vectors: every file is embedded again
// though none has changed.
func TestIndexer_AnotherModelEmbedsAgain(t *testing.T) {
	dir, db := t.TempDir(), filepath.Join(t.TempDir(), "v.db")
	writeTestFile(t, dir, "a.md", "red apples")
	writeTestFile(t, dir, "b.md", "blue plums")
	small, large := newModelServer(t, 8), newModelServer(t, 24)

	svc, idx := startWith(t, small, "small", 8, db, dir)
	waitForTrackedFiles(t, idx, 2, 10*time.Second)
	idx.Stop()
	require.NoError(t, svc.Close())

	svc, idx = startWith(t, large, "large", 24, db, dir)
	waitForTrackedFiles(t, idx, 2, 10*time.Second)
	got, err := svc.Search(context.Background(), "blue plums", 5)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "blue plums", got[0].Content)
	idx.Stop()
	require.NoError(t, svc.Close())

	// The same model again: nothing to embed.
	n := len(large.seen())
	svc, idx = startWith(t, large, "large", 24, db, dir)
	waitForTrackedFiles(t, idx, 2, 10*time.Second)
	time.Sleep(150 * time.Millisecond)
	assert.Len(t, large.seen(), n)
	got, err = svc.Search(context.Background(), "red apples", 1)
	require.NoError(t, err)
	assert.Equal(t, "red apples", got[0].Content)
}

// panicEmbedder stands for any bug behind the embedder.
type panicEmbedder struct{ slowEmbedder }

func (p *panicEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if strings.Contains(texts[0], "bad") {
		panic("oops")
	}
	return p.slowEmbedder.Embed(ctx, texts)
}

func TestIndexer_PanicIsOneFilesError(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "a.md", "bad")
	writeTestFile(t, dir, "b.md", "good")
	svc, err := NewService(Config{Embedder: &panicEmbedder{}})
	require.NoError(t, err)
	idx := startTestIndexer(t, svc, IndexerConfig{WorkspaceDir: dir})
	res, err := idx.IndexNow(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, res.FilesIndexed)
	assert.Len(t, res.Errors, 1)
}

// Status answers while a file is being embedded.
func TestIndexer_StatusDuringScan(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "a.md", "text")
	svc, err := NewService(Config{Embedder: &slowEmbedder{delay: time.Second}})
	require.NoError(t, err)
	idx := startTestIndexer(t, svc, IndexerConfig{WorkspaceDir: dir})
	done := make(chan struct{})
	go func() { defer close(done); idx.IndexNow(context.Background()) }()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	idx.Status()
	assert.Less(t, time.Since(start), 500*time.Millisecond)
	<-done
}
