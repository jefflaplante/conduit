package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const defaultOpenAIBaseURL = "https://api.openai.com/v1"

// OpenAISynthesizer talks to any endpoint implementing POST
// {base}/audio/speech in the OpenAI shape. That covers OpenAI itself and
// the common self-hosted servers that mirror it, so a local model on the
// tailnet works by changing BaseURL only.
type OpenAISynthesizer struct {
	apiKey  string
	baseURL string
	model   string
	voice   string
	format  string
	client  *http.Client
}

// OpenAIOptions configures an OpenAISynthesizer. Zero values pick defaults.
type OpenAIOptions struct {
	APIKey  string // may be empty for unauthenticated local servers
	BaseURL string // default https://api.openai.com/v1
	Model   string // default "tts-1"
	Voice   string // default "alloy"
	Format  string // default "mp3"
	Client  *http.Client
	// HeaderTimeout bounds the wait for the provider's response headers.
	// A server that synthesizes the whole utterance before answering (a
	// local model with streaming off) sends them only when it is done, so
	// this has to outlast a full synthesis. Default DefaultHeaderTimeout.
	// Ignored when Client is set.
	HeaderTimeout time.Duration
}

// DefaultHeaderTimeout is how long a synthesizer waits for response
// headers unless told otherwise. It used to be 30s, which a local CPU
// model exceeds on a long reply when it does not stream.
const DefaultHeaderTimeout = 5 * time.Minute

// NewOpenAISynthesizer builds a synthesizer from opts.
func NewOpenAISynthesizer(opts OpenAIOptions) *OpenAISynthesizer {
	s := &OpenAISynthesizer{
		apiKey:  opts.APIKey,
		baseURL: strings.TrimRight(opts.BaseURL, "/"),
		model:   opts.Model,
		voice:   opts.Voice,
		format:  opts.Format,
		client:  opts.Client,
	}
	if s.baseURL == "" {
		s.baseURL = defaultOpenAIBaseURL
	}
	if s.model == "" {
		s.model = "tts-1"
	}
	if s.voice == "" {
		s.voice = "alloy"
	}
	if s.format == "" {
		s.format = "mp3"
	}
	if s.client == nil {
		headerTimeout := opts.HeaderTimeout
		if headerTimeout <= 0 {
			headerTimeout = DefaultHeaderTimeout
		}
		// No overall timeout: the body is streamed to the caller, whose
		// context bounds the request. Bound only the wait for headers.
		s.client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: headerTimeout,
			IdleConnTimeout:       90 * time.Second,
		}}
	}
	return s
}

type openAISpeechRequest struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format,omitempty"`
	Speed          float64 `json:"speed,omitempty"`
}

// Synthesize implements Synthesizer. The returned body streams as the
// provider produces audio.
func (s *OpenAISynthesizer) Synthesize(ctx context.Context, req Request) (*Audio, error) {
	if strings.TrimSpace(req.Text) == "" {
		return nil, fmt.Errorf("speech: text is empty")
	}
	if !ValidFormat(req.Format) {
		return nil, fmt.Errorf("speech: unsupported format %q", req.Format)
	}
	body := openAISpeechRequest{
		Model:          s.model,
		Input:          req.Text,
		Voice:          firstNonEmpty(req.Voice, s.voice),
		ResponseFormat: firstNonEmpty(req.Format, s.format),
		Speed:          req.Speed,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("speech: encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/audio/speech", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("speech: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if s.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+s.apiKey)
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("speech: request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("speech: provider returned %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" || strings.HasPrefix(ct, "application/octet-stream") {
		ct = ContentTypeFor(body.ResponseFormat)
	}
	return &Audio{Body: resp.Body, ContentType: ct}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
