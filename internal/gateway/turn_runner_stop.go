package gateway

import (
	"fmt"
	"strings"
)

// Stop cancels the running turn for sessionKey and drops every turn queued
// behind it (conduit-31jg.23). Every turn in flight at the moment of the call
// is cancelled — a turn that is mid-hand-off from queued to running is in one
// of the two sets, both under r.mu. Turns that arrive after Stop are not
// affected.
func (r *TurnRunner) Stop(sessionKey string) (stoppedRunning bool, droppedQueued int) {
	r.mu.Lock()
	stoppedRunning, droppedQueued, finish := r.stopLocked(sessionKey)
	r.mu.Unlock()
	finish()
	return stoppedRunning, droppedQueued
}

// stopLocked is Stop for a caller holding r.mu. The running turn is
// recorded as deliberately stopped and its pending approvals are closed
// (stopApprovals) before it is cancelled; finish sends their notices and
// must be called once r.mu is released.
func (r *TurnRunner) stopLocked(sessionKey string) (stoppedRunning bool, droppedQueued int, finish func()) {
	finish = func() {}
	// Nothing more is folded into the turn being stopped: a message sent
	// with or right after the stop (an interrupt) runs as its own turn.
	// Offers still pending belong to queued turns, which are dropped
	// below: none is folded into the cancelled turn either.
	if box := r.steer[sessionKey]; box != nil {
		box.closed = true
		box.pending = nil
	}
	for _, q := range r.queued[sessionKey] {
		q.cancel()
	}
	droppedQueued = len(r.queued[sessionKey])
	delete(r.queued, sessionKey)

	r.active.mu.RLock()
	cancel, ok := r.active.get()[sessionKey]
	r.active.mu.RUnlock()
	if ok && cancel != nil {
		if id := r.running[sessionKey]; id != "" {
			r.stopCause[id] = true
			if r.stopApprovals != nil {
				finish = r.stopApprovals(id)
			}
		}
		cancel()
		stoppedRunning = true
	}
	return stoppedRunning, droppedQueued, finish
}

// StopForDrain records the session's running turn as stopped by the
// shutdown drain and closes its approvals, before the drain cancels it
// through the running-turn registry. Callers must not hold the registry's
// lock (r.mu is taken before it).
func (r *TurnRunner) StopForDrain(sessionKey string) {
	r.mu.Lock()
	finish := func() {}
	if id := r.running[sessionKey]; id != "" {
		r.stopCause[id] = true
		if r.stopApprovals != nil {
			finish = r.stopApprovals(id)
		}
	}
	r.mu.Unlock()
	finish()
}

// stopResponse renders StopTree's outcome for the /stop commands,
// including how many sub-agents the cascade stopped (conduit-31jg.84).
func stopResponse(res StopResult) (string, bool) {
	sub := subAgentsLine(res.SubAgents)
	switch {
	case res.StoppedRunning && res.DroppedQueued > 0:
		return fmt.Sprintf("Stopping current operation... (%d queued message(s) dropped)", res.DroppedQueued) + sub, true
	case res.StoppedRunning:
		return "Stopping current operation..." + sub, true
	case res.DroppedQueued > 0:
		return fmt.Sprintf("Dropped %d queued message(s).", res.DroppedQueued) + sub, true
	case res.SubAgents > 0:
		return fmt.Sprintf("Stopped %d sub-agent(s).", res.SubAgents), true
	}
	return "No active operation to stop.", false
}

// StopResult is what /stop did (conduit-31jg.84).
type StopResult struct {
	StoppedRunning bool
	DroppedQueued  int
	// SubAgents is the number of running sub-agents (children,
	// grandchildren, …) canceled by the cascade.
	SubAgents int
}

// StopTree is /stop: Stop(sessionKey) plus a cascade to every running
// sub-agent sessionKey spawned, recursively (conduit-31jg.84). Cascaded
// cancels are quiet: the parent is not woken (the human just said stop).
func (r *TurnRunner) StopTree(sessionKey string) StopResult {
	return r.StopTreeAs(sessionKey, "")
}

// StopTreeAs is StopTree that records stopper as who stopped the
// session's running turn, by that turn's id and under the same lock as
// the cancel, so the stopped turn's sink names it (turn_runner_turnid.go).
func (r *TurnRunner) StopTreeAs(sessionKey, stopper string) StopResult {
	var res StopResult
	r.mu.Lock()
	if id := r.running[sessionKey]; id != "" && stopper != "" {
		r.stoppers[id] = stopper
	}
	var finish func()
	res.StoppedRunning, res.DroppedQueued, finish = r.stopLocked(sessionKey)
	r.mu.Unlock()
	finish() // before the caller answers "stopping"
	keys, cancels := r.subagents.markTree(sessionKey, false, "/stop", true)
	r.cancelTree(keys, cancels)
	res.SubAgents = len(keys)
	return res
}

// subAgentsLine renders a /stop sub-agent count suffix.
func subAgentsLine(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (%d sub-agent(s) stopped)", n)
}

// StopSubAgent is "/stop <target>": it stops one running sub-agent of
// parentKey (and the sub-agents below it), leaving the parent's own turn
// and its other sub-agents alone. target is the sub-agent's session key or
// its label; it must be a descendant of parentKey, so a command in one
// conversation cannot reach another conversation's sub-agents.
//
// The parent is woken with the cancellation, as it is when a tool cancels
// a sub-agent: an agent waiting on the sub-agent has to learn it is gone.
func (r *TurnRunner) StopSubAgent(parentKey, target string) (SubAgentInfo, int, error) {
	if parentKey == "" || target == "" {
		return SubAgentInfo{}, 0, fmt.Errorf("name the sub-agent to stop: /stop <label>")
	}
	info, ok := r.SubAgent(target)
	if ok && !r.subagents.isAncestor(parentKey, info.SessionKey) {
		ok = false // someone else's sub-agent: treated as not found
	}
	if !ok {
		// findByLabel prefers this conversation's children but falls back
		// to any running sub-agent with the label, so check ownership again.
		info, ok = r.subagents.findByLabel(parentKey, target)
		if ok && !r.subagents.isAncestor(parentKey, info.SessionKey) {
			ok = false
		}
	}
	if !ok {
		return SubAgentInfo{}, 0, fmt.Errorf("no sub-agent %q in this conversation", target)
	}
	if info.Status != SubAgentRunning {
		return info, 0, fmt.Errorf("sub-agent %s already %s", subAgentName(info), info.Status)
	}
	n := r.CancelSubAgent(info.SessionKey, "owner (/stop)", false)
	return info, n, nil
}

func subAgentName(info SubAgentInfo) string {
	if info.Label != "" {
		return info.Label
	}
	return info.SessionKey
}

// stopSubAgentResponse runs "/stop <target>" and words the outcome.
func stopSubAgentResponse(r *TurnRunner, parentKey, target string) (string, bool) {
	info, n, err := r.StopSubAgent(parentKey, target)
	if err != nil {
		return err.Error(), false
	}
	if n > 1 {
		return fmt.Sprintf("Stopping sub-agent %s and %d below it...", subAgentName(info), n-1), true
	}
	return fmt.Sprintf("Stopping sub-agent %s...", subAgentName(info)), true
}

// stopTarget returns the argument of "/stop <target>", or "" for a bare
// "/stop".
func stopTarget(text string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "/stop"))
}
