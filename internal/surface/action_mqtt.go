package surface

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// An action node may carry a fixed MQTT publish:
//
//	{"type": "action", "action_id": "lamp", "label": "Lamp",
//	 "mqtt": {"topic": "home/office/lamp/set", "payload": "TOGGLE"}}
//
// The gateway publishes it directly when the user activates the node,
// without an agent turn, but only when the owner's MQTT config exempts the
// topic from approval (gateway/rich_client_action_mqtt.go); otherwise the
// tap is an ordinary turn. The binding is checked here, when the scene is
// put or patched, so a bad one is a scene error and never a runtime
// surprise. It has no QoS or retain flag: QoS comes from config and a
// direct publish is never retained.

// Bounds on an action's MQTT binding. A payload has at least one byte, as
// for the MQTT tool.
const (
	MaxMQTTTopicBytes   = 256
	MaxMQTTPayloadBytes = 4096
)

// MQTTBinding is the fixed publish an action node carries.
type MQTTBinding struct {
	Topic   string `json:"topic"`
	Payload string `json:"payload"`
}

// validateActionMQTT checks an action node's "mqtt" property. path names
// the property in the error ("root.children[2].mqtt").
func validateActionMQTT(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"topic": ..., "payload": ...}`)
	}
	for k := range obj {
		if k != "topic" && k != "payload" {
			return verr(path+"."+k, "unknown field (allowed: payload, topic; QoS comes from config and a direct publish is never retained)")
		}
	}
	rawTopic, present := obj["topic"]
	if !present {
		return verr(path+".topic", "is required")
	}
	topic, ok := rawTopic.(string)
	if !ok {
		return verr(path+".topic", "must be a string")
	}
	if err := validMQTTTopic(topic); err != "" {
		return verr(path+".topic", "%s", err)
	}
	rawPayload, present := obj["payload"]
	if !present {
		return verr(path+".payload", "is required")
	}
	payload, ok := rawPayload.(string)
	if !ok {
		return verr(path+".payload", "must be a string (encode JSON as a string)")
	}
	if payload == "" {
		return verr(path+".payload", "must not be empty")
	}
	if !utf8.ValidString(payload) {
		return verr(path+".payload", "must be valid UTF-8")
	}
	if len(payload) > MaxMQTTPayloadBytes {
		return verr(path+".payload", "is %d bytes, limit is %d", len(payload), MaxMQTTPayloadBytes)
	}
	return nil
}

// validMQTTTopic returns why topic cannot be published to, or "". A
// publish names one exact topic: wildcards belong to subscriptions, and a
// leading $ is the broker's own namespace ($SYS).
func validMQTTTopic(topic string) string {
	switch {
	case topic == "":
		return "must not be empty"
	case len(topic) > MaxMQTTTopicBytes:
		return fmt.Sprintf("is %d bytes, limit is %d", len(topic), MaxMQTTTopicBytes)
	case !utf8.ValidString(topic):
		return "must be valid UTF-8"
	case strings.ContainsAny(topic, "+#"):
		return "must be one exact topic: the wildcards + and # are not allowed"
	case strings.HasPrefix(topic, "$"):
		return "must not start with $ (reserved for the broker)"
	case strings.TrimSpace(topic) != topic:
		return "must not start or end with white space"
	case strings.IndexFunc(topic, unicode.IsControl) >= 0:
		return "must not contain control characters (NUL included)"
	}
	return ""
}

// actionMQTTOf returns the binding of a validated action node, or nil.
func actionMQTTOf(n Node) *MQTTBinding {
	obj, ok := n["mqtt"].(map[string]interface{})
	if !ok {
		return nil
	}
	topic, _ := obj["topic"].(string)
	payload, _ := obj["payload"].(string)
	if validMQTTTopic(topic) != "" || payload == "" {
		return nil
	}
	return &MQTTBinding{Topic: topic, Payload: payload}
}

// actionBinding collects what the visible nodes with one action id say.
type actionBinding struct {
	seen  bool
	mqtt  *MQTTBinding
	mixed bool // nodes with the id disagree about the binding
}

func (a *actionBinding) add(b *MQTTBinding) {
	switch {
	case !a.seen:
		a.seen, a.mqtt = true, b
	case a.mixed:
	case (a.mqtt == nil) != (b == nil) || (a.mqtt != nil && *a.mqtt != *b):
		a.mixed, a.mqtt = true, nil
	}
}

func (a *actionBinding) walk(n Node, actionID string) {
	if n == nil {
		return
	}
	if t, _ := n["type"].(string); t == "action" {
		if id, _ := n["action_id"].(string); id == actionID {
			a.add(actionMQTTOf(n))
		}
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			a.walk(child, actionID)
		}
	}
}

// ActionMQTT looks actionID up among the nodes the user can see on the
// session's surface: the canvas and the widgets that are neither hidden
// nor dismissed. visible reports whether it is there at all; the binding
// is a copy, and nil when the action has none or when nodes sharing the id
// disagree (a tap on it cannot be told apart, so it is a turn).
//
// HasAction, which decides whether a tap is accepted at all, still counts
// hidden and dismissed widgets; only the direct publish ignores them.
func (s *Store) ActionMQTT(sessionKey, actionID string) (b *MQTTBinding, visible bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return nil, false
	}
	if _, ok := st.actions[actionID]; !ok {
		return nil, false
	}
	var acc actionBinding
	if st.canvas != nil {
		acc.walk(st.canvas.Root, actionID)
	}
	for _, w := range st.widgets {
		if !w.Hidden && !w.Dismissed {
			acc.walk(w.Root, actionID)
		}
	}
	if !acc.seen {
		return nil, false
	}
	if acc.mixed || acc.mqtt == nil {
		return nil, true
	}
	cp := *acc.mqtt
	return &cp, true
}

// HomeActionMQTT is ActionMQTT for the home screen.
func (h *Hub) HomeActionMQTT(actionID string) (*MQTTBinding, bool) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return nil, false
	}
	return h.home.store.ActionMQTT(homeKey, actionID)
}
