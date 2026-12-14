//go:build manual

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// client is one WebSocket connection speaking the gateway's client
// protocol, as the TUI or a rich client does.
type client struct {
	conn    *websocket.Conn
	session string
	seq     int

	mirrorDeltas atomic.Int64
}

// frame holds the fields perfbench reads from any gateway frame.
type frame struct {
	Type       string `json:"type"`
	Action     string `json:"action"`
	SessionKey string `json:"session_key"`
	RequestID  string `json:"request_id"`
	Delta      string `json:"delta"`
	Mirror     bool   `json:"mirror"`
	Code       string `json:"code"`
	Message    string `json:"message"`
}

func dial(e *env, live bool) (*client, error) {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+e.token)
	conn, _, err := websocket.DefaultDialer.Dial(e.wsURL, h)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(64 << 20)
	c := &client{conn: conn}
	if live {
		err = c.send(map[string]any{
			"type": "client_hello", "client": "perfbench", "version": "1",
			"capabilities": []string{"threads.v1", "threads.live.v1"},
		})
	}
	return c, err
}

func (c *client) send(v any) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.conn.WriteJSON(v)
}

func (c *client) read(timeout time.Duration) (frame, error) {
	var f frame
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	_, raw, err := c.conn.ReadMessage()
	if err != nil {
		return f, err
	}
	err = json.Unmarshal(raw, &f)
	return f, err
}

func (c *client) createSession() error {
	if err := c.send(map[string]any{"type": "session_switch", "action": "create", "request_id": "create"}); err != nil {
		return err
	}
	for {
		f, err := c.read(10 * time.Second)
		if err != nil {
			return err
		}
		if f.Type == "session_switch" && f.Action == "created" {
			c.session = f.SessionKey
			return nil
		}
		if f.Type == "error_response" {
			return fmt.Errorf("%s: %s", f.Code, f.Message)
		}
	}
}

// watch opens another connection's session without making it this
// connection's own, as a second device showing the same thread does.
func (c *client) watch(session string) error {
	c.session = session
	if err := c.send(map[string]any{"type": "session_switch", "action": "watch", "session_key": session, "history": false}); err != nil {
		return err
	}
	time.Sleep(50 * time.Millisecond)
	return nil
}

// drain reads until the connection closes, counting mirrored deltas.
func (c *client) drain() {
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Minute))
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		// Cheap test first: most frames here are deltas.
		if strings.Contains(string(raw[:min(len(raw), 40)]), `"stream_delta"`) {
			c.mirrorDeltas.Add(1)
		}
	}
}

func (c *client) close() { _ = c.conn.Close() }

type turnResult struct {
	total  time.Duration
	ttft   time.Duration
	relay  []time.Duration // per delta: model sent it -> this client read it
	deltas int
}

// turn sends one chat message and reads the reply to its stream_end.
func (c *client) turn(sc scenario, index int) (turnResult, error) {
	c.seq++
	reqID := "r" + strconv.Itoa(c.seq)
	text := fmt.Sprintf("Turn %d. bench{deltas=%d bytes=%d delay=%s tools=%d}", index, sc.Deltas, sc.Bytes, sc.Delay, sc.Tools)
	var tr turnResult
	start := time.Now()
	if err := c.send(map[string]any{"type": "chat_message", "session_key": c.session, "request_id": reqID, "text": text}); err != nil {
		return tr, err
	}
	for {
		f, err := c.read(60 * time.Second)
		if err != nil {
			return tr, err
		}
		now := time.Now()
		switch f.Type {
		case "stream_delta":
			if f.RequestID != reqID {
				continue
			}
			if tr.deltas == 0 {
				tr.ttft = now.Sub(start)
			}
			tr.deltas++
			// A frame may carry several model deltas; the first stamp is
			// the oldest, so this is the worst case for the frame.
			if i := strings.IndexByte(f.Delta, '~'); i >= 0 {
				if j := strings.IndexByte(f.Delta[i+1:], '~'); j > 0 {
					if ns, err := strconv.ParseInt(f.Delta[i+1:i+1+j], 10, 64); err == nil {
						tr.relay = append(tr.relay, now.Sub(time.Unix(0, ns)))
					}
				}
			}
		case "stream_end":
			if f.RequestID != reqID {
				continue
			}
			tr.total = now.Sub(start)
			return tr, nil
		case "error_response":
			return tr, fmt.Errorf("%s: %s", f.Code, f.Message)
		}
	}
}
