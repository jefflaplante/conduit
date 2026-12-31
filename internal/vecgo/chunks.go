package vecgo

import (
	"maps"
	"strings"

	"conduit/internal/fts"

	"github.com/jefflaplante/vecgo/chunker"
)

// metaHeading is the metadata key of the headings above a chunk.
const metaHeading = "heading"

// noteChunker cuts files as the search by words does (fts.ChunkMarkdown), so
// that a passage both find is known to be the same. Each chunk is embedded
// with the headings above it in front: by itself "Runs at six." could be
// about anything.
type noteChunker struct{ maxTokens int }

func (c noteChunker) Chunk(text string) []chunker.Chunk { return c.ChunkWithMetadata(text, nil) }

func (c noteChunker) ChunkWithMetadata(text string, meta map[string]string) []chunker.Chunk {
	_, body, ok := fts.ParseFrontmatter(text)
	var parts []fts.Chunk
	if ok {
		// The search by words keeps the frontmatter beside the chunks; here
		// its summary and tags are worth finding, as a passage of its own.
		parts = fts.ChunkMarkdown(strings.TrimSuffix(text, body), c.maxTokens)
	}
	parts = append(parts, fts.ChunkMarkdown(body, c.maxTokens)...)

	out := make([]chunker.Chunk, len(parts))
	for i, p := range parts {
		m := maps.Clone(meta)
		if p.Heading != "" {
			if m == nil {
				m = map[string]string{}
			}
			m[metaHeading] = p.Heading
		}
		out[i] = chunker.Chunk{Content: headingPrefix(p.Heading) + p.Content, Index: i, Metadata: m}
	}
	return out
}

func headingPrefix(heading string) string {
	if heading == "" {
		return ""
	}
	return heading + "\n\n"
}
