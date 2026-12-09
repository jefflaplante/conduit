package gateway

import (
	"fmt"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/hoststat"
)

// Without Home Assistant the home check's output is exactly what it was
// before Home Assistant existed: pinned byte for byte.
func TestHomeCheckOutputWithoutHomeAssistant(t *testing.T) {
	eh := newEntityHarness(t, true)
	now := time.Unix(0, eh.h.lastSource.Load()).Add(5 * time.Second)
	pin := func(name string, c hoststat.Check, state, detail string) {
		t.Helper()
		if c.Name != "home" || c.State != state || c.Detail != detail {
			t.Errorf("%s:\n got %s %q\nwant %s %q", name, c.State, c.Detail, state, detail)
		}
	}
	c, _ := eh.gw.homeCheck(now)
	pin("ok", c, hoststat.OK, "6 entities, 6 available, 5 controllable; last message 5s ago")

	eh.mqtt.mu.Lock()
	eh.mqtt.st.Connected = false
	eh.mqtt.mu.Unlock()
	c, _ = eh.gw.homeCheck(now)
	pin("broker down", c, hoststat.Crit, "MQTT broker disconnected; 6 entities, 6 available, 5 controllable; last message 5s ago")

	ro := newEntityHarness(t, false)
	roNow := time.Unix(0, ro.h.lastSource.Load()).Add(5 * time.Second)
	total, avail, ctl := ro.h.reg.Counts()
	c, _ = ro.gw.homeCheck(roNow)
	pin("read-only", c, hoststat.Warn, fmt.Sprintf("read-only (mqtt.publish_allowed is off); %d entities, %d available, %d controllable; last message 5s ago", total, avail, ctl))

	he, err := newHomeEntities(config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{}}, entityPublisher{svc: ro.mqtt}, ro.gw.logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(he.reg.Close)
	ro.gw.homeEntities = he
	c, _ = ro.gw.homeCheck(he.startedAt.Add(10 * time.Second))
	pin("waiting", c, hoststat.OK, "waiting for the zigbee2mqtt device list; 0 entities, 0 available, 0 controllable; no message yet")
}
