package entities

import (
	"strings"
	"time"
)

// TopicRole says what a topic under the base topic is to the zigbee2mqtt
// source, for a caller that publishes raw MQTT and must not get around the
// entity tiers.
type TopicRole int

// Topic roles.
const (
	// TopicOther is the base topic itself, or a topic under it that names
	// no known device: a device zigbee2mqtt has not announced or derives no
	// entity from, or anything before the first device list.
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
	// TopicDeviceOther is any other sub-topic of a known device (/get, ...).
	TopicDeviceOther
)

func (r TopicRole) String() string {
	switch r {
	case TopicBridge:
		return "bridge"
	case TopicCommand:
		return "command"
	case TopicDeviceState:
		return "device_state"
	case TopicDeviceOther:
		return "device_other"
	}
	return "other"
}

// TopicEntity is one entity the source derives from a device.
type TopicEntity struct {
	ID string
	// Commandable: the source has a command path for this entity at all
	// (a settable property), whatever the policy says. Sensors are not.
	Commandable bool
	// Props are the device properties a set message may carry for this
	// entity: its settable state, brightness, colour temperature and
	// position properties (what the source itself would publish for it).
	Props []string
	// InRegistry: the registry holds the entity; View is its current view
	// (tier, controllable) when it does.
	InRegistry bool
	View       Entity
}

// TopicInfo is what ClassifyTopic knows about a topic.
type TopicInfo struct {
	// UnderBase: the topic is the base topic or below it. Everything else
	// in TopicInfo is zero when it is not.
	UnderBase bool
	// DeviceList: a bridge/devices list has been accepted.
	DeviceList bool
	Role       TopicRole
	// Entities: for a known device's topics, every entity the source
	// derives from it.
	Entities []TopicEntity
}

// BaseTopic is the base topic, without surrounding slashes.
func (z *Z2M) BaseTopic() string { return z.base }

// ClassifyTopic says what topic is to this source. A device is known when
// it is in the current device list and the source derives at least one
// entity from it. Friendly names may contain "/", so the longest known
// name that fits wins, as in HandleMessage.
func (z *Z2M) ClassifyTopic(topic string) TopicInfo {
	var info TopicInfo
	rest, under := strings.CutPrefix(topic, z.base+"/")
	if !under && topic != z.base {
		return info
	}
	info.UnderBase = true
	z.specMu.RLock()
	info.DeviceList = !z.devicesAt.IsZero()
	if rest == "bridge" || strings.HasPrefix(rest, "bridge/") {
		z.specMu.RUnlock()
		info.Role = TopicBridge
		return info
	}
	best := ""
	var found []TopicEntity
	for name, d := range z.devices {
		var r TopicRole
		switch {
		case len(d.entities) == 0 || (rest != name && !strings.HasPrefix(rest, name+"/")):
			continue
		case rest == name+"/set" || strings.HasPrefix(rest, name+"/set/"):
			r = TopicCommand
		case rest == name || rest == name+"/availability":
			r = TopicDeviceState
		default:
			r = TopicDeviceOther
		}
		if best != "" && len(name) <= len(best) {
			continue // two names that fit have different lengths
		}
		info.Role, best = r, name
		found = found[:0]
		for _, e := range d.entities {
			found = append(found, TopicEntity{ID: e.id, Commandable: e.settable, Props: e.settableProps()})
		}
	}
	z.specMu.RUnlock()
	for i := range found {
		found[i].View, found[i].InRegistry = z.reg.Get(found[i].ID)
	}
	info.Entities = found
	return info
}

// settableProps lists the properties a set message for e may carry.
// Only immutable fields are read.
func (e *z2mEntity) settableProps() []string {
	var out []string
	if e.stateProp != "" && e.stateSettable {
		out = append(out, e.stateProp)
	}
	if e.brightProp != "" && hasCapList(e.caps, CapBrightness) {
		out = append(out, e.brightProp)
	}
	if e.ctProp != "" && hasCapList(e.caps, CapColorTemp) {
		out = append(out, e.ctProp)
	}
	if e.posProp != "" && e.posSettable {
		out = append(out, e.posProp)
	}
	return out
}

func hasCapList(caps []string, c string) bool {
	for _, x := range caps {
		if x == c {
			return true
		}
	}
	return false
}

// DevicesReceived is when a bridge/devices list was last accepted (zero
// when none has been yet).
func (z *Z2M) DevicesReceived() time.Time {
	z.specMu.RLock()
	defer z.specMu.RUnlock()
	return z.devicesAt
}
