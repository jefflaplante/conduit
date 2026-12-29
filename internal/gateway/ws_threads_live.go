package gateway

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"conduit/internal/monitoring"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// Thread sync Phase 3 (threads.live.v1; docs/rich-client.md "Live mirror,
// steering, interrupt"): a turn started by one connection is mirrored to
// the principal's other live connections that have the session open, with
// a per-turn sequence number and a bounded catch-up for a connection that
// opens the session mid-turn. Nothing here reaches a connection that did
// not negotiate threads.live.v1, nor another principal's connection.
//
// Locking: lt.mu guards the turn's state. Frames are decided under it and
// queued in order; the goroutine that finds no one sending sends the queue
// with lt.mu released (sendToClient never blocks, but nothing that closes
// a slow connection runs under the turn's lock), and every caller returns
// only once its own frames are out. Lock order: lt.mu, then ClientMu and a
// Client's mu (recipient lists), then approvalAudience.mu.

// liveSendObserver, when set (tests), is called before each frame a live
// turn sends.
var liveSendObserver func(lt *wsLiveTurn, c *Client)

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

// liveRegistry holds the latest WebSocket turn of each session. A turn
// stays registered after its stream_end until the runner has released the
// session (settle), so a session_info in that window says not running.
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

// settle forgets the session's turn once it has ended (the runner's
// busyChanged: the turn lock is released).
func (r *liveRegistry) settle(key string) {
	r.mu.Lock()
	if lt := r.turns[key]; lt != nil && lt.isEnded() {
		delete(r.turns, key)
	}
	r.mu.Unlock()
}

// liveTurnEnding reports whether the session's WebSocket turn has sent its
// stream_end but the runner has not yet released the session.
func (g *Gateway) liveTurnEnding(key string) bool {
	lt := g.liveTurns().get(key)
	return lt != nil && lt.isEnded()
}

// liveOut is one queued send. Frames that are the same for several
// connections (a turn's mirror frames) share one liveEnc, so they are
// encoded once however many connections get them.
type liveOut struct {
	c   *Client
	msg interface{}
	enc *liveEnc
}

// liveEnc is a frame encoded at most once, by whichever send comes first.
// Only the flusher (one goroutine at a time, unlockAndFlush) touches it.
type liveEnc struct {
	done bool
	data []byte
	err  error
}

// wsLiveTurn is one running turn's delivery state.
type wsLiveTurn struct {
	g         *Gateway
	key       string
	principal principal.Principal
	starter   *Client
	requestID string
	by        string // the starter's client name
	turnID    string // the runner's turn id (who stopped it)
	userMsg   *protocol.ThreadMessage

	mu        sync.Mutex
	sent      *sync.Cond // signalled as queued frames go out
	seq       int
	start     *protocol.StreamStart // as sent to the starter, without live fields
	startSeq  int
	frames    []liveFrame // catch-up buffer (ws_threads_live_buffer.go)
	bytes     int         // encoded size of frames
	peakBytes int         // the largest bytes has been (reported when the turn ends)
	thinking  *liveFrame  // latest "thinking" tick, kept out of frames
	truncated bool
	seen      map[*Client]bool // mirrors sent the turn so far
	resolving map[string]*protocol.ApprovalResolved
	wait      *protocol.TurnWait // what the turn waits for now (turn_wait.go)
	ended     bool               // stream_end delivered (or the sink finished)

	// A member's turn: the registry's answer for the member (preCheck),
	// and the mirror connections to close once it refused them.
	memberAt      time.Time
	memberRefused bool
	toClose       []*Client
	closed        map[*Client]bool

	outq     []liveOut
	queuedN  int
	sentN    int
	flushing bool
}

func newLiveTurn(g *Gateway, starter *Client, key, requestID, turnID string, userMsg *protocol.ThreadMessage) *wsLiveTurn {
	lt := &wsLiveTurn{g: g, key: key, principal: starter.TurnPrincipal(), starter: starter,
		requestID: requestID, by: starter.ClientName(), turnID: turnID, userMsg: userMsg}
	lt.sent = sync.NewCond(&lt.mu)
	return lt
}

func (lt *wsLiveTurn) isEnded() bool {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return lt.ended
}

// enqueueLocked queues msg for c. Callers hold lt.mu and finish with
// unlockAndFlush.
func (lt *wsLiveTurn) enqueueLocked(c *Client, msg interface{}) {
	lt.outq = append(lt.outq, liveOut{c: c, msg: msg})
	lt.queuedN++
}

// unlockAndFlush releases lt.mu after the caller's frames went out: the
// first caller to find no one sending sends the whole queue with lt.mu
// released, in order; the others wait for it.
func (lt *wsLiveTurn) unlockAndFlush() {
	closing := lt.toClose
	lt.toClose = nil
	if len(closing) > 0 {
		defer lt.closeRefused(closing)
	}
	mine := lt.queuedN
	for lt.flushing && lt.sentN < mine {
		lt.sent.Wait()
	}
	if lt.sentN >= mine {
		lt.mu.Unlock()
		return
	}
	lt.flushing = true
	for len(lt.outq) > 0 {
		batch := lt.outq
		lt.outq = nil
		lt.mu.Unlock()
		for _, o := range batch {
			if liveSendObserver != nil {
				liveSendObserver(lt, o.c)
			}
			if o.enc == nil {
				lt.g.sendToClient(o.c, o.msg)
				continue
			}
			if !o.enc.done {
				o.enc.data, o.enc.err = json.Marshal(o.msg)
				o.enc.done = true
				if o.enc.err != nil {
					log.Printf("Failed to marshal live frame: %v", o.enc.err)
				}
			}
			if o.enc.err == nil {
				_, delta := o.msg.(*protocol.StreamDelta)
				lt.g.sendEncoded(o.c, frameTypeIndex(o.msg), o.enc.data, delta)
			}
		}
		lt.mu.Lock()
		lt.sentN += len(batch)
		lt.sent.Broadcast()
	}
	lt.flushing = false
	lt.mu.Unlock()
}

// liveRecipientsLocked returns the mirror connections of the turn: live
// connections of the same principal that have the session open, other
// than the starter, minus members the registry now refuses. Closed
// connections are dropped from seen. Callers hold lt.mu.
func (lt *wsLiveTurn) liveRecipientsLocked() []*Client {
	g := lt.g
	for c := range lt.seen {
		if c.Gone() {
			delete(lt.seen, c)
		}
	}
	if g.ws == nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c == lt.starter || c.Gone() || !c.LiveCapable() || c.TurnPrincipal() != lt.principal || !c.Watches(lt.key) {
			continue
		}
		out = append(out, c)
	}
	g.ws.ClientMu.RUnlock()
	if lt.principal.IsMember() && lt.memberRefused {
		for _, c := range out {
			if !lt.closed[c] {
				if lt.closed == nil {
					lt.closed = map[*Client]bool{}
				}
				lt.closed[c] = true
				lt.toClose = append(lt.toClose, c)
			}
		}
		return nil
	}
	return out
}

// deliver numbers msg, sends it to the starter (stamped only when the
// starter is live) and to every mirror connection (catching up the ones
// that join now), and buffers it for later joiners. A stream_end ends the
// turn's delivery. It returns false, sending nothing, once the turn ended.
func (lt *wsLiveTurn) deliver(msg interface{}) bool {
	lt.preCheck()
	lt.mu.Lock()
	if lt.ended {
		lt.mu.Unlock()
		return false
	}
	lt.seq++
	seq := lt.seq
	_, isStart := msg.(*protocol.StreamStart)
	if isStart {
		cp := *msg.(*protocol.StreamStart)
		lt.start, lt.startSeq = &cp, seq
	}
	code := promptCode(msg)
	lt.toStarterLocked(msg, seq, code)
	// Every mirror gets the same frame: stamped and encoded once.
	var mirror interface{}
	var enc *liveEnc
	mirrors := lt.liveRecipientsLocked()
	for _, c := range mirrors {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
			if isStart {
				continue // the catch-up was this very frame
			}
		}
		if mirror == nil {
			mirror, enc = lt.st(msg, seq, true, false), &liveEnc{}
		}
		lt.outq = append(lt.outq, liveOut{c: c, msg: mirror, enc: enc})
		lt.queuedN++
		lt.g.approvalAudience().add(code, c)
	}
	perf := monitoring.Perf()
	perf.LiveMirrorRecipients.Observe(int64(len(mirrors)))
	perf.LiveMirrorFrames.Add(int64(len(mirrors)))
	_, isEnd := msg.(*protocol.StreamEnd)
	if isEnd {
		lt.endLocked()
	} else if !isStart {
		lt.bufferLocked(msg, seq)
	}
	lt.unlockAndFlush()
	if isEnd {
		lt.g.threadBusyChanged(lt.key) // thread.busy agrees with session_info
	}
	return true
}

// toStarterLocked queues msg for the connection that started the turn,
// or, when it has gone, for its heirs that are not live mirrors (live ones
// get mirror frames). An approval prompt goes only to heirs that may
// answer it (approvalHeir). Callers hold lt.mu.
func (lt *wsLiveTurn) toStarterLocked(msg interface{}, seq int, code string) {
	s := lt.starter
	if s != nil && !s.Gone() {
		if s.LiveCapable() {
			lt.enqueueLocked(s, lt.st(msg, seq, false, false))
		} else {
			lt.enqueueLocked(s, plain(msg))
		}
		lt.g.approvalAudience().add(code, s)
		return
	}
	for _, c := range lt.g.turnHeirs(s, lt.key) {
		if c.LiveCapable() && c.TurnPrincipal() == lt.principal {
			continue
		}
		if code != "" && !approvalHeir(c, lt.principal) {
			continue
		}
		lt.enqueueLocked(c, plain(msg))
		lt.g.approvalAudience().add(code, c)
	}
}

// plain is a frame as a connection that is not live receives it: without
// the approval code a live prompt carries.
func plain(msg interface{}) interface{} {
	if cr, ok := msg.(*protocol.CommandResponse); ok && cr.ApprovalCode != "" {
		cp := *cr
		cp.ApprovalCode = ""
		cp.ApprovalExpiresAt = ""
		return &cp
	}
	return msg
}

// promptCode is the approval code of an approval prompt frame, else "".
func promptCode(msg interface{}) string {
	if cr, ok := msg.(*protocol.CommandResponse); ok && cr.Command == "approval" {
		return cr.ApprovalCode
	}
	return ""
}

// cancelled ends a stopped turn for its live connections: stream_end with
// cancelled and who stopped it (recorded against this turn's id by
// StopTreeAs). Connections that are not live get nothing, as before.
func (lt *wsLiveTurn) cancelled() {
	by := lt.g.turns().stopperOf(lt.turnID)
	now := time.Now()
	end := &protocol.StreamEnd{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamEnd, ID: fmt.Sprintf("se_%d", now.UnixNano()), Timestamp: now},
		SessionKey:  lt.key,
		RequestID:   lt.requestID,
		Cancelled:   true,
		By:          by,
	}
	stampFrameTime(end)
	lt.preCheck()
	lt.mu.Lock()
	if lt.ended {
		lt.mu.Unlock()
		return
	}
	lt.seq++
	seq := lt.seq
	if s := lt.starter; s != nil && !s.Gone() && s.LiveCapable() {
		lt.enqueueLocked(s, lt.st(end, seq, false, false))
	}
	for _, c := range lt.liveRecipientsLocked() {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
		}
		lt.enqueueLocked(c, lt.st(end, seq, true, false))
	}
	lt.endLocked()
	lt.unlockAndFlush()
	lt.g.threadBusyChanged(lt.key)
}

// deliverError sends the turn's error: unchanged to a starting connection
// that is not live (and to no heir, as before), numbered with the turn's
// request id to the live ones.
func (lt *wsLiveTurn) deliverError(e *protocol.ErrorResponse) {
	lt.preCheck()
	lt.mu.Lock()
	if lt.ended {
		lt.mu.Unlock()
		return
	}
	lt.seq++
	seq := lt.seq
	if s := lt.starter; s != nil && !s.Gone() {
		if s.LiveCapable() {
			lt.enqueueLocked(s, lt.st(e, seq, false, false))
		} else {
			lt.enqueueLocked(s, e)
		}
	}
	for _, c := range lt.liveRecipientsLocked() {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
		}
		lt.enqueueLocked(c, lt.st(e, seq, true, false))
	}
	lt.unlockAndFlush()
}

// join catches a connection up on the turn now (it opened the session).
func (lt *wsLiveTurn) join(c *Client) {
	lt.preCheck()
	lt.mu.Lock()
	if lt.ended || lt.start == nil || c == lt.starter || lt.seen[c] || c.Gone() || !c.LiveCapable() ||
		c.TurnPrincipal() != lt.principal || !c.Watches(lt.key) || (lt.principal.IsMember() && lt.memberRefused) {
		lt.mu.Unlock()
		return
	}
	lt.catchUpLocked(c)
	lt.unlockAndFlush()
}

// end stops delivery and frees the buffer (the sink finished).
func (lt *wsLiveTurn) end() {
	lt.mu.Lock()
	lt.endLocked()
	lt.mu.Unlock()
}

// endLocked marks the turn ended and frees what a joiner would need.
// Callers hold lt.mu.
func (lt *wsLiveTurn) endLocked() {
	if !lt.ended && lt.peakBytes > 0 {
		monitoring.Perf().LiveCatchupBufferBytes.Observe(int64(lt.peakBytes))
	}
	lt.ended = true
	lt.frames, lt.thinking, lt.start, lt.bytes = nil, nil, nil, 0
	lt.seen, lt.resolving, lt.wait = nil, nil, nil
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
		lt.join(c) // its catch-up holds the running turn's prompts
	}
	g.rejoinPrompts(c, key) // and these, those of turns already ended
}

// turnHeirs are the connections that have the session open and belong to
// the owner or to the user who started the turn: they take a turn's
// frames once its connection has gone.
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

// approvalHeir reports whether c may be shown (and answer) an approval of
// principal p: an owner-role connection for the owner's tickets, the
// member's own connections for a member's. Never an automation token,
// whatever client name it shares with the starter.
func approvalHeir(c *Client, p principal.Principal) bool {
	if c.TurnPrincipal() != p {
		return false
	}
	return c.Owner || p.IsMember()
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
