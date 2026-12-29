package gateway

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"syscall"
	"time"

	"github.com/jefflaplante/vecgo/embedder"

	"conduit/internal/config"
	"conduit/internal/vecgo/embedding"
)

// Embedding provider defaults for auto-detection.
const (
	defaultOllamaEmbedHost  = "http://localhost:11434"
	defaultOllamaEmbedModel = "nomic-embed-text"
)

// shouldAutoEnableVecgo returns true when vecgo should auto-enable despite
// vector.enabled not being set in config. This fires when Ollama is reachable
// at localhost or OLLAMA_HOST is set, or OPENAI_API_KEY is present.
func shouldAutoEnableVecgo(cfg config.VectorConfig, logger *slog.Logger) bool {
	// If user explicitly configured a provider, auto-enable.
	if cfg.EmbedProvider != "" && cfg.EmbedProvider != "auto" {
		return true
	}

	if ownEmbedServer(cfg) {
		return true
	}

	// Check OLLAMA_HOST env.
	if os.Getenv("OLLAMA_HOST") != "" {
		return true
	}

	// Check OPENAI_API_KEY env.
	if os.Getenv("OPENAI_API_KEY") != "" {
		return true
	}

	// Probe default Ollama at localhost.
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(defaultOllamaEmbedHost + "/api/version")
	if err != nil {
		return false
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		logger.Info("auto-detected Ollama at localhost, enabling vector search")
		return true
	}
	return false
}

// resolveEmbedder determines the embedding provider based on config and environment.
// Returns the embedder and a provider name for logging. A nil embedder means vecgo should be disabled.
func resolveEmbedder(cfg config.VectorConfig, logger *slog.Logger) (embedder.Embedder, string) {
	choice := cfg.EmbedProvider
	if ownEmbedServer(cfg) && (choice == "" || choice == "auto") {
		choice = "openai"
	}
	switch choice {
	case "openai":
		if ownEmbedServer(cfg) {
			if cfg.EmbedDims <= 0 {
				logger.Error("vector.openai.base_url needs vector.embed_dims, the length of the model's vectors")
				return nil, "openai-no-dims"
			}
			return embedding.NewCompatibleEmbedder(cfg.OpenAI.BaseURL, cfg.OpenAI.APIKey, cfg.OpenAI.Model, cfg.EmbedDims), "openai"
		}
		apiKey := ""
		model := ""
		if cfg.OpenAI != nil {
			apiKey = cfg.OpenAI.APIKey
			model = cfg.OpenAI.Model
		}
		if apiKey == "" {
			apiKey = os.Getenv("OPENAI_API_KEY")
		}
		if apiKey == "" {
			logger.Error("embed_provider=openai but no API key configured (set openai.api_key or OPENAI_API_KEY)")
			return nil, "openai-no-key"
		}
		return embedding.NewOpenAIEmbedder(apiKey, model, cfg.EmbedDims), "openai"

	case "ollama":
		host, model := ollamaConfigValues(cfg)
		logger.Info("using Ollama embeddings", "host", host, "model", model)
		return embedding.NewOllamaEmbedder(host, model, cfg.EmbedDims), "ollama"

	case "tfidf":
		logger.Warn("embed_provider=tfidf is deprecated — TF-IDF produces poor semantic search results; vecgo disabled")
		return nil, "tfidf-deprecated"

	default: // "" or "auto"
		// Auto-detect: OLLAMA_HOST env, then localhost probe, then OPENAI_API_KEY.
		host, model := ollamaConfigValues(cfg)
		if os.Getenv("OLLAMA_HOST") != "" {
			logger.Info("auto-detected Ollama from OLLAMA_HOST", "host", host, "model", model)
			return embedding.NewOllamaEmbedder(host, model, cfg.EmbedDims), "ollama"
		}
		// Probe default localhost Ollama.
		client := &http.Client{Timeout: 2 * time.Second}
		if resp, err := client.Get(host + "/api/version"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				logger.Info("auto-detected Ollama at localhost", "host", host, "model", model)
				return embedding.NewOllamaEmbedder(host, model, cfg.EmbedDims), "ollama"
			}
		}
		if apiKey := os.Getenv("OPENAI_API_KEY"); apiKey != "" {
			openaiModel := ""
			if cfg.OpenAI != nil {
				openaiModel = cfg.OpenAI.Model
			}
			logger.Info("auto-detected OpenAI from OPENAI_API_KEY")
			return embedding.NewOpenAIEmbedder(apiKey, openaiModel, cfg.EmbedDims), "openai"
		}
		return nil, "none"
	}
}

func ownEmbedServer(cfg config.VectorConfig) bool {
	return cfg.OpenAI != nil && cfg.OpenAI.BaseURL != ""
}

// memberEmbedder is the embedder for household members' text, nil when there
// is none they may use. Where the server is decides, not what it speaks: the
// client connects to this machine and private networks only, so what members
// write never leaves the house. A server that speaks OpenAI's API may pass
// calls on to a paid one, so the owner has to mark it free as well.
func memberEmbedder(cfg config.VectorConfig, provider string) embedder.Embedder {
	switch provider {
	case "ollama":
		host, model := ollamaConfigValues(cfg)
		e := embedding.NewOllamaEmbedder(host, model, cfg.EmbedDims)
		e.UseClient(homeClient())
		return e
	case "openai":
		if !ownEmbedServer(cfg) || !cfg.OpenAI.Free {
			return nil
		}
		e := embedding.NewCompatibleEmbedder(cfg.OpenAI.BaseURL, cfg.OpenAI.APIKey, cfg.OpenAI.Model, cfg.EmbedDims)
		e.UseClient(homeClient())
		return e
	}
	return nil
}

var errNotAtHome = errors.New("the embeddings server is not on this machine or a private network")

// tailnet is the shared address space, which Tailscale uses.
var tailnet = netip.MustParsePrefix("100.64.0.0/10")

func atHome(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || tailnet.Contains(ip)
}

// homeClient refuses, after the name is resolved, to connect to any address
// outside the house. It uses no proxy and follows no redirect.
func homeClient() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !atHome(ap.Addr()) {
			return errNotAtHome
		}
		return nil
	}}
	return &http.Client{
		Timeout:       2 * time.Minute,
		Transport:     &http.Transport{DialContext: d.DialContext, IdleConnTimeout: time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ollamaConfigValues returns resolved host and model for Ollama from config + env.
func ollamaConfigValues(cfg config.VectorConfig) (host, model string) {
	host = defaultOllamaEmbedHost
	model = defaultOllamaEmbedModel
	if cfg.Ollama != nil {
		if cfg.Ollama.Host != "" {
			host = cfg.Ollama.Host
		}
		if cfg.Ollama.Model != "" {
			model = cfg.Ollama.Model
		}
	}
	if envHost := os.Getenv("OLLAMA_HOST"); envHost != "" {
		host = envHost
	}
	return host, model
}
