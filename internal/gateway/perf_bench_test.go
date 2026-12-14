package gateway

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"conduit/internal/config"
	"conduit/internal/protocol"
)

// Micro-benchmarks for the per-delta path of a WebSocket turn. They pair
// with the whole-gateway harness in test/scripts/perfbench.
//
//	go test ./internal/gateway -run '^$' -bench 'Perf' -benchmem

func perfBenchGateway(b *testing.B) *Gateway {
	b.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ws := NewWebSocketService(logger, websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}, 16)
	return &Gateway{logger: logger, ws: ws, config: &config.Config{}, monitoring: &MonitoringService{}}
}

// perfBenchClient is a connection whose send buffer is read and dropped.
func perfBenchClient(b *testing.B, g *Gateway, id string, live bool, watch string) *Client {
	b.Helper()
	c := &Client{ID: id, Send: make(chan []byte, 256), CloseFrame: make(chan []byte, 1), Owner: true}
	if live {
		c.setThreadsAllowed(true)
		c.setLive(true)
	}
	if watch != "" {
		c.SetSessionKey(watch)
	}
	g.ws.ClientMu.Lock()
	g.ws.Clients[id] = c
	g.ws.ClientMu.Unlock()
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-c.Send:
			case <-stop:
				return
			}
		}
	}()
	b.Cleanup(func() { close(stop) })
	return c
}

func perfDelta(text string) *protocol.StreamDelta {
	now := time.Now()
	return &protocol.StreamDelta{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamDelta, ID: fmt.Sprintf("sd_%d", now.UnixNano()), Timestamp: now},
		SessionKey:  "tui_bench_session", RequestID: "r1", Delta: text,
	}
}

// BenchmarkPerfLiveTurnReply delivers one whole reply of n deltas through a
// live turn (numbering, catch-up buffer, send). ns/op and B/op are per
// reply: a linear path costs the same per delta whatever n is.
func BenchmarkPerfLiveTurnReply(b *testing.B) {
	for _, n := range []int{200, 1000, 4000} {
		for _, watchers := range []int{0, 8} {
			b.Run(fmt.Sprintf("deltas=%d/watchers=%d", n, watchers), func(b *testing.B) {
				g := perfBenchGateway(b)
				starter := perfBenchClient(b, g, "starter", true, "tui_bench_session")
				for w := 0; w < watchers; w++ {
					perfBenchClient(b, g, fmt.Sprintf("w%d", w), true, "tui_bench_session")
				}
				text := strings.Repeat("x", 23) + " "
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					lt := newLiveTurn(g, starter, "tui_bench_session", "r1", "t1", nil)
					now := time.Now()
					lt.deliver(&protocol.StreamStart{
						BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamStart, ID: "ss", Timestamp: now},
						SessionKey:  "tui_bench_session", RequestID: "r1"})
					for d := 0; d < n; d++ {
						lt.deliver(perfDelta(text))
					}
					lt.end()
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/delta")
			})
		}
	}
}

// BenchmarkPerfSendToClient is one frame to one connection: the JSON
// encoding every recipient of a frame pays today.
func BenchmarkPerfSendToClient(b *testing.B) {
	g := perfBenchGateway(b)
	c := perfBenchClient(b, g, "c", false, "")
	d := perfDelta(strings.Repeat("x", 23) + " ")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g.sendToClient(c, d)
	}
}
