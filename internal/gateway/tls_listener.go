package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/tlscert"
)

// TLSCertOptions maps the tls config section onto the certificate package.
// The CLI (`conduit tls`) uses it too, so both look in the same place.
func TLSCertOptions(cfg *config.Config) (tlscert.Options, error) {
	dd, err := datadir.New(cfg.DataDir)
	if err != nil {
		return tlscert.Options{}, fmt.Errorf("resolve data dir: %w", err)
	}
	dir := filepath.Join(dd.Root(), "tls")
	return tlscert.Options{
		Mode:     cfg.TLS.Mode,
		Dir:      dir,
		Hosts:    cfg.TLS.Hosts,
		CertFile: cfg.TLS.CertFile,
		KeyFile:  cfg.TLS.KeyFile,
		ACME: tlscert.ACMEOptions{
			Domains:      cfg.TLS.ACME.Domains,
			Email:        cfg.TLS.ACME.Email,
			DirectoryURL: cfg.TLS.ACME.DirectoryURL,
			CacheDir:     filepath.Join(dir, "acme"),
		},
	}, nil
}

// startTLS serves handler over HTTPS on tls.port beside the plain
// listener. It returns a stop function; with TLS off both are no-ops.
func (g *Gateway) startTLS(handler http.Handler) (func(), error) {
	if !g.config.TLS.Enabled {
		return func() {}, nil
	}
	opts, err := TLSCertOptions(g.config)
	if err != nil {
		return nil, err
	}
	source, err := tlscert.New(opts)
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf(":%d", g.config.TLS.ListenPort())
	plain, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("bind %s: %w", addr, err)
	}
	g.lanTLS.Store(source) // what gateway_info.lan says about it (lan_route.go)
	srv := &http.Server{
		Handler:        handler,
		TLSConfig:      source.Config,
		MaxHeaderBytes: serverMaxHeaderBytes,
		ReadTimeout:    serverReadTimeout,
		WriteTimeout:   serverWriteTimeout,
		IdleTimeout:    serverIdleTimeout,
	}
	go func() {
		// HTTP/1.1 only (the certificate source sets the protocols): the
		// WebSocket upgrade does not work over HTTP/2.
		if err := srv.Serve(tls.NewListener(plain, source.Config)); err != nil && !errors.Is(err, http.ErrServerClosed) {
			g.logger.Error("TLS listener stopped", "error", err)
		}
	}()

	g.logger.Info("TLS listener started", "addr", plain.Addr().String(), "certificate", source.Summary)
	if source.Fingerprint != "" {
		// Clients that pin the certificate are given this to compare.
		g.logger.Info("TLS certificate fingerprint", "fingerprint", source.Fingerprint)
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}, nil
}
