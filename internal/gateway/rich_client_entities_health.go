package gateway

import (
	"fmt"
	"strings"
	"time"

	"conduit/internal/hoststat"
)

// The "home" check of GET /api/status (status_api.go), present when home
// devices are on. It says whether device state can be trusted and commands
// can go out:
//
//   - crit: the MQTT broker is disconnected, or the registry's dispatcher
//     has stopped (no state reaches any client);
//   - warn: read-only (mqtt.publish_allowed off), or a zigbee2mqtt source
//     is configured and no device list has arrived within
//     homeDevicesGrace of startup;
//   - ok otherwise (also while that grace period runs).
//
// The detail carries counts and the age of the last message from the
// sources only, never a device name.

// homeDevicesGrace is how long after startup a missing zigbee2mqtt device
// list is not yet a warning (it is retained and normally arrives at once).
const homeDevicesGrace = 60 * time.Second

// noteSourceMessage records that a message on one of the sources' topics
// arrived. Called for every message the MQTT service hands over.
func (h *homeEntities) noteSourceMessage(topic string) {
	_, mapped := h.mapTopics[topic]
	if mapped || h.z2mPrefix != "" && strings.HasPrefix(topic, h.z2mPrefix) {
		h.lastSource.Store(time.Now().UnixNano())
	}
}

// homeCheck is the check, or false when home devices are off.
func (g *Gateway) homeCheck(now time.Time) (hoststat.Check, bool) {
	h := g.homeEntities
	if h == nil {
		return hoststat.Check{}, false
	}
	st := g.HomeStatus()
	var crit, warn []string
	if !st.Connected {
		crit = append(crit, "MQTT broker disconnected")
	}
	select {
	case <-h.reg.Done():
		crit = append(crit, "entity dispatcher stopped")
	default:
	}
	if st.ReadOnly {
		warn = append(warn, "read-only (mqtt.publish_allowed is off)")
	}
	waiting := false
	if st.Zigbee2MQTT && st.DevicesAt.IsZero() {
		if now.Sub(h.startedAt) >= homeDevicesGrace {
			warn = append(warn, fmt.Sprintf("no zigbee2mqtt device list after %s", homeDevicesGrace))
		} else {
			waiting = true // not yet a problem
		}
	}
	c := hoststat.Check{Name: "home", State: hoststat.OK}
	reasons := warn
	switch {
	case len(crit) > 0:
		c.State, reasons = hoststat.Crit, append(crit, warn...)
	case len(warn) > 0:
		c.State = hoststat.Warn
	}
	parts := append([]string(nil), reasons...)
	if waiting {
		parts = append(parts, "waiting for the zigbee2mqtt device list")
	}
	parts = append(parts, fmt.Sprintf("%d entities, %d available, %d controllable", st.Entities, st.Available, st.Controllable))
	if last := h.lastSource.Load(); last > 0 {
		age := max(now.Sub(time.Unix(0, last)), 0)
		parts = append(parts, "last message "+age.Round(time.Second).String()+" ago")
	} else {
		parts = append(parts, "no message yet")
	}
	c.Detail = strings.Join(parts, "; ")
	return c, true
}
