//go:build with_tailnet

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"tailscale.com/tsnet"

	"conduit/internal/datadir"
)

// startTailnet joins the tailnet as an embedded node and serves handler
// (the same mux as the regular listener, so token auth and rate limits are
// identical) to tailnet peers. The returned func stops the listener and
// leaves the tailnet.
func (g *Gateway) startTailnet(ctx context.Context, handler http.Handler) (func(), error) {
	cfg := g.config.Tailnet
	if !cfg.Enabled {
		return func() {}, nil
	}

	stateDir := cfg.StateDir
	if stateDir == "" {
		dd, err := datadir.New(g.config.DataDir)
		if err != nil {
			return nil, fmt.Errorf("resolve data dir for tailnet state: %w", err)
		}
		stateDir = filepath.Join(dd.Root(), "tailnet")
	}
	// The directory holds the node's private key.
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create tailnet state dir: %w", err)
	}

	node := &tsnet.Server{
		Hostname:   cfg.GetHostname(),
		Dir:        stateDir,
		AuthKey:    cfg.AuthKey,
		ControlURL: cfg.ControlURL,
		Ephemeral:  cfg.Ephemeral,
		// Backend chatter stays out of the logs; UserLogf carries what an
		// operator must see, such as the login URL on first start.
		Logf: func(string, ...any) {},
		UserLogf: func(format string, args ...any) {
			g.logger.Info("tailnet: " + fmt.Sprintf(format, args...))
		},
	}

	upCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	status, err := node.Up(upCtx)
	cancel()
	if err != nil {
		_ = node.Close()
		return nil, fmt.Errorf("join tailnet: %w", err)
	}

	addr := fmt.Sprintf(":%d", cfg.GetPort())
	var ln net.Listener
	if cfg.UseTLS() {
		ln, err = node.ListenTLS("tcp", addr)
	} else {
		ln, err = node.Listen("tcp", addr)
	}
	if err != nil {
		_ = node.Close()
		return nil, fmt.Errorf("listen on tailnet %s: %w", addr, err)
	}

	local, err := node.LocalClient()
	if err != nil {
		_ = ln.Close()
		_ = node.Close()
		return nil, fmt.Errorf("tailnet local client: %w", err)
	}
	whois := func(ctx context.Context, remoteAddr string) (*tailnetPeer, error) {
		who, err := local.WhoIs(ctx, remoteAddr)
		if err != nil {
			return nil, err
		}
		if who == nil || who.Node == nil {
			return nil, errors.New("no node for address")
		}
		peer := &tailnetPeer{Node: who.Node.Name, Tags: who.Node.Tags}
		if who.UserProfile != nil {
			peer.Login = who.UserProfile.LoginName
		}
		return peer, nil
	}

	srv := &http.Server{
		Handler: tailnetGuard(handler, whois, cfg.AllowedLogins, cfg.AllowedTags, func(remoteAddr, reason string) {
			g.logger.Warn("tailnet connection refused", "remote", remoteAddr, "reason", reason)
		}),
		MaxHeaderBytes: serverMaxHeaderBytes,
		ReadTimeout:    serverReadTimeout,
		WriteTimeout:   serverWriteTimeout,
		IdleTimeout:    serverIdleTimeout,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			g.logger.Error("tailnet HTTP server stopped", "error", err)
		}
	}()

	name := cfg.GetHostname()
	if status != nil && status.Self != nil && status.Self.DNSName != "" {
		name = status.Self.DNSName
	}
	g.logger.Info("tailnet listener started", "name", name, "port", cfg.GetPort(),
		"tls", cfg.UseTLS(), "only", cfg.Only)

	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		_ = node.Close()
	}, nil
}
