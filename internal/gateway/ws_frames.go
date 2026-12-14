package gateway

import (
	"conduit/internal/monitoring"
	"conduit/internal/protocol"
)

// Frame accounting for the WebSocket send and receive paths
// (docs/performance.md). Every frame the gateway queues to a connection
// goes through queueFrame, which is where the per-type counters and the
// send-buffer depth are recorded.

// frameTyped is what every protocol message is (protocol.BaseMessage).
type frameTyped interface {
	FrameType() protocol.MessageType
}

// frameTypeIndex returns msg's frame type as an index into
// monitoring.FrameTypeLabel. The type is read from the message itself and
// then matched against the fixed allow-list: anything else, a value no
// handler knows included, is "other".
func frameTypeIndex(msg interface{}) int {
	switch m := msg.(type) {
	case frameTyped:
		return monitoring.FrameTypeIndex(string(m.FrameType()))
	case map[string]string:
		return monitoring.FrameTypeIndex(m["type"])
	case map[string]interface{}:
		t, _ := m["type"].(string)
		return monitoring.FrameTypeIndex(t)
	}
	return monitoring.FrameTypeIndex(monitoring.FrameTypeOther)
}

// Frame types queued without a protocol message in hand.
var (
	frameSystem      = monitoring.FrameTypeIndex("system")
	frameEntityState = monitoring.FrameTypeIndex(string(protocol.TypeEntityState))
	frameClientCall  = monitoring.FrameTypeIndex(string(protocol.TypeClientCall))
)

// queueFrame hands an encoded frame of type ft (frameTypeIndex) to the
// connection's send pump without blocking and reports whether it was
// queued. It records the frame and samples the buffer's depth: what is
// waiting once the frame is in, or the buffer's capacity when it did not
// fit.
func queueFrame(c *Client, ft int, data []byte) bool {
	p := monitoring.Perf()
	select {
	case c.Send <- data:
		p.WSFramesSent.At(ft).Inc()
		p.WSFrameSentBytes.At(ft).Add(int64(len(data)))
		p.WSSendBufferDepth.Observe(int64(len(c.Send)))
		return true
	default:
		p.WSSendBufferDepth.Observe(int64(cap(c.Send)))
		return false
	}
}

// countFrameReceived records one frame read from a connection. parsed is
// what protocol.ParseMessage made of it (nil when it could not be read).
func countFrameReceived(parsed interface{}, size int) {
	ft := frameTypeIndex(parsed)
	p := monitoring.Perf()
	p.WSFramesReceived.At(ft).Inc()
	p.WSFrameReceivedBytes.At(ft).Add(int64(size))
}
