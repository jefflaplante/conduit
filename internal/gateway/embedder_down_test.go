package gateway

import (
	"io"
	"log/slog"
	"testing"

	"conduit/internal/config"
)

// A server the config names is used also when it is down at the start, never
// another one in its place.
func TestResolveEmbedder_ServerDown(t *testing.T) {
	t.Setenv("OLLAMA_HOST", "")
	t.Setenv("OPENAI_API_KEY", "a paid one")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	down := &config.OllamaEmbedConfig{Host: "http://127.0.0.1:1", Model: "m"}

	e, name := resolveEmbedder(config.VectorConfig{Enabled: true, Ollama: down}, quiet)
	if e == nil || name != "ollama" || e.Name() != "ollama:m" {
		t.Fatalf("%v %s", e, name)
	}
}
