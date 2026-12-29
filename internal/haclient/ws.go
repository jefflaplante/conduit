package haclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"conduit/internal/entities/ha"

	"github.com/gorilla/websocket"
)

var errSessionClosed = errors.New("home assistant websocket closed")

// session is one authenticated WebSocket connection.
type session struct {
	c    *Client
	conn *websocket.Conn
	sink Sink
	q    *queue
	wmu  sync.Mutex // one writer at a time (WriteControl may run beside it)

	mu      sync.Mutex
	nextID  int
	pending map[int]*pendingReq
	closed  bool
	err     error         // why the reader stopped
	done    chan struct{} // closed when the reader stops

	relate chan struct{} // a round of relations is wanted; nil: the sink takes none
}

type pendingReq struct {
	decode func(*json.Decoder) error
	ch     chan reply // buffered 1
}

type reply struct {
	success bool
	err     *wsError
	decErr  error
}

// session runs one connection: connect, authenticate, sync, then deliver
// events until the connection fails or ctx is done. Every goroutine it
// starts has exited when it returns.
func (c *Client) session(ctx context.Context, sink Sink) error {
	conn, resp, err := c.dial.DialContext(ctx, c.wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	conn.SetReadLimit(c.t.maxMessage)
	stopAuth := context.AfterFunc(ctx, func() { _ = conn.Close() }) // auth honours ctx
	err = c.authenticate(conn)
	stopAuth()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	s := &session{c: c, conn: conn, sink: sink, q: newQueue(c.t.maxQueued), pending: map[int]*pendingReq{}, done: make(chan struct{})}
	sctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(sctx, func() { _ = conn.Close() }) // unblocks the reader
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.read()
		cancel()
	}()
	go func() {
		defer wg.Done()
		s.ping(sctx)
	}()
	if rs, ok := sink.(RelationSink); ok {
		s.relate = make(chan struct{}, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.relations(sctx, rs)
		}()
	}
	err = s.run(sctx, sink)
	cancel()
	stop()
	_ = conn.Close()
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if s.err != nil { // the reader's error explains the end better than ours
		return s.err
	}
	return err
}

// authenticate runs HA's login: auth_required, auth, then auth_ok or
// auth_invalid. The token is written only into the auth message.
func (c *Client) authenticate(conn *websocket.Conn) error {
	_ = conn.SetReadDeadline(time.Now().Add(c.t.handshakeTimeout))
	defer conn.SetReadDeadline(time.Time{})
	var m struct {
		Type string `json:"type"`
	}
	read := func() error {
		_, r, err := conn.NextReader()
		if err != nil {
			return fmt.Errorf("auth: %w", err)
		}
		m.Type = ""
		if err := json.NewDecoder(r).Decode(&m); err != nil {
			return fmt.Errorf("auth: unreadable message: %w", err)
		}
		c.noteMessage()
		return nil
	}
	if err := read(); err != nil {
		return err
	}
	if m.Type != "auth_required" {
		return fmt.Errorf("auth: expected auth_required, got %q", clipType(m.Type))
	}
	msg, err := json.Marshal(struct {
		Type        string `json:"type"`
		AccessToken string `json:"access_token"`
	}{"auth", c.token.Reveal()})
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(c.t.handshakeTimeout))
	err = conn.WriteMessage(websocket.TextMessage, msg)
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if err := read(); err != nil {
		return err
	}
	switch m.Type {
	case "auth_ok":
		return nil
	case "auth_invalid":
		return ErrAuthInvalid
	}
	return fmt.Errorf("auth: expected auth_ok, got %q", clipType(m.Type))
}

// read is the only reader. It routes results to waiting requests and
// events to the queue, and stops on the first error.
func (s *session) read() {
	t := s.c.t
	conn := s.conn
	extend := func() { _ = conn.SetReadDeadline(time.Now().Add(t.readTimeout)) }
	conn.SetPongHandler(func(string) error {
		extend()
		s.c.noteMessage()
		return nil
	})
	extend()
	for {
		_, r, err := conn.NextReader()
		if err != nil {
			s.stop(err)
			return
		}
		f, err := readFrame(r, s.decoderFor)
		if err != nil {
			s.stop(fmt.Errorf("unreadable message: %w", err))
			return
		}
		s.c.noteMessage()
		extend()
		s.dispatch(f)
	}
}

func (s *session) dispatch(f frame) {
	switch f.Type {
	case "result":
		s.mu.Lock()
		p := s.pending[f.ID]
		delete(s.pending, f.ID)
		s.mu.Unlock()
		if p != nil {
			p.ch <- reply{success: f.Success, err: f.Error, decErr: f.decErr}
		}
	case "event":
		if f.Event == nil {
			return
		}
		switch f.Event.EventType {
		case "state_changed":
			d := f.Event.Data
			if d.EntityID == "" {
				return
			}
			ev := ha.StateEvent{EntityID: d.EntityID, Removed: d.NewState == nil}
			if d.NewState != nil {
				ev = d.NewState.event()
				ev.EntityID = d.EntityID
			}
			s.q.push(ev)
		case "entity_registry_updated":
			// Reported to the source at once, so a renamed or swapped
			// entity id stops taking commands before its state events are
			// applied; the registries are fetched later (debounced). An
			// event without ids marks every entity.
			var ids []string
			for _, id := range []string{f.Event.Data.EntityID, f.Event.Data.OldEntityID} {
				if id != "" {
					ids = append(ids, id)
				}
			}
			s.c.deliverErr("registry change", s.sink.RegistryChanged(ids...))
			s.q.registryChanged()
		case "device_registry_updated":
			// Only that device's entities wait (a device change can alter
			// the Zigbee classification); without a device id nothing is
			// marked.
			s.c.deliverErr("device change", s.sink.DeviceChanged(f.Event.Data.DeviceID))
			s.q.registryChanged()
		case "area_registry_updated":
			// Names and areas only: cannot change which device an entity
			// id names, so nothing is marked.
			s.q.registryChanged()
		case automationReloaded:
			s.wantRelations()
		}
	}
}

func (s *session) decoderFor(id int) func(*json.Decoder) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pending[id]; p != nil {
		return p.decode
	}
	return nil
}

// stop records why the reader stopped and fails every waiting request.
func (s *session) stop(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if errors.Is(err, websocket.ErrReadLimit) {
		err = fmt.Errorf("message larger than %d bytes: %w", s.c.t.maxMessage, err)
	}
	s.err = err
	s.pending = map[int]*pendingReq{}
	close(s.done)
}

// ping sends a WebSocket ping every pingInterval; the pong (or any frame)
// extends the read deadline, so a silent connection fails the reader.
func (s *session) ping(ctx context.Context) {
	tick := time.NewTicker(s.c.t.pingInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
				_ = s.conn.Close()
				return
			}
		}
	}
}

// request sends one command and waits for its result. decode, when not
// nil, receives the result value as it is read.
func (s *session) request(ctx context.Context, msg map[string]any, decode func(*json.Decoder) error) (reply, error) {
	p := &pendingReq{decode: decode, ch: make(chan reply, 1)}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return reply{}, errSessionClosed
	}
	s.nextID++
	id := s.nextID
	s.pending[id] = p
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}
	msg["id"] = id
	b, err := json.Marshal(msg)
	if err != nil {
		forget()
		return reply{}, err
	}
	s.wmu.Lock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err = s.conn.WriteMessage(websocket.TextMessage, b)
	_ = s.conn.SetWriteDeadline(time.Time{})
	s.wmu.Unlock()
	if err != nil {
		forget()
		_ = s.conn.Close()
		return reply{}, errSessionClosed
	}
	select {
	case r := <-p.ch:
		return r, nil
	case <-ctx.Done():
		forget()
		return reply{}, ctx.Err()
	case <-s.done:
		select {
		case r := <-p.ch:
			return r, nil
		default:
			return reply{}, errSessionClosed
		}
	}
}

// command runs a sync command that must succeed.
func (s *session) command(ctx context.Context, typ string, extra map[string]any, decode func(*json.Decoder) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.c.t.requestTimeout)
	defer cancel()
	msg := map[string]any{"type": typ}
	for k, v := range extra {
		msg[k] = v
	}
	r, err := s.request(ctx, msg, decode)
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", typ, err)
	case r.decErr != nil:
		return fmt.Errorf("%s: %w", typ, r.decErr)
	case !r.success:
		code := ""
		if r.err != nil {
			code = clipType(r.err.Code)
		}
		return fmt.Errorf("%s failed: %s", typ, code)
	}
	return nil
}

// callService sends call_service and classifies a failure. HA's message
// text is inspected only to recognize a rejected alarm code and is then
// dropped.
func (s *session) callService(ctx context.Context, domain, service string, data map[string]any) error {
	r, err := s.request(ctx, map[string]any{"type": "call_service", "domain": domain, "service": service, "service_data": data}, nil)
	switch {
	case err != nil && errors.Is(err, context.DeadlineExceeded):
		return &ha.CallError{Kind: ha.KindTimeout}
	case err != nil:
		return &ha.CallError{Kind: ha.KindNetwork}
	case r.success:
		return nil
	}
	if r.err == nil {
		return &ha.CallError{Kind: ha.KindFailed}
	}
	return &ha.CallError{Kind: wsKind(*r.err)}
}

// wsKind classifies a call_service error object by HA's error code
// (homeassistant/components/websocket_api/const.py: unauthorized,
// not_found, timeout, service_validation_error, home_assistant_error,
// invalid_format, unknown_error) and, for validation errors, by the
// translation key only (never by message text):
//   - "invalid_code": a rejected alarm code (raised as
//     ServiceValidationError by alarm platforms, e.g.
//     homeassistant/components/manual/alarm_control_panel.py).
//   - "code_arm_required": arming needs a code and none was given
//     (homeassistant/components/alarm_control_panel/__init__.py,
//     check_code_arm_required).
func wsKind(e wsError) ha.ErrorKind {
	switch e.Code {
	case "unauthorized":
		return ha.KindUnauthorized
	case "not_found":
		return ha.KindNotFound
	case "timeout":
		return ha.KindTimeout
	}
	switch e.TranslationKey {
	case "invalid_code":
		return ha.KindWrongCode
	case "code_arm_required":
		return ha.KindCodeRequired
	}
	return ha.KindFailed
}

func clipType(s string) string {
	if len(s) > 40 {
		s = s[:40]
	}
	return strings.ToValidUTF8(s, "")
}
