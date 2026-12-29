package gateway

import (
	"context"
	"fmt"
	"time"

	"conduit/internal/ai"
	"conduit/internal/hoststat"
	"conduit/internal/protocol"
)

// Why a turn is waiting, told to its person (docs/rich-client.md "Waiting
// turns"). The AI layer reports a wait to the turn's teller
// (ai.WaitTeller); a sink that can show it implements waitSink.

// waitSink is the optional part of a TurnSink that shows waits.
type waitSink interface {
	// Waiting is called when the turn has waited for a moment, when that
	// changes, and with the zero status when it is over. It may come
	// before Begin (another conversation of the same person runs first),
	// never after Finish, and one call at a time.
	Waiting(ctx context.Context, st ai.WaitStatus)
}

// turnLane puts on ctx whether the turn's model calls are background work
// and who is told about its waits, replacing what an outer turn had set.
func turnLane(ctx context.Context, background bool, sink TurnSink) context.Context {
	if background {
		return ai.WithWaitTeller(ai.WithBackground(ctx), nil)
	}
	ctx = ai.WithLive(ctx)
	ws, ok := sink.(waitSink)
	if !ok {
		return ai.WithWaitTeller(ctx, nil)
	}
	told := ctx
	return ai.WithWaitTeller(ctx, ai.NewWaitTeller(func(st ai.WaitStatus) { ws.Waiting(told, st) }))
}

// waitNotice is a wait in words for a person at a chat or a terminal.
func waitNotice(st ai.WaitStatus) string {
	text := st.Text()
	if text != "" && st.Long {
		text += ". This is taking a while; /stop cancels it"
	}
	return text
}

// TurnWaitCapable reports whether the connection declared turn.wait.v1.
func (c *Client) TurnWaitCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnWait
}

func (c *Client) setTurnWaitCapable(v bool) {
	c.mu.Lock()
	c.turnWait = v
	c.mu.Unlock()
}

// Waiting shows the wait at the turn: to the connection that started it
// and, once the turn runs, to those that mirror it.
func (s *wsTurnSink) Waiting(_ context.Context, st ai.WaitStatus) {
	now := time.Now()
	msg := &protocol.TurnWait{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeTurnWait, ID: fmt.Sprintf("tw_%d", now.UnixNano()), Timestamp: now},
		SessionKey:  s.sessionKey,
		RequestID:   s.requestID,
		Reason:      st.Reason,
		Ahead:       st.Ahead,
		Long:        st.Long,
		Text:        st.Text(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked() // text written before the wait began
	if s.lt != nil {
		s.lt.waiting(msg)
		return
	}
	if s.client != nil && !s.client.Gone() {
		if s.client.TurnWaitCapable() {
			s.g.sendToClient(s.client, msg)
		}
		return
	}
	for _, c := range s.heirs() {
		if c.TurnWaitCapable() {
			s.g.sendToClient(c, msg)
		}
	}
}

// waiting sends the turn's wait and keeps it for later joiners while it
// lasts. It has no sequence number: only the latest one counts, and a
// connection without turn.wait.v1 must not see a gap.
func (lt *wsLiveTurn) waiting(msg *protocol.TurnWait) {
	lt.preCheck()
	lt.mu.Lock()
	if lt.ended {
		lt.mu.Unlock()
		return
	}
	lt.wait = nil // a connection that joins below gets msg itself
	to := lt.liveRecipientsLocked()
	for _, c := range to {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
		}
	}
	if s := lt.starter; s != nil && !s.Gone() {
		to = append(to, s)
	} else {
		for _, c := range lt.g.turnHeirs(s, lt.key) {
			if !c.LiveCapable() || c.TurnPrincipal() != lt.principal {
				to = append(to, c)
			}
		}
	}
	for _, c := range to {
		if c.TurnWaitCapable() {
			lt.enqueueLocked(c, msg)
		}
	}
	if msg.Reason != "" {
		lt.wait = msg
	}
	lt.unlockAndFlush()
}

// Live waits of modelWaitWarn or more in the last modelWaitRecent put a
// warning on /api/status.
const (
	modelWaitWarn   = 30 * time.Second
	modelWaitRecent = time.Hour
)

// modelQueueCheck is the "model_queue" line of /api/status, present when a
// provider has a limit: whether people have to wait long for the model. It
// counts, and names nobody.
func (g *Gateway) modelQueueCheck() (hoststat.Check, bool) {
	if g.ai == nil {
		return hoststat.Check{}, false
	}
	return judgeModelQueue(g.ai.ProviderSlots())
}

func judgeModelQueue(slots []ai.ProviderSlotStats) (hoststat.Check, bool) {
	var limited, long bool
	var inFlight, waiting, background int64
	for _, s := range slots {
		if s.Limit == 0 {
			continue
		}
		limited = true
		inFlight += s.InFlight
		waiting += s.Waiting
		background += s.WaitingBackground
		long = long || s.LongestWaitMs >= modelWaitWarn.Milliseconds() ||
			(s.LongWaitAgoS > 0 && s.LongWaitAgoS <= int64(modelWaitRecent.Seconds()))
	}
	if !limited {
		return hoststat.Check{}, false
	}
	c := hoststat.Check{Name: "model_queue", State: hoststat.OK,
		Detail: fmt.Sprintf("%d running, %d waiting", inFlight, waiting)}
	if background > 0 {
		c.Detail += fmt.Sprintf(", %d background jobs giving way", background)
	}
	if long {
		c.State = hoststat.Warn
		c.Detail += fmt.Sprintf("; somebody waited %d s or more for the model in the last hour", int(modelWaitWarn.Seconds()))
	}
	return c, true
}
