package gateway

import (
	"context"
	"fmt"
	"sync"
	"time"

	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/policy"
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
//   - the broker is connected, the gateway is not draining, the rate limits
//     allow it and the guard (if set) does not refuse.
//
// A topic that needs approval, or publish_allowed off, leaves the tap an
// ordinary turn, where the model publishes through the tool and approval
// applies. There is no approval prompt outside a session.

const (
	// directPublishTimeout bounds one direct publish (connect wait and
	// broker acknowledgement).
	directPublishTimeout = 3 * time.Second

	// Rate limits on direct publishes: per action id, and for all of them.
	directPerActionBurst = 5
	directPerActionRate  = 1.0
	directGlobalBurst    = 20
	directGlobalRate     = 5.0
	// directMaxActionKeys bounds the per-action buckets; idle ones are
	// dropped (ratelimit.TokenBuckets).
	directMaxActionKeys = 1024

	// directPublishClass is the policy action class of a direct publish.
	directPublishClass = "home.mqtt.publish"
	// directPublishOrigin is the policy origin of a tap.
	directPublishOrigin = "tap"
)

// actionMQTT holds what the direct publish path needs. The zero value is
// usable: no service (every bound tap is refused as unavailable), no
// guard, no audit log, and the limiters are built on first use.
type actionMQTT struct {
	// svc is the same MQTT service the MQTT tool publishes through (one
	// broker connection); nil when MQTT is not configured.
	svc types.MQTTService
	// guard, when set, is asked before every direct publish and may refuse
	// it. It is the seam for a later layer that maps a topic to a device
	// and applies that device's safety tier. Nil allows every topic.
	guard func(topic string) error
	// audit records each direct publish, sent or refused, in the tool
	// policy decision log; nil when the tool policy is off.
	audit *policy.Engine

	limitsOnce sync.Once
	perAction  *ratelimit.TokenBuckets
	global     *ratelimit.TokenBuckets
}

func (a *actionMQTT) limits() (perAction, global *ratelimit.TokenBuckets) {
	a.limitsOnce.Do(func() {
		if a.perAction == nil {
			a.perAction = ratelimit.NewTokenBuckets(directPerActionBurst, directPerActionRate, directMaxActionKeys)
		}
		if a.global == nil {
			a.global = ratelimit.NewTokenBuckets(directGlobalBurst, directGlobalRate, 1)
		}
	})
	return a.perAction, a.global
}

// allow spends a token of the global bucket and of actionID's. The global
// one is asked first so a tap refused there costs the action nothing.
func (a *actionMQTT) allow(actionID string) bool {
	perAction, global := a.limits()
	return global.Allow("") && perAction.Allow(actionID)
}

// tappedBinding returns the MQTT binding of the action the client
// activated, or nil. The action may be on the home screen (for clients
// shown it) and on the session's surface; every place it is on must carry
// the same binding, or the tap cannot be told apart and has none.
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
// way the MQTT tool judges it.
func directPublishExempt(st types.MQTTServiceStatus, topic string) bool {
	if !st.PublishAllowed {
		return false
	}
	if st.ApprovalDisabled {
		return true
	}
	for _, f := range st.ApprovalExemptTopics {
		if config.MQTTTopicMatches(f, topic) {
			return true
		}
	}
	return false
}

// tapEvent is one tap on a bound action, for the error frame, audit and log.
type tapEvent struct {
	client     *Client
	sessionKey string
	msg        *protocol.SurfaceEvent
	binding    *surface.MQTTBinding
}

// tryDirectPublish handles a tap on an action that carries b. It returns
// false when the tap is to be an ordinary turn instead (publishing off or
// the topic needs approval); otherwise the tap is answered here, with a
// surface_ack or an error frame, and no turn is made.
func (g *Gateway) tryDirectPublish(ctx context.Context, ev tapEvent) bool {
	svc := g.actionMQTT.svc
	if svc == nil {
		g.refuseTap(ev, "mqtt_unavailable", "MQTT is not configured on the gateway; nothing was sent", nil)
		return true
	}
	st := svc.Status()
	if !directPublishExempt(st, ev.binding.Topic) {
		return false
	}
	if !st.Connected {
		g.refuseTap(ev, "mqtt_unavailable", "The MQTT broker is not connected; nothing was sent", nil)
		return true
	}
	if guard := g.actionMQTT.guard; guard != nil {
		if err := guard(ev.binding.Topic); err != nil {
			g.refuseTap(ev, "mqtt_refused", "That control is not allowed to publish directly; nothing was sent", err)
			return true
		}
	}
	if !g.actionMQTT.allow(ev.msg.ActionID) {
		g.refuseTap(ev, "rate_limited", "Too many taps; nothing was sent", nil)
		return true
	}
	// The publish waits for the broker: off the read loop, bounded per
	// connection like other control frames. It finishes even if the
	// connection goes away, since the tap was already made.
	pubCtx := context.WithoutCancel(ctx)
	qos := st.QoS
	if qos > 2 {
		qos = 0
	}
	g.runControl("surface_mqtt", ev.client, func() {
		if g.draining() {
			g.recordTap(ev, "draining", nil)
			g.sendDrainingNotice(ev.client)
			return
		}
		c, cancel := context.WithTimeout(pubCtx, directPublishTimeout)
		defer cancel()
		if _, err := svc.Publish(c, ev.binding.Topic, []byte(ev.binding.Payload), qos, false); err != nil {
			g.refuseTap(ev, "mqtt_failed", "The MQTT publish failed; nothing was confirmed", err)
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
	})
	return true
}

// refuseTap answers a refused direct publish with an error frame and
// records it.
func (g *Gateway) refuseTap(ev tapEvent, code, text string, err error) {
	g.recordTap(ev, code, err)
	g.sendErrorToClient(ev.client, ev.sessionKey, code, text)
}

// recordTap writes the structured log line and the policy decision for
// one direct publish. The payload is never logged, only its size: it may
// be a lock code.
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
	actx := approval.WithInteractiveOrigin(context.Background(), approval.Origin{
		Source: directPublishOrigin, UserID: ev.client.UserID, SessionKey: ev.sessionKey,
	})
	purpose := fmt.Sprintf("direct publish %s: action %s, client %s, %d-byte payload",
		result, ev.msg.ActionID, ev.client.ClientName(), len(ev.binding.Payload))
	g.actionMQTT.audit.Observe(actx, "surface_action", purpose,
		[]policy.Action{{Class: directPublishClass, Target: ev.binding.Topic}})
}
