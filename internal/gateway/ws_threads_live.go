package gateway

import (
	"fmt"
	"sync"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// Thread sync Phase 3 (threads.live.v1; docs/rich-client.md "Live mirror,
// steering, interrupt"): a turn started by one connection is mirrored to
// the principal's other live connections that have the session open, with
// a per-turn sequence number and a bounded catch-up for a connection that
// opens the session mid-turn. Nothing here reaches a connection that did
// not negotiate threads.live.v1, nor another principal's connection.

// Catch-up bounds per turn.
const (
	liveMaxText  = 256 << 10 // delta text kept for catch-up (bytes)
	liveMaxTools = 64        // tool events kept for catch-up
)

// LiveCapable reports whether the connection negotiated threads.live.v1
// (and threads.v1 was honoured).
func (c *Client) LiveCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live && c.threadsAllowed
}

func (c *Client) setLive(v bool) {
	c.mu.Lock()
	c.live = v
	c.mu.Unlock()
}

// handleThreadsLiveHello applies threads.live.v1 from client_hello: only
// on a connection whose threads.v1 was honoured.
func (g *Gateway) handleThreadsLiveHello(client *Client, declared bool) {
	client.setLive(declared && client.threadsPermitted())
}

// liveRegistry holds the running turn of each session that a WebSocket
// connection started (one per session: the turn lock).
type liveRegistry struct {
	mu    sync.Mutex
	turns map[string]*wsLiveTurn
}

func (g *Gateway) liveTurns() *liveRegistry {
	g.liveOnce.Do(func() { g.live = &liveRegistry{turns: map[string]*wsLiveTurn{}} })
	return g.live
}

func (r *liveRegistry) get(key string) *wsLiveTurn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns[key]
}

func (r *liveRegistry) put(lt *wsLiveTurn) {
	r.mu.Lock()
	r.turns[lt.key] = lt
	r.mu.Unlock()
}

func (r *liveRegistry) drop(lt *wsLiveTurn) {
	r.mu.Lock()
	if r.turns[lt.key] == lt {
		delete(r.turns, lt.key)
	}
	r.mu.Unlock()
}

// liveFrame is one buffered frame of a turn with its sequence number.
type liveFrame struct {
	seq int
	msg interface{} // *protocol.StreamDelta, *protocol.ToolEvent or *protocol.CommandResponse (a copy)
}

// wsLiveTurn is one running turn's delivery state. mu serializes numbering,
// buffering and sending, so every connection gets the turn's frames in
// order and a catch-up never overlaps a live frame.
type wsLiveTurn struct {
	g         *Gateway
	key       string
	principal principal.Principal
	starter   *Client
	requestID string
	by        string // the starter's client name

	mu        sync.Mutex
	seq       int
	start     *protocol.StreamStart // as sent to the starter, without live fields
	startSeq  int
	frames    []liveFrame
	text      int // delta bytes in frames
	tools     int // tool events in frames
	truncated bool
	seen      map[*Client]bool        // mirror connections sent the turn so far
	userMsg   *protocol.ThreadMessage // the user message the turn answers (mirrors' stream_start)
	stopBy    string                  // who stopped it (interrupt, /stop)
	ended     bool
}

// stopRecord notes who is stopping the turn, for its cancelled stream_end.
func (lt *wsLiveTurn) stopRecord(by string) {
	lt.mu.Lock()
	lt.stopBy = by
	lt.mu.Unlock()
}

// liveRecipients returns the mirror connections of the turn: live
// connections of the same principal that have the session open, other
// than the starter. Callers hold lt.mu.
func (lt *wsLiveTurn) liveRecipients() []*Client {
	g := lt.g
	if g.ws == nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c == lt.starter || c.Gone() || !c.LiveCapable() || c.TurnPrincipal() != lt.principal || !c.Watches(lt.key) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// deliver numbers msg, sends it to the starter (stamped with seq only when
// the starter is live) and to every mirror connection (catching up the
// ones that join now), and buffers it for later joiners.
func (lt *wsLiveTurn) deliver(msg interface{}) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if lt.ended {
		return
	}
	lt.seq++
	seq := lt.seq
	if start, ok := msg.(*protocol.StreamStart); ok {
		cp := *start
		lt.start, lt.startSeq = &cp, seq
	}
	lt.toStarter(msg, seq)
	for _, c := range lt.liveRecipients() {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
			if _, isStart := msg.(*protocol.StreamStart); isStart {
				continue // the catch-up was this very frame
			}
		}
		lt.g.sendToClient(c, lt.st(msg, seq, true, false))
	}
	if _, isStart := msg.(*protocol.StreamStart); !isStart {
		lt.bufferLocked(msg, seq)
	}
}

// toStarter sends msg to the connection that started the turn, or, when
// it has gone, to the connections that may take its frames (heirs that are
// not live; live ones get mirror frames). Callers hold lt.mu.
func (lt *wsLiveTurn) toStarter(msg interface{}, seq int) {
	s := lt.starter
	if s != nil && !s.Gone() {
		if s.LiveCapable() {
			lt.g.sendToClient(s, lt.st(msg, seq, false, false))
		} else {
			lt.g.sendToClient(s, plain(msg))
		}
		return
	}
	for _, c := range lt.g.turnHeirs(s, lt.key) {
		if !c.LiveCapable() || c.TurnPrincipal() != lt.principal {
			lt.g.sendToClient(c, plain(msg))
		}
	}
}

// plain is a frame as a connection that is not live receives it: without
// the approval code a live prompt carries.
func plain(msg interface{}) interface{} {
	if cr, ok := msg.(*protocol.CommandResponse); ok && cr.ApprovalCode != "" {
		cp := *cr
		cp.ApprovalCode = ""
		return &cp
	}
	return msg
}

// liveOnly sends msg only to the turn's live connections (the starter
// when live, and mirrors): frames older clients never got (a cancelled
// turn's stream_end).
func (lt *wsLiveTurn) liveOnly(msg interface{}) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if lt.ended {
		return
	}
	lt.seq++
	seq := lt.seq
	if s := lt.starter; s != nil && !s.Gone() && s.LiveCapable() {
		lt.g.sendToClient(s, lt.st(msg, seq, false, false))
	}
	for _, c := range lt.liveRecipients() {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
		}
		lt.g.sendToClient(c, lt.st(msg, seq, true, false))
	}
}

// deliverError sends the turn's error: unchanged to a starting connection
// that is not live (and to no heir, as before), numbered with the turn's
// request id to the live ones.
func (lt *wsLiveTurn) deliverError(e *protocol.ErrorResponse) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if lt.ended {
		return
	}
	lt.seq++
	seq := lt.seq
	if s := lt.starter; s != nil && !s.Gone() {
		if s.LiveCapable() {
			lt.g.sendToClient(s, lt.st(e, seq, false, false))
		} else {
			lt.g.sendToClient(s, e)
		}
	}
	for _, c := range lt.liveRecipients() {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
		}
		lt.g.sendToClient(c, lt.st(e, seq, true, false))
	}
}

// cancelled ends a stopped turn for its live connections: stream_end with
// cancelled and who stopped it. Connections that are not live get nothing,
// as before.
func (lt *wsLiveTurn) cancelled(key, requestID string) {
	lt.mu.Lock()
	by := lt.stopBy
	lt.mu.Unlock()
	now := time.Now()
	lt.liveOnly(&protocol.StreamEnd{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamEnd, ID: fmt.Sprintf("se_%d", now.UnixNano()), Timestamp: now},
		SessionKey:  key,
		RequestID:   requestID,
		Cancelled:   true,
		By:          by,
	})
}

// join catches a connection up on the turn now (it opened the session).
func (lt *wsLiveTurn) join(c *Client) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if lt.ended || lt.start == nil || c == lt.starter || lt.seen[c] || c.Gone() || !c.LiveCapable() ||
		c.TurnPrincipal() != lt.principal || !c.Watches(lt.key) {
		return
	}
	lt.catchUpLocked(c)
}

// catchUpLocked sends c the turn so far: its stream_start, then the
// buffered frames with their own sequence numbers. Callers hold lt.mu.
func (lt *wsLiveTurn) catchUpLocked(c *Client) {
	if lt.seen == nil {
		lt.seen = map[*Client]bool{}
	}
	lt.seen[c] = true
	if lt.start == nil {
		return
	}
	late := len(lt.frames) > 0 || lt.seq > lt.startSeq
	start := lt.st(lt.start, lt.startSeq, true, late).(*protocol.StreamStart)
	start.Truncated = lt.truncated
	lt.g.sendToClient(c, start)
	for _, f := range lt.frames {
		lt.g.sendToClient(c, lt.st(f.msg, f.seq, true, true))
	}
}

// bufferLocked keeps a frame for catch-up within the bounds, merging
// consecutive deltas. Callers hold lt.mu.
func (lt *wsLiveTurn) bufferLocked(msg interface{}, seq int) {
	switch m := msg.(type) {
	case *protocol.StreamDelta:
		lt.text += len(m.Delta)
		if n := len(lt.frames); n > 0 {
			if last, ok := lt.frames[n-1].msg.(*protocol.StreamDelta); ok {
				last.Delta += m.Delta
				lt.frames[n-1].seq = seq
				lt.trimLocked()
				return
			}
		}
		cp := *m
		lt.frames = append(lt.frames, liveFrame{seq: seq, msg: &cp})
	case *protocol.ToolEvent:
		cp := *m
		lt.frames = append(lt.frames, liveFrame{seq: seq, msg: &cp})
		lt.tools++
	case *protocol.CommandResponse:
		cp := *m
		lt.frames = append(lt.frames, liveFrame{seq: seq, msg: &cp})
	default:
		return // stream_end, errors: the turn is over when they come
	}
	lt.trimLocked()
}

// trimLocked drops the oldest buffered frames past the bounds; the catch-up
// then says truncated. Callers hold lt.mu.
func (lt *wsLiveTurn) trimLocked() {
	for len(lt.frames) > 0 && (lt.text > liveMaxText || lt.tools > liveMaxTools) {
		f := lt.frames[0]
		switch m := f.msg.(type) {
		case *protocol.StreamDelta:
			if over := lt.text - liveMaxText; over > 0 && over < len(m.Delta) && lt.tools <= liveMaxTools {
				// Cut the oldest text only as far as needed, on a rune start.
				cut := over
				for cut < len(m.Delta) && m.Delta[cut]&0xC0 == 0x80 {
					cut++
				}
				m.Delta = m.Delta[cut:]
				lt.text -= cut
				lt.truncated = true
				continue
			}
			lt.text -= len(m.Delta)
		case *protocol.ToolEvent:
			lt.tools--
		}
		lt.frames = lt.frames[1:]
		lt.truncated = true
	}
}

// end stops delivery and frees the buffer.
func (lt *wsLiveTurn) end() {
	lt.mu.Lock()
	lt.ended = true
	lt.frames, lt.seen, lt.start = nil, nil, nil
	lt.mu.Unlock()
	lt.g.liveTurns().drop(lt)
}

// st stamps a frame for one recipient; a mirror's stream_start also
// carries the user message.
func (lt *wsLiveTurn) st(msg interface{}, seq int, mirror, catchup bool) interface{} {
	out := stamp(msg, seq, mirror, lt.by, catchup)
	switch m := out.(type) {
	case *protocol.StreamStart:
		if mirror {
			m.UserMessage = lt.userMsg
		}
	case *protocol.ErrorResponse:
		m.RequestID = lt.requestID // the turn's error, on live connections
	}
	return out
}

// liveJoin catches c up on the running turn of a session it just opened.
func (g *Gateway) liveJoin(c *Client, key string) {
	if c == nil || !c.LiveCapable() {
		return
	}
	if lt := g.liveTurns().get(key); lt != nil {
		lt.join(c)
	}
}

// stamp returns a copy of a turn frame with the live fields set (seq, and
// for mirrors mirror and by); frames of other types are returned as they
// are.
func stamp(msg interface{}, seq int, mirror bool, by string, catchup bool) interface{} {
	if !mirror {
		by = ""
	}
	switch m := msg.(type) {
	case *protocol.StreamStart:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		cp.UserMessage = nil
		return &cp
	case *protocol.StreamDelta:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		return &cp
	case *protocol.ToolEvent:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		return &cp
	case *protocol.StreamEnd:
		cp := *m
		cp.Seq, cp.Mirror, cp.By = seq, mirror, by
		if m.Cancelled {
			cp.By = m.By // who stopped it, for every live connection
		}
		return &cp
	case *protocol.CommandResponse:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		return &cp
	case *protocol.ErrorResponse:
		cp := *m
		cp.Seq, cp.Mirror, cp.By = seq, mirror, by
		return &cp
	}
	return msg
}

// turnHeirs are the live connections that have the session open and
// belong to the owner or to the user who started the turn: they take a
// turn's frames once its connection has gone.
func (g *Gateway) turnHeirs(starter *Client, key string) []*Client {
	if g.ws == nil || starter == nil || key == "" {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c == starter || c.Gone() || !c.Watches(key) {
			continue
		}
		if c.Owner || wsIdentity(c) == wsIdentity(starter) {
			out = append(out, c)
		}
	}
	return out
}

// liveMessage renders a stored user message for a mirror frame.
func liveMessage(id, role, content string, media []string, at time.Time) *protocol.ThreadMessage {
	if id == "" {
		return nil
	}
	m := &protocol.ThreadMessage{ID: id, Role: role, Content: content, Timestamp: at.UTC().Format(time.RFC3339Nano)}
	for _, mid := range media {
		m.Media = append(m.Media, protocol.ThreadMedia{ID: mid})
	}
	return m
}
