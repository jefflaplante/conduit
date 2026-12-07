//go:build with_tailnet

package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tailscale.com/ipn/store/mem"
	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"

	"conduit/internal/config"
)

// These tests run the embedded tailnet listener for real: an in-process
// control server and DERP relay (Tailscale's own test harness), the
// gateway's node, and a second node standing in for a client. Nothing
// leaves the machine.

func startTestTailnetControl(t *testing.T) string {
	t.Helper()
	// As in tsnet's own tests: do not bind sockets to the default route.
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })

	control := &testcontrol.Server{
		DERPMap:        integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain: "tail-scale.ts.net",
		Logf:           logger.Discard,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	return control.HTTPTestServer.URL
}

// tailnetClient is a second node on the test tailnet.
func startTestTailnetClient(t *testing.T, ctx context.Context, controlURL, hostname string) *tsnet.Server {
	t.Helper()
	node := &tsnet.Server{
		Dir:        filepath.Join(t.TempDir(), hostname),
		ControlURL: controlURL,
		Hostname:   hostname,
		Store:      new(mem.Store),
		Ephemeral:  true,
		Logf:       logger.Discard,
	}
	t.Cleanup(func() { _ = node.Close() })
	if _, err := node.Up(ctx); err != nil {
		t.Fatalf("client node did not come up: %v", err)
	}
	return node
}

// peerAddr waits until the client knows the named peer and returns its
// tailnet address.
func peerAddr(t *testing.T, ctx context.Context, client *tsnet.Server, hostname string) netip.Addr {
	t.Helper()
	lc, err := client.LocalClient()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if st, err := lc.Status(ctx); err == nil {
			for _, peer := range st.Peer {
				if peer.HostName == hostname && len(peer.TailscaleIPs) > 0 {
					return peer.TailscaleIPs[0]
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the client never learned of peer %q", hostname)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// getOverTailnet requests url through the client node, retrying while the
// two nodes are still finding a path to each other.
func getOverTailnet(t *testing.T, ctx context.Context, client *tsnet.Server, url string) (int, string) {
	t.Helper()
	hc := client.HTTPClient()
	var lastErr error
	for {
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
		resp, err := hc.Do(req)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			cancel()
			return resp.StatusCode, string(body)
		}
		cancel()
		lastErr = err
		select {
		case <-ctx.Done():
			t.Fatalf("GET %s over the tailnet: %v", url, lastErr)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func testTailnetGateway(t *testing.T, controlURL, hostname string, port int, logins []string) *Gateway {
	t.Helper()
	gw, _, _ := newTestGatewayWithRouter(t)
	plain := false
	gw.config.Tailnet = config.TailnetConfig{
		Enabled:       true,
		Hostname:      hostname,
		StateDir:      t.TempDir(),
		ControlURL:    controlURL,
		Port:          port,
		TLS:           &plain, // the test control server issues no certificates
		Ephemeral:     true,
		AllowedLogins: logins,
	}
	return gw
}

func TestTailnetListenerServesPeersEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("starts two tailnet nodes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	controlURL := startTestTailnetControl(t)

	// The gateway's handler chain, reduced to something that shows who it
	// saw. The real one (token auth, rate limits) is the same http.Handler.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "conduit saw %s", r.URL.Path)
	})

	open := testTailnetGateway(t, controlURL, "conduit-open", 8080, nil)
	stopOpen, err := open.startTailnet(ctx, handler)
	if err != nil {
		t.Fatalf("startTailnet: %v", err)
	}
	t.Cleanup(stopOpen)

	client := startTestTailnetClient(t, ctx, controlURL, "aegis")

	// 1. With no allow list, a tailnet peer reaches the handler.
	addr := peerAddr(t, ctx, client, "conduit-open")
	status, body := getOverTailnet(t, ctx, client, fmt.Sprintf("http://%s:8080/health", addr))
	if status != http.StatusOK || body != "conduit saw /health" {
		t.Fatalf("open listener: %d %q", status, body)
	}

	// 2. The peer check uses the tailnet's own answer about who is
	// calling: an allow list that does not name the caller refuses it
	// before the handler runs.
	closed := testTailnetGateway(t, controlURL, "conduit-closed", 8081, []string{"someone-else@example.com"})
	stopClosed, err := closed.startTailnet(ctx, handler)
	if err != nil {
		t.Fatalf("startTailnet (closed): %v", err)
	}
	t.Cleanup(stopClosed)
	addr = peerAddr(t, ctx, client, "conduit-closed")
	status, body = getOverTailnet(t, ctx, client, fmt.Sprintf("http://%s:8081/health", addr))
	if status != http.StatusForbidden || strings.Contains(body, "conduit saw") {
		t.Fatalf("a peer outside allowed_logins got through: %d %q", status, body)
	}

	// 3. Naming the caller's login lets it in.
	lc, err := client.LocalClient()
	if err != nil {
		t.Fatal(err)
	}
	st, err := lc.Status(ctx)
	if err != nil || st.Self == nil {
		t.Fatalf("client status: %v", err)
	}
	login := ""
	if profile, ok := st.User[st.Self.UserID]; ok {
		login = profile.LoginName
	}
	if login == "" {
		t.Fatal("the test tailnet gave the client no login name")
	}
	named := testTailnetGateway(t, controlURL, "conduit-named", 8082, []string{strings.ToUpper(login)})
	stopNamed, err := named.startTailnet(ctx, handler)
	if err != nil {
		t.Fatalf("startTailnet (named): %v", err)
	}
	t.Cleanup(stopNamed)
	addr = peerAddr(t, ctx, client, "conduit-named")
	status, body = getOverTailnet(t, ctx, client, fmt.Sprintf("http://%s:8082/api/x", addr))
	if status != http.StatusOK || body != "conduit saw /api/x" {
		t.Fatalf("a peer named in allowed_logins was refused: %d %q", status, body)
	}
}
