package entities

import (
	"strings"
	"time"
)

// TopicRole says what a topic is to the zigbee2mqtt source, for a caller
// that publishes raw MQTT and must not get around the entity tiers.
type TopicRole int

// Topic roles.
const (
	// TopicOther is outside the base topic, the base topic itself, or under
	// it without naming a known device (a device zigbee2mqtt has not
	// announced, or another sub-topic such as /get).
	TopicOther TopicRole = iota
	// TopicBridge is <base>/bridge or below: zigbee2mqtt's own requests
	// (permit join, remove or rename a device, restart, ...).
	TopicBridge
	// TopicCommand is <base>/<known device>/set or /set/<attribute>.
	TopicCommand
	// TopicDeviceState is <base>/<known device> or its /availability: what
	// the source reads a device's state from. A message published there
	// would forge that state.
	TopicDeviceState
)

func (r TopicRole) String() string {
	switch r {
	case TopicBridge:
		return "bridge"
	case TopicCommand:
		return "command"
	case TopicDeviceState:
		return "device_state"
	}
	return "other"
}

// BaseTopic is the base topic, without surrounding slashes.
func (z *Z2M) BaseTopic() string { return z.base }

// ClassifyTopic returns topic's role and, for a known device's topics, the
// registry's current view of every entity derived from that device. A
// device the source derives no entity from is not known (TopicOther). The
// list may still come back empty if the registry refused the entities
// (full); a caller deciding on safety treats that as unknown-but-ours. Friendly
// names may contain "/", so the longest known name that fits wins, as in
// HandleMessage.
func (z *Z2M) ClassifyTopic(topic string) (TopicRole, []Entity) {
	rest, ok := strings.CutPrefix(topic, z.base+"/")
	if !ok || rest == "" {
		return TopicOther, nil
	}
	if rest == "bridge" || strings.HasPrefix(rest, "bridge/") {
		return TopicBridge, nil
	}
	role, best := TopicOther, ""
	var ids []string
	z.specMu.RLock()
	for name, d := range z.devices {
		var r TopicRole
		switch {
		case rest == name+"/set" || strings.HasPrefix(rest, name+"/set/"):
			r = TopicCommand
		case rest == name || rest == name+"/availability":
			r = TopicDeviceState
		default:
			continue
		}
		if best != "" && len(name) <= len(best) {
			continue // two names that fit have different lengths
		}
		role, best = r, name
		ids = ids[:0]
		for _, e := range d.entities {
			ids = append(ids, e.id)
		}
	}
	z.specMu.RUnlock()
	if role == TopicOther {
		return TopicOther, nil
	}
	out := make([]Entity, 0, len(ids))
	for _, id := range ids {
		if e, ok := z.reg.Get(id); ok {
			out = append(out, e)
		}
	}
	return role, out
}

// DevicesReceived is when a bridge/devices list was last accepted (zero
// when none has been yet).
func (z *Z2M) DevicesReceived() time.Time {
	z.specMu.RLock()
	defer z.specMu.RUnlock()
	return z.devicesAt
}
