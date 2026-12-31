package vecgo

import (
	"context"
	"fmt"
	"sync"

	"github.com/jefflaplante/vecgo/chunker"
	"github.com/jefflaplante/vecgo/embedder"
	"github.com/jefflaplante/vecgo/index"
	"github.com/jefflaplante/vecgo/internal/mathutil"
	"github.com/jefflaplante/vecgo/storage"
)

// Version of the vecgo library
const Version = "0.1.0"

// Result represents a search result.
type Result struct {
	ID       string
	Score    float32
	Content  string
	Metadata map[string]string
}

// Document represents a document to index.
type Document struct {
	ID       string
	Content  string
	Metadata map[string]string
}

// Pipeline ties all layers together.
type Pipeline struct {
	chunker  chunker.Chunker
	embedder embedder.Embedder
	index    *index.HNSW
	sqlite   *storage.SQLite

	chunks map[string]storage.Vector // by chunk ID
	docs   map[string][]string       // document ID -> its chunk IDs

	// What the file does not have yet (kept only with a file).
	unsaved map[string]bool // chunk IDs; false = deleted
	dirty   bool

	mu     sync.RWMutex
	adding sync.Mutex // one Add or Remove at a time; taken before mu
}

// Builder configures a Pipeline.
type Builder struct {
	chunker    chunker.Chunker
	embedder   embedder.Embedder
	sqlitePath string
	hnswM      int
	hnswEfC    int
	hnswEfS    int
}

// NewBuilder creates a new Pipeline builder.
func NewBuilder() *Builder {
	return &Builder{
		hnswM:   16,
		hnswEfC: 200,
		hnswEfS: 50,
	}
}

// WithChunker sets the chunker.
func (b *Builder) WithChunker(c chunker.Chunker) *Builder {
	b.chunker = c
	return b
}

// WithEmbedder sets the embedder.
func (b *Builder) WithEmbedder(e embedder.Embedder) *Builder {
	b.embedder = e
	return b
}

// WithSQLite enables SQLite persistence.
func (b *Builder) WithSQLite(path string) *Builder {
	b.sqlitePath = path
	return b
}

// WithHNSW configures HNSW parameters.
func (b *Builder) WithHNSW(m, efConstruction, efSearch int) *Builder {
	b.hnswM = m
	b.hnswEfC = efConstruction
	b.hnswEfS = efSearch
	return b
}

// Build creates the Pipeline.
func (b *Builder) Build() (*Pipeline, error) {
	p := &Pipeline{
		chunks:  make(map[string]storage.Vector),
		docs:    make(map[string][]string),
		unsaved: make(map[string]bool),
	}

	// Set defaults
	if b.chunker == nil {
		p.chunker = chunker.NewMarkdown(500)
	} else {
		p.chunker = b.chunker
	}

	if b.embedder == nil {
		p.embedder = embedder.NewTFIDF(4096)
	} else {
		p.embedder = b.embedder
	}

	p.index = index.NewHNSW(index.HNSWConfig{
		M:              b.hnswM,
		EfConstruction: b.hnswEfC,
		EfSearch:       b.hnswEfS,
	})

	if b.sqlitePath != "" {
		sqlite, err := storage.NewSQLite(b.sqlitePath)
		if err != nil {
			return nil, fmt.Errorf("failed to open SQLite: %w", err)
		}
		p.sqlite = sqlite
	}

	return p, nil
}

// Quick creates a Pipeline with sensible defaults.
func Quick() (*Pipeline, error) {
	return NewBuilder().Build()
}

// QuickWithPath creates a Pipeline with SQLite persistence.
func QuickWithPath(dbPath string) (*Pipeline, error) {
	return NewBuilder().WithSQLite(dbPath).Build()
}

// embedBatch is how many chunks are embedded in one request, so that a long
// document does not become a request that takes minutes.
const embedBatch = 32

// Add indexes a document, in place of what was indexed under its ID. When it
// fails, that stays.
func (p *Pipeline) Add(ctx context.Context, id, text string, meta map[string]string) error {
	p.adding.Lock()
	defer p.adding.Unlock()

	chunks := p.chunker.ChunkWithMetadata(text, meta)
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Content
	}

	// This can take long: searches go on meanwhile.
	embeddings, err := p.embed(ctx, texts)
	if err != nil {
		return fmt.Errorf("embedding failed: %w", err)
	}

	vectors := make([]storage.Vector, len(chunks))
	for i, c := range chunks {
		chunkMeta := make(map[string]string, len(c.Metadata)+2)
		for k, v := range c.Metadata {
			chunkMeta[k] = v
		}
		chunkMeta["doc_id"] = id
		chunkMeta["chunk_index"] = fmt.Sprintf("%d", i)
		vectors[i] = storage.Vector{
			ID:        fmt.Sprintf("%s#%d", id, i),
			Embedding: mathutil.Unit(embeddings[i]), // shared with the index
			Metadata:  chunkMeta,
			Content:   c.Content,
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// The index replaces chunks it has; only then the ones past the new end go.
	if err := p.index.Add(vectors); err != nil {
		return fmt.Errorf("indexing failed: %w", err)
	}
	if old := p.docs[id]; len(old) > len(vectors) {
		p.dropChunks(old[len(vectors):])
	}
	p.keep(id, vectors)
	return nil
}

func (p *Pipeline) embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for len(out) < len(texts) {
		batch := texts[len(out):min(len(out)+embedBatch, len(texts))]
		got, err := p.embedder.Embed(ctx, batch)
		if err != nil {
			return nil, err
		}
		if len(got) != len(batch) {
			return nil, fmt.Errorf("%d vectors for %d texts", len(got), len(batch))
		}
		out = append(out, got...)
	}
	return out, nil
}

// keep records vectors as the chunks of document id, in order.
func (p *Pipeline) keep(id string, vectors []storage.Vector) {
	ids := make([]string, len(vectors))
	for i, v := range vectors {
		ids[i] = v.ID
		p.chunks[v.ID] = v
		p.changed(v.ID, true)
	}
	if len(ids) == 0 {
		delete(p.docs, id)
	} else {
		p.docs[id] = ids
	}
}

func (p *Pipeline) dropChunks(ids []string) {
	p.index.Remove(ids)
	for _, id := range ids {
		delete(p.chunks, id)
		p.changed(id, false)
	}
}

func (p *Pipeline) changed(chunkID string, there bool) {
	if p.sqlite != nil {
		p.unsaved[chunkID] = there
		p.dirty = true
	}
}

// HasDocument reports whether anything is indexed under id.
func (p *Pipeline) HasDocument(id string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.docs[id]) > 0
}

// AddBatch indexes multiple documents.
func (p *Pipeline) AddBatch(ctx context.Context, docs []Document) error {
	for _, doc := range docs {
		if err := p.Add(ctx, doc.ID, doc.Content, doc.Metadata); err != nil {
			return err
		}
	}
	return nil
}

// Search finds similar documents.
func (p *Pipeline) Search(ctx context.Context, query string, k int) ([]Result, error) {
	if p.index.Len() == 0 {
		return nil, nil
	}
	vector, err := embedder.Query(ctx, p.embedder, query)
	if err != nil {
		return nil, fmt.Errorf("query embedding failed: %w", err)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	results, err := p.index.Search(vector, k)
	if err != nil {
		return nil, err
	}
	out := make([]Result, len(results))
	for i, r := range results {
		out[i] = Result{
			ID:       r.ID,
			Score:    1 - r.Distance, // Convert distance to similarity
			Content:  p.chunks[r.ID].Content,
			Metadata: r.Metadata,
		}
	}
	return out, nil
}

// Remove removes documents by ID.
func (p *Pipeline) Remove(ctx context.Context, ids ...string) error {
	p.adding.Lock()
	defer p.adding.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		p.dropChunks(p.docs[id])
		delete(p.docs, id)
	}
	return nil
}

// model names what makes the embeddings. Those of another model, or of
// another length, cannot be compared with them.
func (p *Pipeline) model() string {
	if _, ok := p.embedder.(*embedder.TFIDF); ok {
		return p.embedder.Name() // its length depends on the texts
	}
	return fmt.Sprintf("%s/%d", p.embedder.Name(), p.embedder.Dimensions())
}

// Save writes what changed since the last Save to SQLite.
func (p *Pipeline) Save(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sqlite == nil || !p.dirty {
		return nil
	}

	graph, err := p.index.Marshal()
	if err != nil {
		return err
	}
	c := storage.Change{Graph: graph, Model: p.model()}
	for id, there := range p.unsaved {
		if there {
			c.Put = append(c.Put, p.chunks[id])
		} else {
			c.Delete = append(c.Delete, id)
		}
	}
	if err := p.sqlite.Apply(ctx, c); err != nil {
		return err
	}
	p.unsaved, p.dirty = make(map[string]bool), false
	return nil
}

// Load restores the index from SQLite, into a new Pipeline. What another
// embedding model made is deleted, as is what a version that did not store
// the texts left: HasDocument then says that those documents are to be added
// again.
func (p *Pipeline) Load(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sqlite == nil {
		return nil
	}

	model, complete, err := p.sqlite.Model(ctx)
	if err != nil {
		return err
	}
	if model != p.model() || !complete {
		return p.sqlite.Reset(ctx)
	}
	vectors, err := p.sqlite.Load(ctx)
	if err != nil {
		return err
	}
	if t, ok := p.embedder.(*embedder.TFIDF); ok && len(vectors) > 0 {
		// Its vocabulary is not stored: learn it again from the texts.
		texts := make([]string, len(vectors))
		for i, v := range vectors {
			texts[i] = v.Content
		}
		t.Train(texts)
		embeddings, err := t.Embed(ctx, texts)
		if err != nil {
			return err
		}
		for i := range vectors {
			vectors[i].Embedding = embeddings[i]
		}
	}

	chunks, docs, ok := group(vectors)
	if !ok {
		return p.sqlite.Reset(ctx)
	}

	graph, err := p.sqlite.LoadGraph(ctx)
	if err != nil {
		return err
	}
	if p.index.Unmarshal(graph, vectors) != nil {
		// The graph only makes searches fast. Without a good one, make it anew.
		if err := p.index.Add(vectors); err != nil {
			return p.sqlite.Reset(ctx)
		}
		p.dirty = true
	}
	p.chunks, p.docs = chunks, docs
	return nil
}

// group sorts stored chunks by document. It is false when a document lacks
// one.
func group(vectors []storage.Vector) (map[string]storage.Vector, map[string][]string, bool) {
	chunks := make(map[string]storage.Vector, len(vectors))
	docs := make(map[string][]string)
	for _, v := range vectors {
		chunks[v.ID] = v
		doc := v.Metadata["doc_id"]
		docs[doc] = append(docs[doc], v.ID)
	}
	for doc, ids := range docs {
		for i := range ids {
			ids[i] = fmt.Sprintf("%s#%d", doc, i)
			if _, ok := chunks[ids[i]]; !ok {
				return nil, nil, false
			}
		}
	}
	return chunks, docs, true
}

// Close releases resources.
func (p *Pipeline) Close() error {
	if p.sqlite != nil {
		return p.sqlite.Close()
	}
	return nil
}
