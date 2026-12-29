package gateway

// The shared focus timer (`focus.v1`, docs/rich-client.md "Focus timer"):
// one timer per person in gateway.db (internal/focus), the same on every
// app of theirs. A change goes to the other connections at once, and to an
// iPhone that is asleep through its Live Activity (internal/push/focus.go).
//
// The owner and household members, each their own; never an automation
// token or a guest.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"conduit/internal/focus"
	"conduit/internal/protocol"
	"conduit/internal/push"
	"conduit/internal/push/apns"
	"conduit/internal/ratelimit"
)

const (
	// focusUnansweredAfter: how long time-up may go unanswered on the
	// device that rang before the person's iPhones say it.
	focusUnansweredAfter = 20 * time.Second
	// focusUnansweredLate: found later than this (the gateway was down), it
	// is not said any more.
	focusUnansweredLate = 2 * time.Minute
	// focusPushDelay gathers changes made in one breath (+5, +5) into one
	// push.
	focusPushDelay = 400 * time.Millisecond
)

// focusService keeps the store and what waits for a moment to come.
type focusService struct {
	store *focus.Store
	rate  *ratelimit.TokenBuckets
	now   func() time.Time

	mu      sync.Mutex
	closed  bool
	waiting map[string]*focusWait // by principal
}

// focusWait is what is due for one person: a push of the changes since
// before, and the reminder that time is up.
type focusWait struct {
	before  *focus.Row
	pushing *time.Timer
	ending  *time.Timer
}

// initFocus opens the store and waits again for the ends a restart
// interrupted.
func (g *Gateway) initFocus() {
	db := g.gatewayDB()
	if db == nil {
		return
	}
	g.focus = &focusService{
		store: focus.NewStore(db, nil), now: time.Now, waiting: map[string]*focusWait{},
		// Taps on a button, not a stream.
		rate: ratelimit.NewTokenBuckets(30, 2, 1024),
	}
	rows, err := g.focus.store.All(context.Background())
	if err != nil {
		g.logger.Warn("focus: timers not read", "error", err)
		return
	}
	for _, r := range rows {
		g.focusAwaitEnd(r)
	}
}

// stopFocus drops what waits. An end is waited for again after a restart.
func (g *Gateway) stopFocus() {
	f := g.focus
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for _, w := range f.waiting {
		for _, t := range []*time.Timer{w.pushing, w.ending} {
			if t != nil {
				t.Stop()
			}
		}
	}
}

// focusOffered: gateway_info.supports lists focus.v1 for this client.
func (g *Gateway) focusOffered(client *Client) bool {
	return g.focus != nil && (client.Owner || client.TurnPrincipal().IsMember()) && g.ownDevices(client.TurnPrincipal())
}

// FocusCapable reports whether the client declared focus.v1 and may use it.
func (c *Client) FocusCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.focus
}

func (g *Gateway) helloFocus(client *Client, declared bool) {
	on := declared && g.focusOffered(client)
	client.mu.Lock()
	client.focus = on
	client.mu.Unlock()
	if on {
		g.sendFocusState(context.Background(), client)
	}
}

func (g *Gateway) focusSnapshot(r focus.Row) protocol.FocusSnapshot {
	s := protocol.FocusSnapshot{Rev: r.Rev, By: r.By, ActedAt: r.ActedAt, OpID: r.OpID, Now: g.focus.now().UnixMilli()}
	if r.Rev > 0 {
		state := r.State
		s.State = &state
	}
	return s
}

func (g *Gateway) sendFocusState(ctx context.Context, client *Client) {
	row, err := g.focus.store.Get(ctx, client.TurnPrincipal().ID)
	if err != nil {
		g.logger.Warn("focus: timer not read", "error", err)
		return
	}
	g.sendToClient(client, &protocol.FocusState{BaseMessage: pushFrameBase(protocol.TypeFocusState), FocusSnapshot: g.focusSnapshot(row)})
}

func (g *Gateway) sendFocusResult(client *Client, requestID, code, message string, row focus.Row) {
	res := &protocol.FocusResult{BaseMessage: pushFrameBase(protocol.TypeFocusResult), RequestID: requestID,
		OK: code == "", Code: code, Message: message}
	if g.focus != nil {
		res.FocusSnapshot = g.focusSnapshot(row)
	}
	g.sendToClient(client, res)
}

// focusGate answers a frame from a connection that may not use the timer.
func (g *Gateway) focusGate(client *Client, requestID string) bool {
	if client.FocusCapable() {
		return true
	}
	if requestID != "" {
		code := "not_allowed"
		if g.focus == nil {
			code = "unavailable"
		}
		g.sendFocusResult(client, requestID, code, "the focus timer is not available on this connection", focus.Row{})
	}
	return false
}

func (c *Client) setFocusDevice(id string) {
	c.mu.Lock()
	c.focusDevice = id
	c.mu.Unlock()
}

func (g *Gateway) handleFocusGet(ctx context.Context, client *Client, msg *protocol.FocusGet) {
	if !g.focusGate(client, "") || !g.focus.rate.Allow(client.ID) {
		return
	}
	if validInstallID(msg.DeviceID) {
		client.setFocusDevice(msg.DeviceID)
	}
	g.sendFocusState(ctx, client)
}

func (g *Gateway) handleFocusUpdate(ctx context.Context, client *Client, msg *protocol.FocusUpdate) {
	if !g.focusGate(client, msg.RequestID) {
		return
	}
	fail := func(code, text string) { g.sendFocusResult(client, msg.RequestID, code, text, focus.Row{}) }
	if !g.focus.rate.Allow(client.ID) {
		fail("rate_limited", "too many changes; try again in a moment")
		return
	}
	switch {
	case !validInstallID(msg.DeviceID) || !validInstallID(msg.OpID):
		fail("invalid_request", "device_id and op_id must be 8 to 64 letters, digits, - or _")
		return
	case msg.BaseRev < 0 || msg.ActedAt <= 0:
		fail("invalid_request", "base_rev and acted_at must be set")
		return
	}
	if err := msg.State.Validate(g.focus.now()); err != nil {
		fail("invalid_request", err.Error())
		return
	}
	client.setFocusDevice(msg.DeviceID)
	p := client.TurnPrincipal().ID
	before, after, err := g.focus.store.Apply(ctx, p, focus.Update{OpID: msg.OpID, BaseRev: msg.BaseRev, ActedAt: msg.ActedAt,
		DeviceID: msg.DeviceID, CountOnly: msg.CountOnly, State: msg.State})
	switch {
	case errors.Is(err, focus.ErrConflict):
		g.sendFocusResult(client, msg.RequestID, "conflict", "the timer has changed since", after)
		return
	case err != nil:
		g.logger.Warn("focus: change not saved", "error", err)
		fail("unavailable", "the change could not be saved")
		return
	}
	g.sendFocusResult(client, msg.RequestID, "", "", after)
	if after.Rev == before.Rev {
		return
	}
	g.focusFanOut(client, after)
	g.focusAwaitEnd(after)
	if !msg.CountOnly {
		g.focusPush(before, after)
	}
}

// focusFanOut sends the timer to the person's other connections.
func (g *Gateway) focusFanOut(from *Client, row focus.Row) {
	frame := &protocol.FocusState{BaseMessage: pushFrameBase(protocol.TypeFocusState), FocusSnapshot: g.focusSnapshot(row)}
	for _, c := range g.focusClients(row.Principal) {
		if c != from {
			g.sendToClient(c, frame)
		}
	}
}

func (g *Gateway) focusClients(principalID string) []*Client {
	if g.ws == nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if !c.Gone() && c.TurnPrincipal().ID == principalID && c.FocusCapable() {
			out = append(out, c)
		}
	}
	return out
}

// focusInFront: the install's app is connected and in front.
func (g *Gateway) focusInFront(principalID string) func(string) bool {
	return func(deviceID string) bool {
		for _, c := range g.focusClients(principalID) {
			c.mu.Lock()
			front := c.focusDevice == deviceID && c.pushActive
			c.mu.Unlock()
			if front {
				return true
			}
		}
		return false
	}
}

func (f *focusService) wait(principalID string) *focusWait {
	w := f.waiting[principalID]
	if w == nil {
		w = &focusWait{}
		f.waiting[principalID] = w
	}
	return w
}

// focusPush tells the person's other iPhones, once the changes made in one
// breath are over.
func (g *Gateway) focusPush(before, after focus.Row) {
	if g.push == nil {
		return
	}
	f := g.focus
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	w := f.wait(after.Principal)
	if w.pushing != nil && !w.pushing.Stop() {
		w.before = nil // sent already, or about to be
	}
	if w.before == nil {
		w.before = &before
	}
	first := *w.before
	w.pushing = time.AfterFunc(focusPushDelay, func() {
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			return
		}
		if w.before != nil && w.before.Rev == first.Rev {
			w.before = nil
		}
		f.mu.Unlock()
		g.push.FocusChanged(push.FocusChange{Principal: after.Principal, Rev: after.Rev, Before: first.State, After: after.State,
			By: after.By, Rang: first.By, InFront: g.focusInFront(after.Principal)})
	})
}

// focusAwaitEnd waits for a run's end, and a little longer: unanswered
// then, the person's iPhones say that time is up. Any change replaces it.
func (g *Gateway) focusAwaitEnd(row focus.Row) {
	f := g.focus
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.wait(row.Principal)
	if w.ending != nil {
		w.ending.Stop()
		w.ending = nil
	}
	if f.closed || g.push == nil || row.AlertedEnd == row.State.EndsAt ||
		(row.State.State != focus.Running && row.State.State != focus.Done) {
		return
	}
	due := time.UnixMilli(row.State.EndsAt).Add(focusUnansweredAfter)
	left := due.Sub(f.now())
	if left < -focusUnansweredLate {
		return
	}
	w.ending = time.AfterFunc(max(0, left), func() { g.focusUnanswered(row) })
}

func (g *Gateway) focusUnanswered(row focus.Row) {
	// Only while nothing changed, and once also across a restart.
	ok, err := g.focus.store.MarkAlerted(context.Background(), row.Principal, row.Rev, row.State.EndsAt)
	if err != nil {
		g.logger.Warn("focus: reminder not noted", "error", err)
	}
	if ok {
		g.push.FocusUnanswered(row.Principal, row.State, row.By, g.focusInFront(row.Principal))
	}
}

func (g *Gateway) handleFocusActivityToken(ctx context.Context, client *Client, msg *protocol.FocusActivityToken) {
	if !g.focusGate(client, msg.RequestID) {
		return
	}
	answer := func(code, text string) { g.sendFocusResult(client, msg.RequestID, code, text, focus.Row{}) }
	env := apns.Environment(msg.Environment)
	switch {
	case g.push == nil:
		answer("unavailable", "push notifications are off on this gateway")
	case !g.focus.rate.Allow(client.ID):
		answer("rate_limited", "too many requests; try again in a moment")
	case !validInstallID(msg.DeviceID):
		answer("invalid_request", "device_id must be 8 to 64 letters, digits, - or _")
	case msg.Kind != push.TokenStart && msg.Kind != push.TokenUpdate:
		answer("invalid_request", "kind must be start or update")
	case msg.Token != "" && !validActivityToken(msg.Token):
		answer("invalid_request", "token must be the push token in hex")
	case msg.Token != "" && !g.push.HasEnvironment(env):
		answer("unsupported_environment", "this gateway has no APNs key for that environment")
	case msg.Token != "" && !g.config.Push.HasTopic(msg.Topic):
		answer("unsupported_topic", "this gateway does not send to that app")
	default:
		client.setFocusDevice(msg.DeviceID)
		err := g.push.Store().SaveActivityToken(ctx, push.ActivityToken{
			Principal: client.TurnPrincipal().ID, DeviceID: msg.DeviceID, Kind: msg.Kind, AuthTokenID: client.TokenID,
			Topic: msg.Topic, Environment: env, Token: strings.ToLower(msg.Token), ActivityID: cleanPushLabel(msg.ActivityID, 64),
		})
		if err != nil {
			g.logger.Warn("focus: activity token not saved", "error", err)
			answer("unavailable", "the token could not be saved")
			return
		}
		answer("", "")
	}
}

// validActivityToken: ActivityKit tokens are hex too, and longer than a
// device's.
func validActivityToken(s string) bool { return len(s) <= 1024 && validHexToken(s) }
