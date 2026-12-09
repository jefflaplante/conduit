package entities

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Raw publishes under the zigbee2mqtt base topic. A caller that publishes
// a fixed topic and payload outside the commander (a phase-0 surface
// action) asks CheckRawPublish first, so the publish cannot do what the
// entity model would not let a tap do without a confirmation.

// Reasons a raw publish is refused (RawPublishError.Reason).
const (
	RawNoDeviceList   = "guard_no_device_list"
	RawBridge         = "guard_bridge"
	RawUnknownDevice  = "guard_unknown_device"
	RawNotSetTopic    = "guard_not_set_topic"
	RawPartial        = "guard_partial_registry"
	RawNonDirect      = "guard_non_direct"
	RawNoCommandable  = "guard_no_commandable"
	RawNotControlled  = "guard_not_controllable"
	RawUnmappedKey    = "guard_unmapped_key"
	RawInvalidPayload = "guard_invalid_payload"
)

// RawPublishError is a refused raw publish. Reason is one of the Raw*
// constants (a fixed word, safe for an audit field); Msg may name an
// entity id or a payload key, clipped.
type RawPublishError struct {
	Reason string
	Msg    string
}

func (e *RawPublishError) Error() string { return e.Reason + ": " + e.Msg }

// AuditResult is the reason, for a caller that records refusals by kind.
func (e *RawPublishError) AuditResult() string { return e.Reason }

func rawErr(reason, format string, args ...any) error {
	return &RawPublishError{Reason: reason, Msg: fmt.Sprintf(format, args...)}
}

// maxRawPayload bounds the payload parsed here (zigbee2mqtt set messages
// are small; a phase-0 action payload is at most 4 KiB anyway).
const maxRawPayload = 4 << 10

// transitionKey is zigbee2mqtt's fade time; it changes nothing by itself.
const transitionKey = "transition"

// CheckRawPublish decides whether a raw publish of payload to topic may go
// out. Topics outside the base topic are allowed (nil): they are not this
// source's. Under the base topic it allows only <base>/<device>/set (a
// JSON object) or <base>/<device>/set/<property> (the bare value), when:
//
//   - a device list has arrived, the device is in it and every entity
//     derived from it is in the registry;
//   - no entity of the device, read-only or not, has a tier other than
//     direct;
//   - the device has a commandable entity, and every commandable entity
//     is controllable;
//   - every key set is a property one of those entities governs (Props),
//     or "transition" on /set. Settable properties the source does not
//     model (a garage opener's trigger, a thermostat's setpoint, a power-on
//     behaviour) are refused, so nothing the entity model cannot see is
//     switched. Values are not checked: zigbee2mqtt and the device do.
//
// Everything else under the base topic is refused. The error is a
// *RawPublishError.
func (z *Z2M) CheckRawPublish(topic string, payload []byte) error {
	info := z.ClassifyTopic(topic)
	if !info.UnderBase {
		return nil
	}
	switch {
	case !info.DeviceList:
		return rawErr(RawNoDeviceList, "no zigbee2mqtt device list has arrived yet")
	case info.Role == TopicBridge:
		return rawErr(RawBridge, "zigbee2mqtt bridge topics are never published directly")
	case info.Role == TopicOther:
		return rawErr(RawUnknownDevice, "the topic names no device the gateway knows")
	case info.Role != TopicCommand:
		return rawErr(RawNotSetTopic, "only a device's set topic may be published directly (this is %s)", info.Role)
	}
	allowed := map[string]bool{}
	commandable := false
	for _, e := range info.Entities {
		if !e.InRegistry {
			return rawErr(RawPartial, "entity %s is not in the registry", e.ID)
		}
	}
	for _, e := range info.Entities {
		if e.View.Tier != TierDirect {
			return rawErr(RawNonDirect, "entity %s is %s", e.ID, e.View.Tier)
		}
		if !e.Commandable {
			continue
		}
		if !e.View.Controllable {
			return rawErr(RawNotControlled, "entity %s is not controllable", e.ID)
		}
		commandable = true
		for _, p := range e.Props {
			allowed[p] = true
		}
	}
	if !commandable {
		return rawErr(RawNoCommandable, "the device has nothing the gateway can command")
	}
	attr, single := z.setAttribute(topic)
	if single {
		if attr == "" || strings.Contains(attr, "/") || !allowed[attr] {
			return rawErr(RawUnmappedKey, "property %q is not one the gateway models", clipForError(attr))
		}
		return nil
	}
	if len(payload) > maxRawPayload {
		return rawErr(RawInvalidPayload, "payload too large")
	}
	// json.Unmarshal refuses anything after the object but whitespace.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return rawErr(RawInvalidPayload, "a set payload must be one JSON object")
	}
	if len(obj) == 0 {
		return rawErr(RawInvalidPayload, "the set payload sets nothing")
	}
	for k, v := range obj {
		if k != transitionKey && !allowed[k] {
			return rawErr(RawUnmappedKey, "property %q is not one the gateway models", clipForError(k))
		}
		if !jsonScalar(v) {
			// {"state": {"power_on_behavior": "on"}} would set what the key
			// check never saw.
			return rawErr(RawInvalidPayload, "the value of %q must be a string, number or boolean", clipForError(k))
		}
	}
	return nil
}

// jsonScalar reports whether v is a JSON string, number or boolean (not
// null, an object or an array).
func jsonScalar(v json.RawMessage) bool {
	b := bytes.TrimSpace(v)
	if len(b) == 0 {
		return false
	}
	switch b[0] {
	case '{', '[', 'n':
		return false
	}
	return true
}

// setAttribute returns what follows "/set/" in a command topic, and
// whether there is anything after "/set" at all. Friendly names may hold
// "/set/" themselves, so it is taken after the longest known device name,
// as ClassifyTopic matched it.
func (z *Z2M) setAttribute(topic string) (string, bool) {
	rest := strings.TrimPrefix(topic, z.base+"/")
	best := ""
	z.specMu.RLock()
	for name, d := range z.devices {
		if len(d.entities) > 0 && len(name) > len(best) &&
			(rest == name+"/set" || strings.HasPrefix(rest, name+"/set/")) {
			best = name
		}
	}
	z.specMu.RUnlock()
	after := strings.TrimPrefix(rest, best+"/set")
	if after == "" {
		return "", false
	}
	return strings.TrimPrefix(after, "/"), true
}
