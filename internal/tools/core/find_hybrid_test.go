package core

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"conduit/internal/fts"
	"conduit/internal/tools/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func semanticFind(t *testing.T, s *types.ToolServices, scope string, limit int) *types.ToolResult {
	t.Helper()
	res, err := NewFindTool(s).Execute(ownerFindCtx(), map[string]interface{}{
		"query": "pump", "semantic": true, "scope": scope, "limit": float64(limit),
	})
	require.NoError(t, err)
	require.True(t, res.Success)
	return res
}

func vectorHit(path, heading, passage string, score float64) types.VectorSearchResult {
	return types.VectorSearchResult{ID: path + "-" + passage, Content: heading + "\n\n" + passage, Score: score,
		Metadata: map[string]string{"path": path, "heading": heading}}
}

// A passage both searches found comes once, before a passage that only one
// of them put first.
func TestFindMergesWhatBothFound(t *testing.T) {
	s := &types.ToolServices{
		Searcher: &mockSearchService{documents: []fts.DocumentResult{
			{FilePath: "words.md", Heading: "# A", Content: "pump pump pump", Rank: -30},
			{FilePath: "both.md", Heading: "# B", Content: "The pump runs at six.", Rank: -2},
		}},
		VectorSearch: &mockVectorService{results: []types.VectorSearchResult{
			vectorHit("meaning.md", "# C", "Water moves in the morning.", 0.95),
			vectorHit("both.md", "# B", "The pump runs at six.", 0.4),
		}},
	}
	res := semanticFind(t, s, "memory", 10)
	assert.Equal(t, 3, res.Data["result_count"])
	assert.Contains(t, res.Content, "### 1. both.md")
	assert.Contains(t, res.Content, "> The pump runs at six.")
}

// The nearest documents, of which there are always enough, leave room for
// messages and issues.
func TestFindSemanticKeepsOtherSources(t *testing.T) {
	var near []types.VectorSearchResult
	for i := range 40 {
		near = append(near, vectorHit(fmt.Sprintf("n%d.md", i), "# N", "far off", 0.9))
	}
	s := &types.ToolServices{
		Searcher: &mockSearchService{
			messages: []fts.MessageResult{{MessageID: "m1", SessionKey: "s1", Role: "user", Content: "pump", Rank: -3}},
			beads:    []fts.BeadsResult{{IssueID: "x-1", Title: "Pump", Status: "open", Rank: -8}},
		},
		VectorSearch: &mockVectorService{results: near},
	}
	res := semanticFind(t, s, "all", 5)
	assert.Equal(t, 5, res.Data["result_count"])
	assert.Contains(t, res.Content, "### 1. n0.md")
	assert.Contains(t, res.Content, "### 2. [open] x-1")
	assert.Contains(t, res.Content, "### 4. [user] s1")
}

func TestFindSemanticStaysInScope(t *testing.T) {
	s := &types.ToolServices{
		Searcher:     &mockSearchService{beads: []fts.BeadsResult{{IssueID: "x-1", Title: "Pump", Status: "open", Rank: -8}}},
		VectorSearch: &mockVectorService{results: []types.VectorSearchResult{vectorHit("n.md", "# N", "text", 0.9)}},
	}
	res := semanticFind(t, s, "beads", 10)
	assert.Equal(t, 1, res.Data["result_count"])
	assert.NotContains(t, res.Content, "n.md")
}

func TestFindSemanticOneSearchFails(t *testing.T) {
	docs := []fts.DocumentResult{{FilePath: "words.md", Content: "pump", Rank: -3}}
	near := []types.VectorSearchResult{vectorHit("n.md", "# N", "text", 0.9)}

	res := semanticFind(t, &types.ToolServices{
		Searcher: &mockSearchService{documents: docs}, VectorSearch: &mockVectorService{err: errors.New("down")},
	}, "memory", 10)
	assert.Contains(t, res.Content, "### 1. words.md")
	assert.Contains(t, res.Content, "vector search: down")

	res = semanticFind(t, &types.ToolServices{
		Searcher: &mockSearchService{docErr: errors.New("locked")}, VectorSearch: &mockVectorService{results: near},
	}, "memory", 10)
	assert.Contains(t, res.Content, "### 1. n.md")
	assert.Contains(t, res.Content, "document search: locked")
	assert.Equal(t, 1, strings.Count(res.Content, "### 1."))
}
