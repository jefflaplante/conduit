package gateway

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"

	"conduit/internal/config"
	"conduit/internal/tlscert"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestTLSListenerServesWithAPinnableSelfSignedCertificate(t *testing.T) {
	cfg := &config.Config{DataDir: t.TempDir()}
	cfg.TLS = config.TLSListenerConfig{Enabled: true, Port: freePort(t)}
	g := &Gateway{config: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	stop, err := g.startTLS(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	}))
	if err != nil {
		t.Fatalf("startTLS: %v", err)
	}
	defer stop()

	// What `conduit tls show` would print for this data directory.
	opts, err := TLSCertOptions(cfg)
	if err != nil {
		t.Fatal(err)
	}
	src, err := tlscert.New(opts)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, // trust is decided by the pin below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 || tlscert.Fingerprint(raw[0]) != src.Fingerprint {
				return fmt.Errorf("fingerprint mismatch")
			}
			return nil
		},
	}}}
	resp, err := client.Get(fmt.Sprintf("https://127.0.0.1:%d/", cfg.TLS.Port))
	if err != nil {
		t.Fatalf("pinned request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "pong" || resp.ProtoMajor != 1 {
		t.Fatalf("body=%q proto=%s (WebSocket needs HTTP/1.1)", body, resp.Proto)
	}
}

func TestTLSOffIsANoOpAndTLSOnClosesThePlainListenerToTheNetwork(t *testing.T) {
	cfg := &config.Config{Port: 19999}
	g := &Gateway{config: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	stop, err := g.startTLS(http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	stop()

	if got := cfg.HTTPListenAddr(); got != ":19999" {
		t.Errorf("plain listener without TLS = %q", got)
	}
	cfg.TLS.Enabled = true
	if got := cfg.HTTPListenAddr(); got != "127.0.0.1:19999" {
		t.Errorf("plain listener with TLS = %q, want loopback only", got)
	}
	cfg.TLS.KeepPlain = true
	if got := cfg.HTTPListenAddr(); got != ":19999" {
		t.Errorf("plain listener with keep_plain = %q", got)
	}
	if cfg.TLS.ListenPort() != config.DefaultTLSPort {
		t.Errorf("default TLS port = %d", cfg.TLS.ListenPort())
	}

	bad := &Gateway{config: &config.Config{DataDir: t.TempDir(), TLS: config.TLSListenerConfig{Enabled: true, Mode: "files"}}, logger: g.logger}
	if _, err := bad.startTLS(http.NotFoundHandler()); err == nil {
		t.Error("TLS in files mode without files started")
	}
}
