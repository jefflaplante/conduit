package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/entities/ha"
	"conduit/internal/haclient"
	"conduit/internal/hoststat"
)

// The Home Assistant part of the home check, level by level. The detail
// holds counts only: never the host or an entity name.
func TestHAHealthLevels(t *testing.T) {
	hh := newHAHarness(t, false)
	now := time.Now()
	check := func() hoststat.Check {
		t.Helper()
		c, ok := hh.gw.homeCheck(now)
		if !ok {
			t.Fatal("no home check")
		}
		for _, bad := range []string{"ha.example.com", "living_room", "Living room", "MQTT broker"} {
			if strings.Contains(c.Detail, bad) {
				t.Errorf("detail holds %q: %s", bad, c.Detail)
			}
		}
		return c
	}
	want := func(name string, state hoststat.State, sub string) {
		t.Helper()
		if c := check(); c.State != state || !strings.Contains(c.Detail, sub) {
			t.Errorf("%s: %+v, want %s with %q", name, c, state, sub)
		}
	}
	want("connected", hoststat.OK, "home assistant: connected via websocket, 7 taken")
	if c := check(); !strings.HasPrefix(c.Detail, "7 entities, 7 available, 6 controllable; home assistant:") {
		t.Errorf("detail %q", c.Detail)
	}

	hh.tr.edit(func(h *haclient.Health) { h.PlainHTTP = true })
	want("plain http", hoststat.Warn, "home assistant url is plain http")
	hh.tr.edit(func(h *haclient.Health) { h.PlainHTTP, h.Via = false, "rest" })
	want("rest fallback", hoststat.Warn, "REST fallback")
	hh.tr.edit(func(h *haclient.Health) { h.Via, h.Dropped = "websocket", haclient.Dropped{Entries: 2, Devices: 1} })
	want("dropped", hoststat.Warn, "3 home assistant registry elements dropped")
	hh.tr.edit(func(h *haclient.Health) { h.Dropped, h.RegistryPendingStale = haclient.Dropped{}, true })
	want("pending stale", hoststat.Warn, "registry change has waited over 30s")
	hh.tr.edit(func(h *haclient.Health) { h.RegistryPendingStale = false })
	if err := hh.w.src.RegistryChanged("light.living_room"); err != nil {
		t.Fatal(err)
	}
	want("pending", hoststat.OK, "1 pending a registry refresh")

	// Disconnected: fine for a minute, crit after.
	hh.w.now = func() time.Time { return now }
	if err := (haSink{Source: hh.w.src, w: hh.w}).SetConnected(false); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	want("down 30s", hoststat.OK, "home assistant: disconnected for 30s")
	now = now.Add(31 * time.Second)
	want("down 61s", hoststat.Crit, "home assistant disconnected for 1m1s")
	if err := (haSink{Source: hh.w.src, w: hh.w}).SetConnected(true); err != nil {
		t.Fatal(err)
	}
	want("back", hoststat.OK, "connected via websocket")

	// Never connected: waiting, then crit.
	hh.w.everUp.Store(false)
	hh.w.startedAt = now.Add(-10 * time.Second)
	want("waiting", hoststat.OK, "waiting for home assistant")
	hh.w.startedAt = now.Add(-haConnectGrace)
	want("never connected", hoststat.Crit, "home assistant not connected after 1m0s")
	hh.w.everUp.Store(true)

	hh.tr.edit(func(h *haclient.Health) { h.AuthInvalid = true })
	want("auth invalid", hoststat.Crit, "rejected the access token")
	hh.tr.edit(func(h *haclient.Health) { h.AuthInvalid = false })

	// Failed to start.
	w := hh.h.ha
	hh.h.ha, hh.h.haErr = nil, "ca_file: no such file"
	want("failed to start", hoststat.Crit, "home assistant source failed to start")
	hh.h.ha, hh.h.haErr = w, ""
}

// With both sources the level is the worse one, each with its own part.
func TestHAHealthWithBothSources(t *testing.T) {
	eh := newEntityHarness(t, true)
	hc := config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{}, HomeAssistant: haTestConfig(false)}
	_, tr := attachHA(t, eh.h, hc, &fakeHACaller{}, ha.Registries{}, haStates(t))
	c, _ := eh.gw.homeCheck(time.Now())
	if c.State != hoststat.OK || !strings.Contains(c.Detail, "; mqtt: last message ") || !strings.Contains(c.Detail, "; home assistant: connected") {
		t.Fatalf("both ok: %+v", c)
	}
	tr.edit(func(h *haclient.Health) { h.AuthInvalid = true })
	if c, _ := eh.gw.homeCheck(time.Now()); c.State != hoststat.Crit {
		t.Errorf("home assistant crit, mqtt ok: %+v", c)
	}
	tr.edit(func(h *haclient.Health) { h.AuthInvalid = false })
	eh.mqtt.mu.Lock()
	eh.mqtt.st.Connected = false
	eh.mqtt.mu.Unlock()
	if c, _ := eh.gw.homeCheck(time.Now()); c.State != hoststat.Crit || !strings.HasPrefix(c.Detail, "MQTT broker disconnected") {
		t.Errorf("mqtt crit, home assistant ok: %+v", c)
	}
}

// GET /api/status carries the check, without the token or the host.
func TestHAStatusEndpoint(t *testing.T) {
	hh := newHAHarness(t, false)
	rec := httptest.NewRecorder()
	hh.gw.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "home assistant: connected") || strings.Contains(body, haToken) || strings.Contains(body, "ha.example.com") {
		t.Errorf("status body: %s", body)
	}
}
