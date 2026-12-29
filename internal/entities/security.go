package entities

import "strings"

// Security devices (multi-user design 6.4, owner decision after phase 4).
// A household member's area grant covers every device in the area except
// these; a security device can still be granted by its own id where it is
// grantable at all (never a lock, an alarm panel, a scene or a script:
// NeverGrantable). IsSecurity is the one definition.
//
// Unknown fails closed: a cover or a binary sensor whose class the source
// does not report, or reports as something not in the tables below, is a
// security device.
//
// What cannot be recognised: a switch or a light relay wired to a door
// opener or a gate looks like any other switch. The owner grants such
// areas with care, or excludes the device with a member's deny list.

// securityDomains are security devices whatever their class.
var securityDomains = map[string]bool{
	DomainLock: true, DomainAlarm: true, DomainButton: true,
	"camera": true, "siren": true, "device_tracker": true, "person": true,
}

// safeCoverClasses are the cover classes that are not security: a known
// class outside this list (garage, gate, door, damper) or no class at all
// is.
var safeCoverClasses = map[string]bool{
	"awning": true, "blind": true, "curtain": true, "shade": true, "shutter": true, "window": true,
}

// securityBinaryClasses are the binary sensor classes that tell whether a
// way in is open or someone is there; safeBinaryClasses are the other
// classes Home Assistant knows. A class in neither list, or none, is
// security.
var (
	securityBinaryClasses = map[string]bool{
		"door": true, "window": true, "garage_door": true, "opening": true, "lock": true, "motion": true,
		"occupancy": true, "presence": true, "tamper": true, "safety": true, "vibration": true,
	}
	safeBinaryClasses = map[string]bool{
		"battery": true, "battery_charging": true, "carbon_monoxide": true, "cold": true, "connectivity": true,
		"gas": true, "heat": true, "light": true, "moisture": true, "moving": true, "plug": true, "power": true,
		"problem": true, "running": true, "smoke": true, "sound": true, "update": true,
	}
)

// deviceRoleDomains are the domains whose entities are parts of a device
// rather than devices of their own: one that belongs to a lock or alarm
// device (OnSecurityDevice) is a security device.
var deviceRoleDomains = map[string]bool{DomainSensor: true, "event": true}

// IsSecurity reports whether e is a security device (see above).
func IsSecurity(e Entity) bool {
	d := DomainOf(e.ID)
	if securityDomains[d] {
		return true
	}
	class := cleanDeviceClass(e.DeviceClass)
	switch {
	case d == DomainCover:
		return !safeCoverClasses[class]
	case d == DomainBinarySensor:
		return securityBinaryClasses[class] || !safeBinaryClasses[class]
	case deviceRoleDomains[d]:
		return e.OnSecurityDevice
	}
	return false
}

// cleanDeviceClass keeps a device class only when it is a plain class name
// (1-40 ASCII letters and '_', lowered); anything else is unknown.
func cleanDeviceClass(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 40 {
		return ""
	}
	// ASCII only, lowered by hand: strings.ToLower would fold look-alikes
	// such as the Kelvin sign into a letter.
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'A' && c <= 'Z':
			b[i] = c + 'a' - 'A'
		case c >= 'a' && c <= 'z', c == '_':
		default:
			return ""
		}
	}
	return string(b)
}
