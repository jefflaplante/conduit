package surface

import (
	"fmt"
	"strings"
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

// Bounds on an action's MQTT binding.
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
		return verr(path+".payload", `is required ("" for an empty message)`)
	}
	payload, ok := rawPayload.(string)
	if !ok {
		return verr(path+".payload", "must be a string (encode JSON as a string)")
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
	case strings.ContainsRune(topic, 0):
		return "must not contain a NUL character"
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
	if validMQTTTopic(topic) != "" {
		return nil
	}
	return &MQTTBinding{Topic: topic, Payload: payload}
}

// actionRef is what the store knows about one action id on screen.
type actionRef struct {
	mqtt *MQTTBinding
	// mixed: the id is on several nodes that do not carry the same
	// binding. A tap on it cannot be told apart, so it has none.
	mixed bool
}

func sameBinding(a, b *MQTTBinding) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// addActionRef records one action node with id and binding b.
func addActionRef(into map[string]actionRef, id string, b *MQTTBinding) {
	prev, seen := into[id]
	if !seen {
		into[id] = actionRef{mqtt: b}
		return
	}
	if !prev.mixed && !sameBinding(prev.mqtt, b) {
		into[id] = actionRef{mixed: true}
	}
}

// binding returns a copy of the ref's binding, or nil when it has none or
// is mixed.
func (r actionRef) binding() *MQTTBinding {
	if r.mixed || r.mqtt == nil {
		return nil
	}
	b := *r.mqtt
	return &b
}

// ActionMQTT reports whether actionID is on the session's surface and, if
// every node with that id carries the same MQTT binding, returns a copy of
// it. Nil means a tap on it is an ordinary turn.
func (s *Store) ActionMQTT(sessionKey, actionID string) (*MQTTBinding, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return nil, false
	}
	ref, ok := st.actions[actionID]
	if !ok {
		return nil, false
	}
	return ref.binding(), true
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
