package core

import "fmt"

// findMergeFetch is how many documents each search asks for when they are
// merged: more than are shown, so that one search can lift what the other
// found further down.
const findMergeFetch = 30

// mergeFindDocuments merges the documents found by words and by meaning by
// their ranks, as MemorySearch does: BM25 and cosine scores are on different
// scales. A passage both found is one result.
func (t *FindTool) mergeFindDocuments(words, meaning []MemoryResult) []FindResult {
	backend := "hybrid"
	switch {
	case len(meaning) == 0:
		backend = "fts5"
	case len(words) == 0:
		backend = "vector"
	}
	var out []FindResult
	for _, r := range reciprocalRankFusion(hybridWeights(t.services), words, meaning) {
		out = append(out, FindResult{
			Source:      "document",
			Score:       r.Score,
			Title:       r.Path,
			Summary:     truncate(r.passage, 200),
			SourceID:    fmt.Sprintf("%s#%s", r.Path, r.heading),
			BackendUsed: backend,
		})
	}
	return out
}

// interleaveSources orders the merged documents and the other sources, which
// only have a search by words, by taking turns: the search by meaning always
// finds something, and its hits would push messages and beads off the list.
// The scores say the place in the source's own list, 1 for the first.
func interleaveSources(documents, others []FindResult) []FindResult {
	if len(others) == 0 {
		return documents
	}
	out := make([]FindResult, 0, len(documents)+len(others))
	for i := range max(len(documents), len(others)) {
		for _, list := range [][]FindResult{documents, others} {
			if i < len(list) {
				r := list[i]
				r.Score = float64(rrfK+1) / float64(rrfK+1+i)
				out = append(out, r)
			}
		}
	}
	return out
}
