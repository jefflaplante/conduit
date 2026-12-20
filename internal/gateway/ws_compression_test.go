package gateway

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"conduit/internal/config"
)

// countingConn counts the bytes the client reads off the wire.
type countingConn struct {
	net.Conn
	read *atomic.Int64
}

func (c countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func compressingDialer(read *atomic.Int64) *websocket.Dialer {
	return &websocket.Dialer{
		EnableCompression: true,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return countingConn{Conn: c, read: read}, nil
		},
	}
}

func onlyClient(t *testing.T, ws *WebSocketService) *Client {
	t.Helper()
	waitFor(t, 2*time.Second, "client registered", func() bool { return clientCount(ws) == 1 })
	ws.ClientMu.RLock()
	defer ws.ClientMu.RUnlock()
	for _, c := range ws.Clients {
		return c
	}
	return nil
}

// tileLike is a scene-shaped JSON frame of about n bytes.
func tileLike(n int) []byte {
	var b strings.Builder
	b.WriteString(`{"type":"surface_home","op":{"op":"widget.put","widget":{"id":"plugin.fuel.today","root":{"type":"stack","children":[`)
	for i := 0; b.Len() < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":"progress","label":"Protein 74.5 of 140 g","tone":"ok","value":0.53}`)
	}
	b.WriteString(`]}}}}`)
	return []byte(b.String())
}

func TestWSCompression_NegotiatedAndRoundTrips(t *testing.T) {
	gw, url, cleanup := newWSLifecycleGateway(t, func(ws *WebSocketService) { ws.Upgrader.EnableCompression = true })
	defer cleanup()

	var wire atomic.Int64
	c, resp, err := compressingDialer(&wire).Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if got := resp.Header.Get("Sec-WebSocket-Extensions"); !strings.HasPrefix(got, "permessage-deflate") {
		t.Fatalf("extension not negotiated: %q", got)
	}
	client := onlyClient(t, gw.ws)

	expect := func(frame []byte, compressed bool) {
		t.Helper()
		before := wire.Load()
		client.Send <- frame
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, got, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(got) != string(frame) {
			t.Fatalf("frame changed in transit (%d -> %d bytes)", len(frame), len(got))
		}
		n := wire.Load() - before
		if compressed && n > int64(len(frame))/3 {
			t.Fatalf("%d-byte frame took %d bytes on the wire; want compressed", len(frame), n)
		}
		if !compressed && n < int64(len(frame)) {
			t.Fatalf("%d-byte frame took %d bytes on the wire; want it sent plain", len(frame), n)
		}
	}
	expect(tileLike(20000), true)
	small := []byte(`{"type":"stream_delta","id":"sd_1","session_key":"tui_alpha","request_id":"r1","delta":"Acme Acme Acme Acme ","seq":2,"t_ms":4310}`)
	expect(small, false)
	expect(tileLike(compressMinBytes), true)
}

func TestWSCompression_OffWhenDisabled(t *testing.T) {
	_, url, cleanup := newWSLifecycleGateway(t, nil)
	defer cleanup()
	var wire atomic.Int64
	c, resp, err := compressingDialer(&wire).Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if got := resp.Header.Get("Sec-WebSocket-Extensions"); got != "" {
		t.Fatalf("extension negotiated with compression off: %q", got)
	}
}

// A compressed message is bounded by its decompressed size, not its size on
// the wire: 4 MiB of zeros deflates to a few KB.
func TestWSCompression_InflatedMessageOverLimitClosesConnection(t *testing.T) {
	gw, url, cleanup := newWSLifecycleGateway(t, func(ws *WebSocketService) { ws.Upgrader.EnableCompression = true })
	defer cleanup()
	gw.config.WebSocket.MaxMessageSize = 64 << 10

	var wire atomic.Int64
	c, _, err := compressingDialer(&wire).Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	onlyClient(t, gw.ws)

	// Under the limit (compressed): the connection stays up.
	if err := c.WriteMessage(websocket.TextMessage, tileLike(32<<10)); err != nil {
		t.Fatalf("write: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if clientCount(gw.ws) != 1 {
		t.Fatal("connection closed for a message under the limit")
	}

	if err := c.WriteMessage(websocket.TextMessage, make([]byte, 4<<20)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err = c.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("want close 1009, got %v", err)
	}
	waitFor(t, 2*time.Second, "client removed", func() bool { return clientCount(gw.ws) == 0 })
}

func TestWebSocketConfig_CompressionDefaultOn(t *testing.T) {
	var c config.WebSocketConfig
	if !c.CompressionEnabled() {
		t.Fatal("compression should default on")
	}
	off := false
	c.Compression = &off
	if c.CompressionEnabled() {
		t.Fatal("compression: false should turn it off")
	}
}
