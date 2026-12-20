package gateway

import (
	"errors"
	"io"
	"time"

	"github.com/gorilla/websocket"
)

// WebSocket compression (permessage-deflate, RFC 7692).
//
// The upgrader offers it when config websocket.compression is on (the
// default) and the client asks: Aegis's URLSessionWebSocketTask always does,
// the TUI's gorilla dialer never does. gorilla supports only
// server_no_context_takeover + client_no_context_takeover, so every message
// is compressed on its own (level 1, pooled writers: no per-connection
// compressor state). Big frames (tile puts, home and entity snapshots,
// history pages, tool results) shrink to roughly 15-50%; a stream_delta of
// ~240 bytes saves only ~20%, so frames under compressMinBytes go out plain.

// compressMinBytes is the smallest outbound frame worth compressing. Below
// it the saving is a few dozen bytes for ~10 µs of CPU, and the frame fits
// in one packet either way.
const compressMinBytes = 512

// compressFrame decides, per message, whether the next WriteMessage on c is
// compressed. It does nothing on a connection that did not negotiate
// compression. Must be called from the connection's single writer.
func compressFrame(c *websocket.Conn, message []byte) {
	c.EnableWriteCompression(len(message) >= compressMinBytes)
}

// errMessageTooBig is returned by ReadMessage for a message whose
// decompressed size passes the limit.
var errMessageTooBig = errors.New("websocket: message too big after decompression")

// ReadMessage reads the next data message from client, as Conn.ReadMessage
// does, but bounds the message's DECOMPRESSED size by limit. gorilla's
// SetReadLimit (set too, by PrepareRead) counts the bytes on the wire, so a
// small compressed message could otherwise inflate to gigabytes in memory.
// A message over the limit closes the connection with 1009 (message too big),
// as gorilla does for its own limit.
func (s *WebSocketService) ReadMessage(client *Client, limit int64) ([]byte, error) {
	_, r, err := client.Conn.NextReader()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		return io.ReadAll(r)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		// WriteControl is safe alongside the write pump's writes.
		_ = client.Conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseMessageTooBig, ""),
			time.Now().Add(time.Second))
		return nil, errMessageTooBig
	}
	return data, nil
}
