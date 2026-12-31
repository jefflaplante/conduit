package embedding

import (
	"context"
	"net/http"

	"github.com/jefflaplante/vecgo/embedder"
)

// Compile-time interface check.
var _ embedder.Embedder = (*OllamaEmbedder)(nil)

const (
	defaultOllamaHost  = "http://localhost:11434"
	defaultOllamaModel = "nomic-embed-text"
	defaultOllamaDims  = 768
)

// OllamaEmbedder implements embedder.Embedder using the Ollama /api/embed endpoint.
type OllamaEmbedder struct {
	host       string
	model      string
	dimensions int
	client     *http.Client

	queryPrefix string
}

// NewOllamaEmbedder creates a new Ollama embedding provider.
// host can be empty (defaults to "http://localhost:11434").
// model can be empty (defaults to "nomic-embed-text").
// dims can be 0 (defaults to 768 for nomic-embed-text).
func NewOllamaEmbedder(host, model string, dims int) *OllamaEmbedder {
	if host == "" {
		host = defaultOllamaHost
	}
	if model == "" {
		model = defaultOllamaModel
	}
	if dims <= 0 {
		dims = defaultOllamaDims
	}
	return &OllamaEmbedder{
		host:       host,
		model:      model,
		dimensions: dims,
		client:     newClient(0), // timeout controlled by caller's context
	}
}

// UseClient sets the HTTP client.
func (o *OllamaEmbedder) UseClient(c *http.Client) { o.client = c }

func (o *OllamaEmbedder) Name() string    { return "ollama:" + o.model }
func (o *OllamaEmbedder) Dimensions() int { return o.dimensions }

// Embed sends texts to the Ollama /api/embed endpoint and returns vectors.
func (o *OllamaEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return o.embed(ctx, texts, maxRetries)
}

func (o *OllamaEmbedder) embed(ctx context.Context, texts []string, retries int) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	var resp ollamaEmbedResponse
	in := ollamaEmbedRequest{Model: o.model, Input: texts}
	if err := post(ctx, o.client, "ollama embed", o.host+"/api/embed", "", in, &resp, retries); err != nil {
		return nil, err
	}
	return resp.Embeddings, nil
}

// Ping verifies the embedder is functional by embedding a single test string.
// This triggers model loading on cold start, which can take 30+ seconds.
func (o *OllamaEmbedder) Ping(ctx context.Context) error {
	_, err := o.Embed(ctx, []string{"ping"})
	return err
}

// Ollama /api/embed types

type ollamaEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type ollamaEmbedResponse struct {
	Model      string      `json:"model"`
	Embeddings [][]float32 `json:"embeddings"`
}
