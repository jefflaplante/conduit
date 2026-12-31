package core

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/fts"
	"conduit/internal/tools/types"
	"conduit/internal/vecgo"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pumpEmbedder puts texts that name the pump on one axis, others on another.
type pumpEmbedder struct{}

func (pumpEmbedder) Name() string    { return "pump" }
func (pumpEmbedder) Dimensions() int { return 2 }
func (pumpEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, s := range texts {
		if out[i] = []float32{0, 1}; strings.Contains(strings.ToLower(s), "pump") {
			out[i] = []float32{1, 0}
		}
	}
	return out, nil
}

// A passage that both searches find is one result, above what only one found.
// Both cut the file for real here; vectorSize is vector.chunk_size.
func testPassageFoundTwice(t *testing.T, vectorSize int) {
	ctx := context.Background()
	note := "# Notes\n\n## Lights\n\nOn at dusk.\n\n## Pump\n\nRuns at six.\n\n" + strings.Repeat("It needs a filter. ", 60)
	vec, err := vecgo.NewService(vecgo.Config{Embedder: pumpEmbedder{}, ChunkSize: vectorSize})
	require.NoError(t, err)
	require.NoError(t, vec.Index(ctx, "a.md", note, map[string]string{"path": "a.md"}))

	docs := []fts.DocumentResult{{FilePath: "b.md", Heading: "## Other", Content: "only by words", Rank: -9}}
	for _, c := range fts.ChunkMarkdown(note, 500) {
		if strings.Contains(c.Heading, "Pump") {
			docs = append(docs, fts.DocumentResult{FilePath: "a.md", Heading: c.Heading, Content: c.Content, Rank: -8})
		}
	}
	require.Len(t, docs, 2)

	tool := setupTestMemoryTool(t, &types.ToolServices{Searcher: &mockSearchService{documents: docs}, VectorSearch: vec})
	got, err := tool.searchMemoryFilesHybrid(ctx, "pump")
	require.NoError(t, err)

	assert.Equal(t, "a.md", got[0].Path, "found both ways, so first")
	assert.Greater(t, got[0].Score, 0.9)
	whole := 0
	for _, r := range got {
		if r.Path == "a.md" && r.passage == docs[1].Content {
			whole++
		}
	}
	assert.Equal(t, 1, whole)
	if vectorSize == 500 {
		assert.Len(t, got, 3, "the pump once, the lights, and the other file")
	}
}

func TestHybrid_PassageFoundTwiceIsOneResult(t *testing.T) { testPassageFoundTwice(t, 500) }

func TestHybrid_PassageFoundTwiceWithAnotherChunkSize(t *testing.T) { testPassageFoundTwice(t, 100) }

func TestRRF_SameTextUnderOtherHeadingsStaysApart(t *testing.T) {
	a := MemoryResult{Path: "a.md", Source: "file", Content: "none", heading: "## Mon", passage: "none"}
	b := a
	b.heading = "## Tue"
	assert.Len(t, reciprocalRankFusion(nil, []MemoryResult{a, b}, []MemoryResult{b, a}), 2)
}
