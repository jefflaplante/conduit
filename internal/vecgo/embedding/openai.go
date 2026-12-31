package embedding

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jefflaplante/vecgo/embedder"
)

// Compile-time interface check.
var _ embedder.Embedder = (*OpenAIEmbedder)(nil)

const (
	defaultOpenAIModel = "text-embedding-3-small"
	defaultDimensions  = 1536
	openAIEmbedURL     = "https://api.openai.com/v1/embeddings"
)

// OpenAIEmbedder implements embedder.Embedder using the OpenAI embeddings API.
type OpenAIEmbedder struct {
	apiKey     string
	model      string
	dimensions int
	client     *http.Client
	baseURL    string // the embeddings address; defaults to openAIEmbedURL
	own        bool   // a compatible server: vectors have the model's own length

	queryPrefix string
}

// NewCompatibleEmbedder uses an OpenAI-compatible server at base (up to and
// including /v1). dims is the length of the model's vectors, which cannot be
// asked for. apiKey can be empty.
func NewCompatibleEmbedder(base, apiKey, model string, dims int) *OpenAIEmbedder {
	o := NewOpenAIEmbedder(apiKey, model, dims)
	o.baseURL, o.own = strings.TrimRight(base, "/")+"/embeddings", true
	o.client = newClient(2 * time.Minute) // it may have to load the model first
	return o
}

// UseClient sets the HTTP client.
func (o *OpenAIEmbedder) UseClient(c *http.Client) { o.client = c }

// NewOpenAIEmbedder creates a new OpenAI embedding provider.
// model can be empty (defaults to "text-embedding-3-small").
// dims can be 0 (defaults to 1536).
func NewOpenAIEmbedder(apiKey, model string, dims int) *OpenAIEmbedder {
	if model == "" {
		model = defaultOpenAIModel
	}
	if dims <= 0 {
		dims = defaultDimensions
	}
	return &OpenAIEmbedder{
		apiKey:     apiKey,
		model:      model,
		dimensions: dims,
		client:     newClient(30 * time.Second),
		baseURL:    openAIEmbedURL,
	}
}

func (o *OpenAIEmbedder) Name() string    { return "openai:" + o.model }
func (o *OpenAIEmbedder) Dimensions() int { return o.dimensions }

// Embed sends texts to the OpenAI embeddings API and returns vectors.
func (o *OpenAIEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return o.embed(ctx, texts, maxRetries)
}

func (o *OpenAIEmbedder) embed(ctx context.Context, texts []string, retries int) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}

	reqBody := openAIEmbedRequest{Model: o.model, Input: texts, Dimensions: o.dimensions}
	if o.own {
		reqBody.Dimensions = 0
	}
	var resp openAIEmbedResponse
	if err := post(ctx, o.client, "openai embed", o.baseURL, o.apiKey, reqBody, &resp, retries); err != nil {
		return nil, err
	}

	// Convert response to [][]float32
	if o.own && len(resp.Data) != len(texts) {
		return nil, fmt.Errorf("openai embed: %d vectors for %d texts", len(resp.Data), len(texts))
	}
	vectors := make([][]float32, len(resp.Data))
	for i, d := range resp.Data {
		if o.own && len(d.Embedding) != o.dimensions {
			return nil, fmt.Errorf("openai embed: %s gives vectors of %d numbers; set vector.embed_dims to that", o.model, len(d.Embedding))
		}
		vectors[i] = d.Embedding
	}

	return vectors, nil
}

// Ping verifies the embedder is functional by embedding a single test string.
func (o *OpenAIEmbedder) Ping(ctx context.Context) error {
	_, err := o.Embed(ctx, []string{"ping"})
	return err
}

// OpenAI API types

type openAIEmbedRequest struct {
	Model      string   `json:"model"`
	Input      []string `json:"input"`
	Dimensions int      `json:"dimensions,omitempty"`
}

type openAIEmbedResponse struct {
	Data []openAIEmbedData `json:"data"`
}

type openAIEmbedData struct {
	Embedding []float32 `json:"embedding"`
	Index     int       `json:"index"`
}
