package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"conduit/internal/config"
)

// ownServer answers like an OpenAI-compatible server with vectors of n
// numbers.
func ownServer(t *testing.T, n int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "" || in["dimensions"] != nil {
			t.Errorf("%s %v %v", r.URL.Path, r.Header, in)
		}
		var data []map[string]any
		for range in["input"].([]any) {
			data = append(data, map[string]any{"embedding": make([]float32, n)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOwnEmbedServer(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "not-for-this-server")
	t.Setenv("OLLAMA_HOST", "")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	vc := config.VectorConfig{EmbedDims: 4, OpenAI: &config.OpenAIEmbedConfig{BaseURL: ownServer(t, 4).URL + "/v1/", Model: "m"}}

	e, name := resolveEmbedder(vc, quiet)
	if e == nil || name != "openai" || !shouldAutoEnableVecgo(vc, quiet) {
		t.Fatalf("%v %s", e, name)
	}
	if v, err := e.Embed(context.Background(), []string{"a", "b"}); err != nil || len(v) != 2 {
		t.Fatal(v, err)
	}
	if memberEmbedder(vc, name) != nil {
		t.Fatal("members use a server the owner did not mark free")
	}
	vc.OpenAI.Free = true
	m := memberEmbedder(vc, name)
	if m == nil {
		t.Fatal("no search by meaning on the owner's own server")
	}
	if v, err := m.Embed(context.Background(), []string{"a"}); err != nil || len(v) != 1 {
		t.Fatal(v, err)
	}

	vc.EmbedDims = 8
	if _, err := memberEmbedder(vc, name).Embed(context.Background(), []string{"a"}); err == nil || !strings.Contains(err.Error(), "4 numbers") {
		t.Fatal(err)
	}
	vc.EmbedDims = 0
	if e, _ := resolveEmbedder(vc, quiet); e != nil {
		t.Fatal("the vectors' length was guessed")
	}
}

func TestMemberEmbedderStaysAtHome(t *testing.T) {
	if memberEmbedder(config.VectorConfig{OpenAI: &config.OpenAIEmbedConfig{APIKey: "k", Free: true}}, "openai") != nil {
		t.Fatal("members' text goes to OpenAI")
	}
	// Addresses outside are refused before any connection is made.
	for _, u := range []string{"http://203.0.113.7/v1", "http://[2001:db8::1]/v1"} {
		if _, err := homeClient().Get(u); !errors.Is(err, errNotAtHome) {
			t.Errorf("%s: %v", u, err)
		}
	}
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "192.168.1.9": true, "10.0.0.2": true, "100.100.1.1": true, "fd00::1": true, "::ffff:10.0.0.2": true,
		"8.8.8.8": false, "100.128.0.1": false, "172.32.0.1": false, "0.0.0.0": false, "::ffff:8.8.8.8": false,
	} {
		if atHome(netip.MustParseAddr(ip)) != want {
			t.Error(ip)
		}
	}
}
