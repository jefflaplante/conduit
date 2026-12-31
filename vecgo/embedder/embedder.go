package embedder

import (
	"context"
	"errors"
	"fmt"
)

// ErrUnavailable is wrapped by the error of an embedder whose server does not
// answer: the same text can work later, and no other one will work now.
var ErrUnavailable = errors.New("the embedding server is not available")

// Embedder converts text to vectors.
type Embedder interface {
	// Embed converts texts to vectors (batched for efficiency).
	Embed(ctx context.Context, texts []string) ([][]float32, error)

	// Dimensions returns the vector dimensionality.
	Dimensions() int

	// Name identifies the embedder.
	Name() string
}

// QueryEmbedder is an Embedder whose model wants a search query put
// differently from the texts it is to be found in.
type QueryEmbedder interface {
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

// Query embeds a search query with e, the way its model wants it.
func Query(ctx context.Context, e Embedder, query string) ([]float32, error) {
	if q, ok := e.(QueryEmbedder); ok {
		return q.EmbedQuery(ctx, query)
	}
	vectors, err := e.Embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	if len(vectors) != 1 {
		return nil, fmt.Errorf("%d vectors for one query", len(vectors))
	}
	return vectors[0], nil
}
