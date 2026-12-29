package ha

import (
	"strings"

	"conduit/internal/entities"
)

// UniFi Access doors (home contract v1.10). Home Assistant's official
// unifi_access integration has no lock entity. A door is a device with a
// button that lets the door's relay go for its configured time (unique id
// "<door>-unlock") and a binary sensor for open or closed
// ("<door>-access_door_dps"). The source takes that button as the door:
// named after the door, open or closed from the sensor, with unlock as its
// one action. It never says "locked": Home Assistant does not know.
//
// No other button of Home Assistant is ever taken, and of unifi_access
// neither are the switches that unlock or lock every door at once
// (evacuation, lockdown). Both go by the registry entry, never by a name:
// a button the entity registry does not list is not a door.
//
// The custom integration hass-unifi-access has the same platform name and
// other entities: a lock per door, whose unique id is the door's, and a
// position sensor with that same unique id. The lock tells locked from
// unlocked, but can only be unlocked: it locks itself again, and the
// lock service does nothing. So it has CapUnlock, not CapLock, and says in
// the attribute "door" whether the door is open.
const (
	platformAccess    = "unifi_access"
	accessUnlockKey   = "-unlock"
	accessPositionKey = "-access_door_dps"
)

func accessPart(e RegistryEntry, domain, key string) bool {
	return e.Platform == platformAccess && e.DeviceID != "" && entities.DomainOf(e.EntityID) == domain &&
		len(e.UniqueID) > len(key) && strings.HasSuffix(e.UniqueID, key)
}

func isDoor(e RegistryEntry) bool { return accessPart(e, entities.DomainButton, accessUnlockKey) }

// isDoorLock: a lock that locks itself again and cannot be locked.
func isDoorLock(e RegistryEntry) bool { return accessPart(e, entities.DomainLock, "") }

// doorKey names the door an entity is the control of, within its platform.
func doorKey(e RegistryEntry) ([2]string, bool) {
	switch {
	case isDoor(e):
		return [2]string{e.DeviceID, strings.TrimSuffix(e.UniqueID, accessUnlockKey)}, true
	case isDoorLock(e):
		return [2]string{e.DeviceID, e.UniqueID}, true
	}
	return [2]string{}, false
}

// refusedKind: a button that is no door, or a switch of the access system.
func refusedKind(id string, e RegistryEntry, hasE bool) bool {
	switch entities.DomainOf(id) {
	case entities.DomainButton:
		return !hasE || !isDoor(e)
	case entities.DomainSwitch:
		return hasE && e.Platform == platformAccess
	}
	return false
}

// joinDoors pairs each door with the position sensor on its device and of
// the same door id. Caller holds s.mu.
func (s *Source) joinDoors() {
	s.doorSensor, s.sensorDoor = map[string]string{}, map[string]string{}
	doors := map[[2]string]string{}
	for id, e := range s.entries {
		if key, ok := doorKey(e); ok {
			doors[key] = id
		}
	}
	for id, e := range s.entries {
		if !accessPart(e, entities.DomainBinarySensor, "") {
			continue
		}
		// The key's suffix is the official integration's; the custom one has
		// the door's id alone. No other sensor's (a doorbell's) is a door's.
		if door, ok := doors[[2]string{e.DeviceID, strings.TrimSuffix(e.UniqueID, accessPositionKey)}]; ok {
			s.doorSensor[door], s.sensorDoor[id] = id, door
		}
	}
}

// doorState is open or closed as the door's sensor says, or unknown when
// there is none, it is not taken (disabled, hidden, excluded) or it has no
// state now. Caller holds s.mu and tmu.
func (s *Source) doorState(id string) string {
	sensor, ok := s.doorSensor[id]
	if !ok || s.classify(sensor) != reasonEligible {
		return entities.StateUnknown
	}
	switch v := s.views[sensor]; {
	case !v.ok:
		return entities.StateUnknown
	case v.state == "on":
		return "open"
	default:
		return "closed"
	}
}

// doorName: the user's own name for the button, else the door's.
func doorName(id, friendly string, e RegistryEntry, device string) string {
	if entities.CleanName(e.Name) == "" && device != "" {
		return device
	}
	return displayName(id, friendly, e, device)
}
