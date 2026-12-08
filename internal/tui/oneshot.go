package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// A one-shot client for `conduit` subcommands that need to send a few frames
// and read their answers, then hang up. The TUI's WSClient does this job for
// an interactive session, but it is built around a Bubble Tea inbox; a CLI
// command wants a plain call. Both dial the gateway the same way: the token
// travels in the WebSocket subprotocols, as conduit-auth, <token>.
//
// Calls are made one at a time. The type is not safe for concurrent Call*s.

// OneShot is one WebSocket connection to the gateway.
type OneShot struct {
	conn   *websocket.Conn
	frames chan map[string]interface{}

	writeMu sync.Mutex // the send pump: one writer at a time

	closeOnce sync.Once
	closed    chan struct{}
}

// frameBuffer is how many unread frames queue up before the reader blocks.
// A command reads a handful of frames per call; the buffer only has to cover
// the burst that follows a client_hello.
const frameBuffer = 64

// DialGateway connects to the gateway at wsURL and authenticates with token.
// It fails when token is empty: there is nothing to fall back to, and a
// command that silently ran unauthenticated would be worse than one that
// refused to run.
func DialGateway(ctx context.Context, wsURL, token string) (*OneShot, error) {
	if token == "" {
		return nil, fmt.Errorf("no authentication token (use --token, or run `conduit tui` once so one is saved)")
	}
	dialer := websocket.Dialer{
		Subprotocols:     []string{"conduit-auth", token},
		HandshakeTimeout: 10 * time.Second,
	}
	conn, _, err := dialer.DialContext(ctx, wsURL, http.Header{})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the gateway at %s: %w", wsURL, err)
	}
	c := &OneShot{
		conn:   conn,
		frames: make(chan map[string]interface{}, frameBuffer),
		closed: make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// readLoop is the only goroutine that reads the connection. Every frame it
// decodes is queued for the next Call; a read error ends the connection and
// is reported to whoever is waiting.
func (c *OneShot) readLoop() {
	defer close(c.frames)
	for {
		var frame map[string]interface{}
		if err := c.conn.ReadJSON(&frame); err != nil {
			return
		}
		select {
		case c.frames <- frame:
		case <-c.closed:
			return
		}
	}
}

// Call sends msg and waits for a frame of type want, discarding the frames
// that arrive before it (the gateway sends its greeting, session state and
// surface snapshots unprompted). An error_response is always taken as the
// answer, whatever want is: the gateway refused the request, and reporting
// that beats waiting for a reply that is never coming. The frame's id is set
// when it is empty.
func (c *OneShot) Call(msg map[string]interface{}, want string) (map[string]interface{}, error) {
	return c.CallContext(context.Background(), msg, want)
}

// CallContext is Call with a deadline. With no deadline a command whose
// reply never arrives would hang for ever.
func (c *OneShot) CallContext(ctx context.Context, msg map[string]interface{}, want string) (map[string]interface{}, error) {
	if err := c.send(msg); err != nil {
		return nil, err
	}
	for {
		select {
		case frame, ok := <-c.frames:
			if !ok {
				return nil, fmt.Errorf("the gateway closed the connection before answering")
			}
			switch frame["type"] {
			case "error_response":
				return nil, gatewayError(frame)
			case want:
				return frame, nil
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("no %s from the gateway: %w", want, ctx.Err())
		}
	}
}

// send writes one frame to the connection.
func (c *OneShot) send(msg map[string]interface{}) error {
	if _, has := msg["id"]; !has {
		msg["id"] = fmt.Sprintf("cli_%d", time.Now().UnixNano())
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("could not encode the request: %w", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		return fmt.Errorf("could not send to the gateway: %w", err)
	}
	return nil
}

// gatewayError turns an error_response into an error that names the code.
func gatewayError(frame map[string]interface{}) error {
	code, _ := frame["code"].(string)
	message, _ := frame["message"].(string)
	if code == "" {
		code = "error"
	}
	return &GatewayError{Code: code, Message: message}
}

// GatewayError is a request the gateway refused.
type GatewayError struct {
	Code    string
	Message string
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("gateway refused the request (%s): %s", e.Code, e.Message)
}

// Close hangs up. Safe to call more than once.
func (c *OneShot) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		err = c.conn.Close()
	})
	return err
}
