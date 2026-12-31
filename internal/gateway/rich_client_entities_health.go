package gateway

import (
	"fmt"
	"strings"
	"time"

	"conduit/internal/hoststat"
)

// The "home" check of GET /api/status (status_api.go), present when home
// devices are on. It says whether device state can be trusted and commands
// can go out. For the MQTT sources (zigbee2mqtt, mappings):
//
//   - crit: the MQTT broker is disconnected, or the registry's dispatcher
//     has stopped (no state reaches any client);
//   - warn: read-only (mqtt.publish_allowed off), or a zigbee2mqtt source
//     is configured and no device list has arrived within
//     homeDevicesGrace of startup;
//   - ok otherwise (also while that grace period runs).
//
// The Home Assistant source adds its own facts (homeAssistantFacts); with
// both, the level is the worse of the two and each source has its own
// part of the detail.
//
// The detail carries counts and the age of the last message from the
// sources only, never a device name or the Home Assistant host.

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
	c, _, _, ok := g.homeProblems(now)
	return c, ok
}

// homeProblems is the check with what is behind it, one line each.
func (g *Gateway) homeProblems(now time.Time) (c hoststat.Check, crit, warn []string, ok bool) {
	h := g.homeEntities
	if h == nil {
		return hoststat.Check{}, nil, nil, false
	}
	st := g.HomeStatus()
	if h.usesMQTT && !st.Connected {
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
	var haDetail string
	if h.ha != nil || h.haErr != "" {
		f := h.homeAssistantFacts(now)
		crit, warn = append(crit, f.crit...), append(warn, f.warn...)
		haDetail = f.detail
	}
	c = hoststat.Check{Name: "home", State: hoststat.OK}
	reasons := warn
	switch {
	case len(crit) > 0:
		c.State, reasons = hoststat.Crit, append(append([]string(nil), crit...), warn...)
	case len(warn) > 0:
		c.State = hoststat.Warn
	}
	parts := append([]string(nil), reasons...)
	if waiting {
		parts = append(parts, "waiting for the zigbee2mqtt device list")
	}
	parts = append(parts, fmt.Sprintf("%d entities, %d available, %d controllable", st.Entities, st.Available, st.Controllable))
	if h.usesMQTT {
		mqttPart := "no message yet"
		if last := h.lastSource.Load(); last > 0 {
			age := max(now.Sub(time.Unix(0, last)), 0)
			mqttPart = "last message " + age.Round(time.Second).String() + " ago"
		}
		if haDetail != "" {
			mqttPart = "mqtt: " + mqttPart
		}
		parts = append(parts, mqttPart)
	}
	if haDetail != "" {
		parts = append(parts, haDetail)
	}
	c.Detail = strings.Join(parts, "; ")
	return c, crit, warn, true
}
