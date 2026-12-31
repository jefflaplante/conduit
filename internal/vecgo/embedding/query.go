package embedding

import (
	"context"
	"fmt"
	"strings"
)

// queryInstruction is what Qwen3-Embedding and the models trained like it
// expect in front of a search query. The texts to be found get nothing.
const queryInstruction = "Instruct: Given a search query, retrieve relevant passages that answer the query\nQuery: "

// NoQueryPrefix as the configured prefix sends queries as they are.
const NoQueryPrefix = "none"

// QueryPrefix is what goes in front of a search query for model: the
// configured text, else what is known of the model by its name. Only models
// that take the texts to be found unchanged are known here.
func QueryPrefix(configured, model string) string {
	switch configured {
	case "":
	case NoQueryPrefix:
		return ""
	default:
		return configured
	}
	model = strings.ToLower(model)
	for _, known := range []string{"qwen3-embedding", "harrier"} {
		if strings.Contains(model, known) {
			return queryInstruction
		}
	}
	return ""
}

// one is the only vector of an answer to a query.
func one(vectors [][]float32, err error) ([]float32, error) {
	if err != nil {
		return nil, err
	}
	if len(vectors) != 1 {
		return nil, fmt.Errorf("%d vectors for one query", len(vectors))
	}
	return vectors[0], nil
}

// EmbedQuery embeds a search query.
func (o *OpenAIEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	return one(o.embed(ctx, []string{o.queryPrefix + query}, 0))
}

// UseQueryPrefix sets what goes in front of a search query (QueryPrefix).
func (o *OpenAIEmbedder) UseQueryPrefix(p string) { o.queryPrefix = p }

// EmbedQuery embeds a search query.
func (o *OllamaEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	return one(o.embed(ctx, []string{o.queryPrefix + query}, 0))
}

// UseQueryPrefix sets what goes in front of a search query (QueryPrefix).
func (o *OllamaEmbedder) UseQueryPrefix(p string) { o.queryPrefix = p }
