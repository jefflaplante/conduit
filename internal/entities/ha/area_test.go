package ha

import (
	"strings"
	"testing"
	"time"

	"conduit/internal/entities"
)

// The entity's own area wins over its device's; an area rename in HA
// reaches the registry (and so clients, as a delta) after the registry
// refresh, and area names are cleaned like other names.
func TestAreaFromEntityThenDevice(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	entries := []RegistryEntry{
		{EntityID: "climate.hallway", UniqueID: "u-1", DeviceID: "d1", AreaID: "hall"},
		{EntityID: "sensor.water_flow", UniqueID: "u-2", DeviceID: "d1"},
		{EntityID: "sensor.desk_plug_power", UniqueID: "u-3", DeviceID: "d2"},
	}
	devices := []Device{{ID: "d1", Name: "Thermostat", AreaID: "kitchen"}, {ID: "d2", Name: "Plug"}}
	areas := []Area{{ID: "hall", Name: "Hall"}, {ID: "kitchen", Name: "Kitchen\u200b\n"}}
	must(t, setRegs(s, entries, devices, areas))
	must(t, s.SetStates([]StateEvent{
		st("climate.hallway", "heat", nil), st("sensor.water_flow", "3.5", nil), st("sensor.desk_plug_power", "12", nil),
	}))
	for id, want := range map[string]string{"climate.hallway": "Hall", "sensor.water_flow": "Kitchen", "sensor.desk_plug_power": ""} {
		if got := get(t, reg, id).Area; got != want {
			t.Errorf("%s area %q, want %q", id, got, want)
		}
	}

	got := make(chan entities.Entity, 64)
	cancel := reg.Subscribe(func(c entities.Change) {
		for _, e := range c.Entities {
			got <- e
		}
	})
	defer cancel()
	areas[1].Name = "Kitchen " + strings.Repeat("k", 200) // renamed in HA
	must(t, setRegs(s, entries, devices, areas))
	e := get(t, reg, "sensor.water_flow")
	if !strings.HasPrefix(e.Area, "Kitchen k") || len([]rune(e.Area)) > 80 {
		t.Fatalf("renamed area %q", e.Area)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case c := <-got:
			if c.ID == "sensor.water_flow" && c.Area == e.Area {
				return
			}
		case <-timeout:
			t.Fatal("rename not delivered to subscribers")
		}
	}
}

// Phase 4: the entity carries the stable area id (the entity's, else its
// device's); renaming the area in HA changes the display name only, and an
// id the area registry does not list is dropped.
func TestAreaIDIsStableAcrossRename(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	entries := []RegistryEntry{
		{EntityID: "light.guest", UniqueID: "u-1", DeviceID: "d1", AreaID: "guest_room"},
		{EntityID: "light.hall", UniqueID: "u-2", DeviceID: "d2"},
		{EntityID: "light.ghost", UniqueID: "u-3", AreaID: "nowhere"},
	}
	devices := []Device{{ID: "d1", Name: "Lamp"}, {ID: "d2", Name: "Hall lamp", AreaID: "hall"}}
	areas := []Area{{ID: "guest_room", Name: "Guest room"}, {ID: "hall", Name: "Hall"}}
	must(t, setRegs(s, entries, devices, areas))
	must(t, s.SetStates([]StateEvent{st("light.guest", "on", nil), st("light.hall", "off", nil), st("light.ghost", "off", nil)}))
	for id, want := range map[string]string{"light.guest": "guest_room", "light.hall": "hall", "light.ghost": ""} {
		if got := get(t, reg, id).AreaID; got != want {
			t.Errorf("%s area id %q, want %q", id, got, want)
		}
	}
	areas[0].Name = "Kids room"
	must(t, setRegs(s, entries, devices, areas))
	if e := get(t, reg, "light.guest"); e.AreaID != "guest_room" || e.Area != "Kids room" {
		t.Fatalf("after rename: %q %q", e.AreaID, e.Area)
	}
}

// Covers carry their device class (internal, not an attribute), and the
// parts of a lock or alarm device are marked as such.
func TestDeviceClassAndSecurityDevice(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	entries := []RegistryEntry{
		{EntityID: "cover.garage", UniqueID: "u-1", AreaID: "garage"},
		{EntityID: "cover.blind", UniqueID: "u-2", AreaID: "garage"},
		{EntityID: "lock.front", UniqueID: "u-3", DeviceID: "d-lock"},
		{EntityID: "sensor.front_battery", UniqueID: "u-4", DeviceID: "d-lock"},
		{EntityID: "sensor.hall_temp", UniqueID: "u-5", DeviceID: "d-other"},
	}
	areas := []Area{{ID: "garage", Name: "Garage"}}
	must(t, setRegs(s, entries, []Device{{ID: "d-lock", Name: "Lock"}, {ID: "d-other", Name: "Thermo"}}, areas))
	must(t, s.SetStates([]StateEvent{
		st("cover.garage", "closed", map[string]any{"device_class": "garage"}),
		st("cover.blind", "open", map[string]any{"device_class": "blind"}),
		st("lock.front", "locked", nil),
		st("sensor.front_battery", "80", map[string]any{"device_class": "battery"}),
		st("sensor.hall_temp", "21", nil),
	}))
	if e := get(t, reg, "cover.garage"); e.DeviceClass != "garage" || !entities.IsSecurity(e) {
		t.Fatalf("garage cover: %+v", e)
	}
	if e := get(t, reg, "cover.blind"); e.DeviceClass != "blind" || entities.IsSecurity(e) {
		t.Fatalf("blind: %+v", e)
	}
	// A client tells a garage door from a blind by it.
	for id, class := range map[string]string{"cover.garage": "garage", "cover.blind": "blind"} {
		if got := get(t, reg, id).Attributes["device_class"]; got != class {
			t.Fatalf("%s: class for clients is %v", id, got)
		}
	}
	if _, has := get(t, reg, "lock.front").Attributes["device_class"]; has {
		t.Fatal("a class nobody needs is sent")
	}
	if e := get(t, reg, "sensor.front_battery"); !e.OnSecurityDevice || !entities.IsSecurity(e) {
		t.Fatalf("lock battery: %+v", e)
	}
	if e := get(t, reg, "sensor.hall_temp"); e.OnSecurityDevice || entities.IsSecurity(e) {
		t.Fatalf("thermometer: %+v", e)
	}
}
