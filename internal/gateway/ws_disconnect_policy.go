package gateway

import (
	"sync"
	"time"
)

// Stop-on-disconnect (opt-in).
//
// A turn runs on the gateway's lifecycle context, so by default it outlives
// the connection that started it: the reply is stored and the client reads
// it when it comes back. A client can ask for the opposite, per session
// (session_switch action "policy"): once no connection has had the session
// open for a grace period, its running turn, queued turns and sub-agents
// are stopped, as /stop would.
//
// The grace period is what makes this safe to turn on: a network change or
// a sleeping laptop reconnects well inside it. It is also why the gateway
// decides and not the client: a crashed client cannot say goodbye.
//
// Policies live in memory. A gateway restart ends every turn anyway, and a
// client states its policy again when it reopens a session.

const (
	defaultDisconnectGrace = 60 * time.Second
	maxDisconnectGrace     = time.Hour
)

// disconnectGraceUnit is one "second" of grace; tests shorten it.
var disconnectGraceUnit = time.Second

type disconnectPolicy struct {
	grace     time.Duration
	timer     *time.Timer
	stoppedAt time.Time // last stop that has not been reported yet
}

type disconnectPolicies struct {
	mu        sync.Mutex
	bySession map[string]*disconnectPolicy
}

// set turns the policy for a session on or off. graceSeconds <= 0 means
// the default; it is capped at an hour.
func (d *disconnectPolicies) set(sessionKey string, on bool, graceSeconds int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p := d.bySession[sessionKey]; p != nil && p.timer != nil {
		p.timer.Stop()
	}
	if !on {
		delete(d.bySession, sessionKey)
		return
	}
	grace := time.Duration(graceSeconds) * time.Second
	if graceSeconds <= 0 {
		grace = defaultDisconnectGrace
	}
	if grace > maxDisconnectGrace {
		grace = maxDisconnectGrace
	}
	if d.bySession == nil {
		d.bySession = map[string]*disconnectPolicy{}
	}
	d.bySession[sessionKey] = &disconnectPolicy{grace: grace}
}

// report returns the session's policy for session_info. A pending
// "stopped at" is returned once.
func (d *disconnectPolicies) report(sessionKey string) (grace time.Duration, on bool, stoppedAt time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.bySession[sessionKey]
	if p == nil {
		return 0, false, time.Time{}
	}
	stoppedAt, p.stoppedAt = p.stoppedAt, time.Time{}
	return p.grace, true, stoppedAt
}

// arm starts (or restarts) the session's grace period and calls fire when
// it runs out. It reports false when the session has no policy.
func (d *disconnectPolicies) arm(sessionKey string, fire func()) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.bySession[sessionKey]
	if p == nil {
		return false
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	wait := time.Duration(int64(p.grace) / int64(time.Second) * int64(disconnectGraceUnit))
	p.timer = time.AfterFunc(wait, fire)
	return true
}

func (d *disconnectPolicies) markStopped(sessionKey string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p := d.bySession[sessionKey]; p != nil {
		p.stoppedAt = at
	}
}

// armDisconnectStops is called when a connection has gone: every session
// it had open that carries the policy starts its grace period.
func (g *Gateway) armDisconnectStops(gone *Client) {
	if g.ws == nil || gone == nil {
		return
	}
	for _, key := range gone.WatchedSessions() {
		key := key
		g.ws.disconnect.arm(key, func() { g.stopIfUnwatched(key) })
	}
}

// stopIfUnwatched stops a session's work if no connection has it open.
func (g *Gateway) stopIfUnwatched(sessionKey string) {
	g.ws.ClientMu.RLock()
	watched := false
	for _, c := range g.ws.Clients {
		if c.Watches(sessionKey) {
			watched = true
			break
		}
	}
	g.ws.ClientMu.RUnlock()
	if watched {
		return
	}
	res := g.turns().StopTree(sessionKey)
	if !res.StoppedRunning && res.DroppedQueued == 0 && res.SubAgents == 0 {
		return // nothing was running: nothing to report
	}
	g.ws.disconnect.markStopped(sessionKey, time.Now())
	g.logger.Info("stopped session work: no client has it open",
		"session_key", sessionKey, "stopped_running", res.StoppedRunning,
		"dropped_queued", res.DroppedQueued, "subagents", res.SubAgents)
}
