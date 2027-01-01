package gateway

import (
	"context"
	"time"

	"conduit/internal/approval"
	"conduit/internal/monitoring"
	"conduit/internal/sessions"
)

// turns returns the gateway's shared TurnRunner (conduit-31jg.35), built on
// first use so struct-literal gateways in tests get one too. Its running-turn
// registry is g.ws.ActiveRequests, which /stop and the shutdown drain read.
func (g *Gateway) turns() *TurnRunner {
	g.turnRunnerOnce.Do(func() {
		var compactor turnCompactor
		if g.compactionEngine != nil {
			compactor = g.compactionEngine
		}
		g.turnRunner = NewTurnRunner(g.sessions, g.ai, compactor, gatewayTurnHooks{g},
			activeTurnRegistry{
				mu:  &g.ws.ActiveRequestsMu,
				get: func() map[string]context.CancelFunc { return g.ws.ActiveRequests },
			},
			func() monitoring.MetricsCollectorInterface {
				if g.monitoring == nil {
					return nil
				}
				return g.monitoring.MetricsCollector
			},
			g.logger)
		g.turnRunner.draining = g.isDraining
		g.turnRunner.topicPrompt = g.topicPromptFor // conduit-43vk
		g.turnRunner.displayPrompt = g.displayPromptFor
		g.turnRunner.memberDisplayPrompt = g.memberDisplayPromptFor
		g.turnRunner.topicProfile = g.topicProfileSession // conduit-331g
		g.turnRunner.members = gatewayTurnMembers{g}      // multi-user phase 1
		g.turnRunner.memberCompact = g.summariseMemberSession
		g.turnRunner.busyChanged = g.turnBusyChanged   // thread sync: busy in the list; live turn settled
		g.turnRunner.threadGate = g.threadTurnGate     // thread sync: never write to an archived thread
		g.turnRunner.steerStored = g.liveSteerStored   // thread sync Phase 3: folded messages to live devices
		g.turnRunner.turnStopped = g.revokeStoppedTurn // thread sync Phase 3: a stopped turn's approvals end with it
		g.turnRunner.runChanged = g.notifyRunChange    // clients see a run move
		g.turnRunner.stopApprovals = g.closeStoppedTurnApprovals
		// conduit-31jg.88: tools cap their timeout to the drain budget.
		g.turnRunner.drainDeadline = func() (time.Time, bool) {
			if g.shutdownMgr == nil {
				return time.Time{}, false
			}
			return g.shutdownMgr.DrainDeadline()
		}
	})
	return g.turnRunner
}

// isDraining reports whether a graceful shutdown drain has begun.
func (g *Gateway) isDraining() bool {
	return g.shutdownMgr != nil && g.shutdownMgr.IsDraining()
}

// gatewayTurnHooks exposes the gateway's SPAR reflection wiring to the runner.
type gatewayTurnHooks struct{ g *Gateway }

func (h gatewayTurnHooks) IsFarewell(text string) bool {
	ok, _ := h.g.shouldTriggerReflection(text)
	return ok
}

func (h gatewayTurnHooks) ReflectionPrompt() string { return h.g.reflectHighConfidencePre() }

func (h gatewayTurnHooks) ReflectionEnabled() bool { return h.g.cognition.ReflectionEnabled() }

func (h gatewayTurnHooks) AfterReflection(ctx context.Context, s *sessions.Session) {
	h.g.reflectHighConfidencePost(ctx, s)
}

func (h gatewayTurnHooks) StateDistillAddendum() string {
	return h.g.sessionStateFarewellAddendum()
}

func (h gatewayTurnHooks) AfterStateDistill(ctx context.Context, sessionKey, reply, model string) {
	h.g.maybeWriteSessionState(ctx, sessionKey, reply, model)
}

// turnBusyChanged is the runner's busyChanged: the thread list's busy
// state, and the session's ended live turn is forgotten once the runner
// released the session (ws_threads_live.go).
func (g *Gateway) turnBusyChanged(key string) {
	g.liveTurns().settle(key)
	g.threadBusyChanged(key)
}

// revokeStoppedTurn denies the pending approvals a stopped turn asked for,
// on whatever channel (thread sync Phase 3, decision M5): the human stopped
// the work they belong to. An approval of a turn that ended normally stays
// answerable.
func (g *Gateway) revokeStoppedTurn(_ string, turnID string) {
	if g.approvals != nil {
		g.approvals.RevokeTurn(turnID, approval.ReasonTurnStopped)
	}
}

// closeStoppedTurnApprovals closes a turn's pending approvals at the
// moment it is stopped, under the runner's lock (approval.Manager.StopTurn
// takes only its own lock); the returned func sends the notices.
func (g *Gateway) closeStoppedTurnApprovals(turnID string) func() {
	_, finish := g.approvals.StopTurn(turnID, approval.ReasonTurnStopped)
	return finish
}
