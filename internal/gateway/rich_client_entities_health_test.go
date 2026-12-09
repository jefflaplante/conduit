package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/hoststat"
)

func TestHomeCheck(t *testing.T) {
	if _, ok := (&Gateway{}).homeCheck(time.Now()); ok {
		t.Fatal("a home check without home devices")
	}

	eh := newEntityHarness(t, true)
	c, ok := eh.gw.homeCheck(time.Now())
	if !ok || c.Name != "home" || c.State != hoststat.OK ||
		!strings.HasPrefix(c.Detail, "6 entities, 6 available, 5 controllable; last message ") {
		t.Fatalf("ok: %+v", c)
	}
	if strings.Contains(c.Detail, "Kitchen") || strings.Contains(c.Detail, "light.") {
		t.Errorf("a device name in the check: %q", c.Detail)
	}

	ro := newEntityHarness(t, false)
	if c, _ := ro.gw.homeCheck(time.Now()); c.State != hoststat.Warn || !strings.Contains(c.Detail, "read-only") {
		t.Errorf("read-only: %+v", c)
	}

	eh.mqtt.mu.Lock()
	eh.mqtt.st.Connected = false
	eh.mqtt.mu.Unlock()
	if c, _ := eh.gw.homeCheck(time.Now()); c.State != hoststat.Crit || !strings.HasPrefix(c.Detail, "MQTT broker disconnected") {
		t.Errorf("disconnected: %+v", c)
	}
	eh.mqtt.mu.Lock()
	eh.mqtt.st.Connected = true
	eh.mqtt.mu.Unlock()

	eh.h.reg.Close()
	select {
	case <-eh.h.reg.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher did not stop")
	}
	if c, _ := eh.gw.homeCheck(time.Now()); c.State != hoststat.Crit || !strings.Contains(c.Detail, "dispatcher stopped") {
		t.Errorf("dispatcher stopped: %+v", c)
	}
}

// A zigbee2mqtt source whose device list has not come: fine for a minute
// after startup, a warning after that.
func TestHomeCheckWaitsForTheDeviceList(t *testing.T) {
	eh := newEntityHarness(t, true)
	he, err := newHomeEntities(config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{}}, entityPublisher{svc: eh.mqtt}, eh.gw.logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(he.reg.Close)
	eh.gw.homeEntities = he
	now := he.startedAt.Add(10 * time.Second)
	if c, _ := eh.gw.homeCheck(now); c.State != hoststat.OK || !strings.Contains(c.Detail, "waiting for the zigbee2mqtt device list") ||
		!strings.Contains(c.Detail, "no message yet") {
		t.Errorf("within the grace period: %+v", c)
	}
	if c, _ := eh.gw.homeCheck(he.startedAt.Add(homeDevicesGrace)); c.State != hoststat.Warn || !strings.Contains(c.Detail, "no zigbee2mqtt device list after 1m0s") {
		t.Errorf("after the grace period: %+v", c)
	}
	he.handleMessage("acme/unrelated", []byte("1"), false)
	if he.lastSource.Load() != 0 {
		t.Error("a message on another topic counted as a source message")
	}
	he.handleMessage("zigbee2mqtt/bridge/devices", []byte(entityDevicesJSON), true)
	if c, _ := eh.gw.homeCheck(time.Now().Add(2 * time.Minute)); c.State != hoststat.OK || !strings.Contains(c.Detail, "last message 2m0s ago") {
		t.Errorf("after the device list: %+v", c)
	}
}

func TestStatusIncludesHomeCheck(t *testing.T) {
	eh := newEntityHarness(t, true)
	rec := httptest.NewRecorder()
	eh.gw.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var resp StatusResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, c := range resp.Checks {
		found = found || c.Name == "home" && c.State == hoststat.OK
	}
	if !found {
		t.Errorf("checks %+v", resp.Checks)
	}
}
