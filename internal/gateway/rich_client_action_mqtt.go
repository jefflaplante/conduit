package gateway

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"conduit/internal/approval"
	"conduit/internal/policy"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/ratelimit"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Direct MQTT publish for surface action nodes (issue #15). An action node
// may carry a fixed {topic, payload}; a tap on it from an owner connection
// is published straight to the broker, with no agent turn, when all of
// these hold:
//
//   - the MQTT service is configured and publish_allowed is on;
//   - the owner's config exempts the topic from approval (approval off, or
//     an mqtt.approval.exempt filter matches), so the MQTT tool would
//     publish it without asking either;
//   - the tool policy table does not say "ask" for home.mqtt.publish.
//
// Any of these failing leaves the tap an ordinary turn, where the model
// publishes through the tool and approval applies; there is no approval
// prompt outside a session. A tap that passes them is a direct publish and
// is answered here: refused when the policy says deny, the gateway is
// draining, the broker is not connected, the guard refuses or a rate limit
// is reached; otherwise published.

const (
	// directPublishTimeout bounds one direct publish (connect wait and
	// broker acknowledgement).
	directPublishTimeout = 3 * time.Second

	// Rate limits on direct publishes: per topic (one device, however
	// many buttons drive it), and for all topics together.
	directPerTopicBurst = 5
	directPerTopicRate  = 1.0
	directGlobalBurst   = 20
	directGlobalRate    = 5.0
	// directMaxTopicKeys bounds the per-topic buckets; idle ones are
	// dropped (ratelimit.TokenBuckets).
	directMaxTopicKeys = 1024

	// directPublishClass is the policy action class of a direct publish.
	directPublishClass = "home.mqtt.publish"
	// directPublishOrigin is the policy origin of a tap.
	directPublishOrigin = "tap"
)

// actionMQTT holds what the direct publish path needs. The zero value is
// usable: no service (bound taps are turns), no guard, no policy engine,
// and the limiters are built on first use.
type actionMQTT struct {
	// svc is the same MQTT service the MQTT tool publishes through (one
	// broker connection); nil when MQTT is not configured.
	svc types.MQTTService
	// guard, when set, is asked before every direct publish and may refuse
	// it. With home devices and a zigbee2mqtt source it holds the publish
	// to the device's entity tier (homeEntities.mqttGuard). Nil allows
	// every topic.
	// A refusal whose error has an AuditResult() string method is recorded
	// with that result (e.g. guard_unmapped_key); the client is told only
	// to use the device's own control.
	guard func(topic string, payload []byte) error
	// audit is the tool policy engine: its table decides deny/ask/allow
	// for home.mqtt.publish and its decision log records each direct
	// publish. Nil when the tool policy is off (treated as allow).
	audit *policy.Engine

	limitsOnce sync.Once
	perTopic   *ratelimit.TokenBuckets
	global     *ratelimit.TokenBuckets
}

func (a *actionMQTT) limits() (perTopic, global *ratelimit.TokenBuckets) {
	a.limitsOnce.Do(func() {
		if a.perTopic == nil {
			a.perTopic = ratelimit.NewTokenBuckets(directPerTopicBurst, directPerTopicRate, directMaxTopicKeys)
		}
		if a.global == nil {
			a.global = ratelimit.NewTokenBuckets(directGlobalBurst, directGlobalRate, 1)
		}
	})
	return a.perTopic, a.global
}

// allow spends a token of topic's bucket and of the global one, or of
// neither: a topic refused by its own limit never drains the shared
// bucket, and a refusal by the shared bucket is refunded to the topic.
func (a *actionMQTT) allow(topic string) bool {
	perTopic, global := a.limits()
	if !perTopic.Allow(topic) {
		return false
	}
	if !global.Allow("") {
		perTopic.Refund(topic)
		return false
	}
	return true
}

// tapEvent is one tap on a bound action, for the error frame, audit and log.
type tapEvent struct {
	client     *Client
	sessionKey string
	msg        *protocol.SurfaceEvent
	binding    *surface.MQTTBinding
}

// directPlan is a tap on a bound action that passed the eligibility gates.
type directPlan struct {
	ev  tapEvent
	svc types.MQTTService
	st  types.MQTTServiceStatus
	// verdict is the policy table's answer: allow, deny, or ask (the tap
	// becomes a turn, recorded as such).
	verdict policy.Decision
}

// direct reports whether p is a direct publish (not a turn).
func (p *directPlan) direct() bool { return p != nil && p.verdict != policy.Ask }

// planDirectPublish returns the plan for a tap, or nil when it is an
// ordinary turn: not an owner connection, no binding, no MQTT service,
// publishing off or the topic not exempt from approval.
func (g *Gateway) planDirectPublish(client *Client, sessionKey string, msg *protocol.SurfaceEvent) *directPlan {
	if !client.Owner {
		return nil
	}
	b := g.tappedBinding(client, sessionKey, msg.ActionID)
	svc := g.actionMQTT.svc
	if b == nil || svc == nil {
		return nil
	}
	st := svc.Status()
	if !directPublishExempt(st, b.Topic) {
		return nil
	}
	return &directPlan{
		ev:      tapEvent{client: client, sessionKey: sessionKey, msg: msg, binding: b},
		svc:     svc,
		st:      st,
		verdict: g.directPolicy(client, sessionKey, b.Topic),
	}
}

// tappedBinding returns the MQTT binding of the action the client
// activated, or nil. The action may be on the home screen (for clients
// shown it) and on the session's surface; every visible place it is on
// must carry the same binding, or the tap cannot be told apart and has
// none.
func (g *Gateway) tappedBinding(client *Client, sessionKey, actionID string) *surface.MQTTBinding {
	var found []*surface.MQTTBinding
	if client.HomeCapable() {
		if b, on := g.surface.HomeActionMQTT(actionID); on {
			found = append(found, b)
		}
	}
	if b, on := g.surface.Store().ActionMQTT(sessionKey, actionID); on {
		found = append(found, b)
	}
	if len(found) == 0 {
		return nil
	}
	for _, b := range found[1:] {
		if b == nil || found[0] == nil || *b != *found[0] {
			return nil
		}
	}
	return found[0]
}

// directPublishExempt reports whether st lets a direct publish to topic go
// out: publishing allowed and the topic exempt from approval, judged the
// way the MQTT tool judges it. The zero status (settings unknown) is not.
func directPublishExempt(st types.MQTTServiceStatus, topic string) bool {
	return st.PublishAllowed && !st.PublishNeedsApproval(topic)
}

// tapContext marks a tap as an interactive, human action of the client's
// principal for the policy record.
func tapContext(client *Client, sessionKey string) context.Context {
	ctx := approval.WithInteractiveOrigin(context.Background(), approval.Origin{
		Source: directPublishOrigin, UserID: client.UserID, SessionKey: sessionKey,
	})
	return principal.With(ctx, client.TurnPrincipal())
}

// directPolicy is the tool policy table's answer for a direct publish to
// topic. It is enforced here even in shadow mode, since this path has no
// earlier behaviour to keep. No engine (policy off) is allow.
func (g *Gateway) directPolicy(client *Client, sessionKey, topic string) policy.Decision {
	eng := g.actionMQTT.audit
	if eng == nil {
		return policy.Allow
	}
	res := eng.Evaluate(tapContext(client, sessionKey), []policy.Action{{Class: directPublishClass, Target: topic}})
	if len(res) == 0 {
		return policy.Allow
	}
	return res[0].Decision
}

// directQoS is the configured QoS, 0 for anything outside 0-2.
func directQoS(st types.MQTTServiceStatus) byte {
	if st.QoS > 2 {
		return 0
	}
	return st.QoS
}

// runDirectPublish carries out a plan. It returns false when the tap is to
// be a turn after all (the policy says ask); otherwise the tap is answered
// here, with a surface_ack or an error frame, and no turn is made.
func (g *Gateway) runDirectPublish(ctx context.Context, p *directPlan) bool {
	ev := p.ev
	switch {
	case p.verdict == policy.Ask:
		g.recordTap(ev, "turn_policy_ask", nil)
		return false
	case p.verdict == policy.Deny:
		g.refuseTap(ev, "mqtt_refused", "The tool policy does not allow this control to publish; nothing was sent", nil)
		return true
	case !p.st.Connected:
		g.refuseTap(ev, "mqtt_unavailable", "The MQTT broker is not connected; nothing was sent", nil)
		return true
	}
	if guard := g.actionMQTT.guard; guard != nil {
		if err := guard(ev.binding.Topic, []byte(ev.binding.Payload)); err != nil {
			result := "mqtt_refused"
			var why interface{ AuditResult() string }
			if errors.As(err, &why) {
				result = why.AuditResult()
			}
			g.recordTap(ev, result, err)
			g.sendErrorToClient(ev.client, ev.sessionKey, "mqtt_refused",
				"That control is not allowed to publish directly: use the device's own control instead; nothing was sent")
			return true
		}
	}
	if !g.actionMQTT.allow(ev.binding.Topic) {
		g.refuseTap(ev, "rate_limited", "Too many taps on this device; nothing was sent", nil)
		return true
	}
	// The publish waits for the broker: off the read loop, bounded per
	// connection like other control frames. It finishes even if the
	// connection goes away, since the tap was already made.
	pubCtx := context.WithoutCancel(ctx)
	qos := directQoS(p.st)
	g.runControl("surface_mqtt", ev.client, func() { g.sendDirectPublish(pubCtx, ev, p.svc, qos) })
	return true
}

// sendDirectPublish publishes one tap and answers the client.
func (g *Gateway) sendDirectPublish(ctx context.Context, ev tapEvent, svc types.MQTTService, qos byte) {
	// A drain may have begun since the tap was accepted.
	if g.draining() {
		g.recordTap(ev, "draining", nil)
		g.sendDrainingNotice(ev.client)
		return
	}
	c, cancel := context.WithTimeout(ctx, directPublishTimeout)
	defer cancel()
	if _, err := svc.Publish(c, ev.binding.Topic, []byte(ev.binding.Payload), qos, false); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || c.Err() != nil {
			g.refuseTap(ev, "mqtt_failed", "The MQTT publish was not confirmed within 3 seconds. It may still reach the device; do not retry automatically", err)
		} else {
			g.refuseTap(ev, "mqtt_failed", "The MQTT publish failed and was not confirmed; do not retry automatically", err)
		}
		return
	}
	g.recordTap(ev, "published", nil)
	g.sendToClient(ev.client, &protocol.SurfaceAck{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeSurfaceAck,
			ID:        fmt.Sprintf("sa_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: ev.sessionKey,
		RequestID:  ev.msg.RequestID,
		ActionID:   ev.msg.ActionID,
		WidgetID:   ev.msg.WidgetID,
		OK:         true,
	})
}

// refuseTap answers a refused direct publish with an error frame and
// records it.
func (g *Gateway) refuseTap(ev tapEvent, code, text string, err error) {
	g.recordTap(ev, code, err)
	g.sendErrorToClient(ev.client, ev.sessionKey, code, text)
}

// recordTap writes the structured log line and the policy decision record
// for one tap that was eligible for a direct publish. The payload is never
// logged, only its size: it may be a lock code. In the policy record,
// `decision` is the table's answer and the outcome is the leading result=
// of `purpose`, which also carries the topic exactly as published, quoted
// (the record's target is lower-cased by the engine, as for every caller).
func (g *Gateway) recordTap(ev tapEvent, result string, err error) {
	attrs := []any{
		"component", "surface", "action_id", ev.msg.ActionID, "widget_id", ev.msg.WidgetID,
		"client", ev.client.ClientName(), "client_id", ev.client.ID, "session_key", ev.sessionKey,
		"topic", ev.binding.Topic, "payload_bytes", len(ev.binding.Payload), "result", result,
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	if result == "published" {
		g.logger.Info("surface action direct mqtt publish", attrs...)
	} else {
		g.logger.Warn("surface action direct mqtt publish", attrs...)
	}
	if g.actionMQTT.audit == nil {
		return
	}
	// The fields the gateway chooses come first and unquoted; the client
	// name and the topic, which others choose, come last and quoted (%q),
	// so they can neither pose as a gateway field nor push one past the
	// engine's 300-character clip. A clip can only cut the quoted topic's
	// tail, and topic_bytes shows that it was cut.
	purpose := fmt.Sprintf("result=%s action=%s payload_bytes=%d topic_bytes=%d client=%q topic=%q",
		result, ev.msg.ActionID, len(ev.binding.Payload), len(ev.binding.Topic), ev.client.ClientName(), ev.binding.Topic)
	g.actionMQTT.audit.Observe(tapContext(ev.client, ev.sessionKey), "surface_action", purpose,
		[]policy.Action{{Class: directPublishClass, Target: ev.binding.Topic}})
}
