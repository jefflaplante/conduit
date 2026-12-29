package ha

import (
	"time"

	"conduit/internal/entities"
)

// How long one Home Assistant service call may take, by domain. This is
// the one table both the transport (internal/haclient: the call's own
// deadline) and the gateway (the command's budget, and which commands
// count as slow) read, so the two cannot disagree.

// CallClass groups domains by how long Home Assistant takes to answer a
// service call for them.
type CallClass int

// Call classes.
const (
	// CallOrdinary: HA answers once the call is dispatched (lights,
	// switches, fans, script.turn_on, which returns once the script has
	// started, not when it finishes).
	CallOrdinary CallClass = iota
	// CallSlow: HA answers only once the device has acted (locks,
	// covers, alarm panels, thermostats).
	CallSlow
	// CallScene: scene.turn_on returns once HA has applied the scene's
	// states, so it waits for its member devices (a lock, a cover, one
	// that does not answer). Its budget stays under the client's 10 s busy
	// release.
	CallScene
)

// Default call budgets.
const (
	OrdinaryCallTimeout = 5 * time.Second
	SlowCallTimeout     = 20 * time.Second
	SceneCallTimeout    = 9 * time.Second
)

// CallClassOf returns the call class of a domain.
func CallClassOf(domain string) CallClass {
	switch domain {
	case entities.DomainLock, entities.DomainCover, entities.DomainAlarm, entities.DomainClimate, entities.DomainButton:
		return CallSlow
	case entities.DomainScene:
		return CallScene
	}
	return CallOrdinary
}

// Timeout returns the budget for this class from the three given ones
// (callers pass their own, possibly shortened for tests, values).
func (c CallClass) Timeout(ordinary, slow, scene time.Duration) time.Duration {
	switch c {
	case CallSlow:
		return slow
	case CallScene:
		return scene
	}
	return ordinary
}
