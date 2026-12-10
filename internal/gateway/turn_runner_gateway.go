package gateway

import (
	"context"
	"time"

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
		g.turnRunner.busyChanged = g.threadBusyChanged    // thread sync: busy in the list
		g.turnRunner.threadGate = g.threadTurnGate        // thread sync: never write to an archived thread
		g.turnRunner.steerStored = g.liveSteerStored      // thread sync Phase 3: folded messages to live devices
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
