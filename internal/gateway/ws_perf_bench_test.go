package gateway

import (
	"encoding/json"
	"testing"
	"time"

	"conduit/internal/protocol"
)

// What the instrumentation costs on the path every stream delta takes
// (docs/performance.md "Cost"): run with
//
//	go test ./internal/gateway/ -run '^$' -bench 'BenchmarkStreamDelta' -benchmem

func benchClient() *Client {
	return &Client{ID: "bench", Role: "client", Send: make(chan []byte, 256), CloseFrame: make(chan []byte, 1)}
}

func benchDelta() *protocol.StreamDelta {
	return &protocol.StreamDelta{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamDelta, ID: "sd_1", Timestamp: time.Unix(1700000000, 0).UTC()},
		SessionKey:  "tui_alpha", RequestID: "r1", Delta: "a few words of the reply ", Seq: 12,
	}
}

// The send path as it was before: encode, hand over without blocking.
func BenchmarkStreamDeltaSend_Uninstrumented(b *testing.B) {
	c, msg := benchClient(), benchDelta()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		data, err := json.Marshal(msg)
		if err != nil {
			b.Fatal(err)
		}
		select {
		case c.Send <- data:
		default:
		}
		<-c.Send
	}
}

// The send path as it is: the same, plus the frame's type, the two
// per-type counters and the buffer-depth sample.
func BenchmarkStreamDeltaSend_Instrumented(b *testing.B) {
	g := &Gateway{}
	c, msg := benchClient(), benchDelta()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		g.sendToClient(c, msg)
		<-c.Send
	}
}

// The same with the frame time stamped first, as the turn sink does for
// every stream frame (the t_ms field is then on the wire, 13 bytes more).
func BenchmarkStreamDeltaSend_InstrumentedAndStamped(b *testing.B) {
	g := &Gateway{}
	c, msg := benchClient(), benchDelta()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		stampFrameTime(msg)
		g.sendToClient(c, msg)
		<-c.Send
	}
}

// The instrumentation alone, without the encoding it rides on.
func BenchmarkStreamDeltaInstrumentationOnly(b *testing.B) {
	c, msg := benchClient(), benchDelta()
	data, _ := json.Marshal(msg)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		stampFrameTime(msg)
		queueFrame(c, frameTypeIndex(msg), data)
		<-c.Send
	}
}

// Its counterpart: the bare hand-over.
func BenchmarkStreamDeltaHandOverOnly(b *testing.B) {
	c, msg := benchClient(), benchDelta()
	data, _ := json.Marshal(msg)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		select {
		case c.Send <- data:
		default:
		}
		<-c.Send
	}
}
