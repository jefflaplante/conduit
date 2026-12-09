package entities

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
)

func ids(es []Entity) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.ID
	}
	return out
}

func TestZ2MDerivesEntities(t *testing.T) {
	reg, _, _, _ := newZ2MFixture(t, nil)
	if got := ids(reg.List(Filter{})); !reflect.DeepEqual(got, fixtureIDs) {
		t.Fatalf("ids:\n got %v\nwant %v", got, fixtureIDs)
	}
	cases := []struct {
		id           string
		name         string
		caps         []string
		controllable bool
		tier         Tier
		attrs        map[string]any
	}{
		{"light.kitchen_ceiling", "Kitchen ceiling", []string{CapBrightness, CapColorTemp, CapOnOff}, true, TierDirect, nil},
		{"switch.desk_lamp", "Desk lamp", []string{CapOnOff}, true, TierDirect, nil},
		{"switch.hall_switch_l1", "Hall switch L1", []string{CapOnOff}, true, TierDirect, nil},
		{"switch.hall_switch_l2", "Hall switch L2", []string{CapOnOff}, true, TierDirect, nil},
		{"sensor.coffee_plug_power", "Coffee plug power", nil, false, TierDirect, map[string]any{"unit": "W", "device_class": "power"}},
		{"binary_sensor.back_door_contact", "Back door contact", nil, false, TierDirect, map[string]any{"device_class": "opening"}},
		{"sensor.back_door_battery", "Back door battery", nil, false, TierDirect, map[string]any{"unit": "%", "device_class": "battery"}},
		{"cover.garage_door", "Garage door", []string{CapPosition, CapStop}, true, TierConfirm, nil},
		{"lock.front_door", "Front door", []string{CapLock}, false, TierLocked, nil}, // not on allow
		{"light.upstairs_bedroom_lamp", "Upstairs/Bedroom lamp", []string{CapOnOff}, true, TierDirect, nil},
	}
	for _, c := range cases {
		e := mustGet(t, reg, c.id)
		if e.Name != c.name || !reflect.DeepEqual(e.Capabilities, c.caps) || e.Controllable != c.controllable ||
			e.Tier != c.tier || !e.Available || e.State != StateUnknown {
			t.Errorf("%s: got %+v", c.id, e)
		}
		if c.attrs != nil && !reflect.DeepEqual(e.Attributes, c.attrs) {
			t.Errorf("%s attrs: got %v want %v", c.id, e.Attributes, c.attrs)
		}
	}
	if e := mustGet(t, reg, "light.kitchen_ceiling"); e.Identity != "zigbee:0x00000000000000a1" || e.Device != "Kitchen ceiling" {
		t.Errorf("meta: %+v", e)
	}
	if strings.Contains(jsonOf(t, mustGet(t, reg, "light.kitchen_ceiling")), "0x00") {
		t.Error("ieee address leaked into JSON")
	}
}

func TestZ2MStateNormalization(t *testing.T) {
	reg, z, _, _ := newZ2MFixture(t, nil)
	cases := []struct {
		topic, payload, id, state string
		attrs                     map[string]any
	}{
		{"zigbee2mqtt/Kitchen ceiling", `{"state":"ON","brightness":254,"color_temp":333,"linkquality":87}`,
			"light.kitchen_ceiling", "on", map[string]any{"brightness": 100.0, "color_temp_k": 3000.0, "link_quality": 87.0}},
		{"zigbee2mqtt/Kitchen ceiling", `{"state":"OFF","brightness":1}`,
			"light.kitchen_ceiling", "off", map[string]any{"brightness": 1.0, "color_temp_k": 3000.0, "link_quality": 87.0}},
		{"zigbee2mqtt/Kitchen ceiling", `{"brightness":127,"color_temp":250}`,
			"light.kitchen_ceiling", "off", map[string]any{"brightness": 50.0, "color_temp_k": 4000.0, "link_quality": 87.0}},
		{"zigbee2mqtt/Hall switch", `{"state_l1":"ON","state_l2":"OFF"}`, "switch.hall_switch_l1", "on", nil},
		{"zigbee2mqtt/Hall switch", `{"state_l1":"ON","state_l2":"OFF"}`, "switch.hall_switch_l2", "off", nil},
		{"zigbee2mqtt/Coffee plug", `{"state":"ON","power":12.346,"energy":3}`, "sensor.coffee_plug_power", "12.35",
			map[string]any{"unit": "W", "device_class": "power"}},
		{"zigbee2mqtt/Coffee plug", `{"state":"ON","power":12.346,"energy":3}`, "sensor.coffee_plug_energy", "3", nil},
		{"zigbee2mqtt/Back door", `{"contact":true,"battery":91.6}`, "binary_sensor.back_door_contact", "off", nil},
		{"zigbee2mqtt/Back door", `{"contact":false}`, "binary_sensor.back_door_contact", "on", nil},
		{"zigbee2mqtt/Back door", `{"battery":91.6}`, "sensor.back_door_battery", "92", nil},
		{"zigbee2mqtt/Hallway motion", `{"occupancy":true,"temperature":21.5,"illuminance":30,"battery":50}`,
			"binary_sensor.hallway_motion_occupancy", "on", nil},
		{"zigbee2mqtt/Hallway motion", `{"temperature":-0.25}`, "sensor.hallway_motion_temperature", "-0.25", nil},
		{"zigbee2mqtt/Garage door", `{"state":"OPEN","position":100}`, "cover.garage_door", "open", map[string]any{"position": 100.0}},
		{"zigbee2mqtt/Garage door", `{"state":"CLOSE","position":0}`, "cover.garage_door", "closed", map[string]any{"position": 0.0}},
		{"zigbee2mqtt/Garage door", `{"position":40}`, "cover.garage_door", "open", map[string]any{"position": 40.0}},
		{"zigbee2mqtt/Garage door", `{"moving":"DOWN"}`, "cover.garage_door", "closing", nil},
		{"zigbee2mqtt/Front door", `{"state":"LOCK","battery":80}`, "lock.front_door", "locked", map[string]any{"battery": 80.0}},
		{"zigbee2mqtt/Front door", `{"state":"UNLOCK"}`, "lock.front_door", "unlocked", nil},
		{"zigbee2mqtt/Front door", `{"lock_state":"not_fully_locked"}`, "lock.front_door", "jammed", nil},
		{"zigbee2mqtt/Upstairs/Bedroom lamp", `{"state":"ON"}`, "light.upstairs_bedroom_lamp", "on", nil},
	}
	for i, c := range cases {
		send(t, z, c.topic, c.payload)
		e := mustGet(t, reg, c.id)
		if e.State != c.state {
			t.Errorf("case %d %s: state %q want %q", i, c.id, e.State, c.state)
		}
		if c.attrs != nil && !reflect.DeepEqual(e.Attributes, c.attrs) {
			t.Errorf("case %d %s: attrs %v want %v", i, c.id, e.Attributes, c.attrs)
		}
	}
}

func TestBrightnessConversion(t *testing.T) {
	for raw := 1.0; raw <= 254; raw++ {
		p := brightnessToPct(raw, 254)
		if p < 1 || p > 100 {
			t.Fatalf("raw %v -> %d", raw, p)
		}
	}
	for pct := 1.0; pct <= 100; pct++ {
		raw := pctToBrightness(pct, 254)
		if raw < 1 || raw > 254 {
			t.Fatalf("pct %v -> %d", pct, raw)
		}
		if back := brightnessToPct(float64(raw), 254); back != int(pct) {
			t.Errorf("round trip %v -> %d -> %d", pct, raw, back)
		}
	}
	if brightnessToPct(0, 254) != 0 || pctToBrightness(0, 254) != 0 || pctToBrightness(100, 254) != 254 {
		t.Error("endpoints")
	}
	for _, c := range []struct {
		mired float64
		k     int
		ok    bool
	}{{153, 6540, true}, {454, 2200, true}, {50, 20000, true}, {1000, 1000, true}, {49, 0, false}, {1001, 0, false},
		{0, 0, false}, {-5, 0, false}, {math.NaN(), 0, false}, {math.Inf(1), 0, false}, {1e308, 0, false}} {
		if k, ok := miredToKelvin(c.mired); k != c.k || ok != c.ok {
			t.Errorf("miredToKelvin(%v) = %d, %v", c.mired, k, ok)
		}
	}
	if kelvinToMired(2700, 153, 454) != 370 || kelvinToMired(10000, 153, 454) != 153 || kelvinToMired(1500, 153, 454) != 454 {
		t.Error("kelvin clamp")
	}
}

func TestZ2MAvailability(t *testing.T) {
	reg, z, _, _ := newZ2MFixture(t, nil)
	send(t, z, "zigbee2mqtt/Desk lamp/availability", "offline")
	if mustGet(t, reg, "switch.desk_lamp").Available {
		t.Error("plain offline ignored")
	}
	send(t, z, "zigbee2mqtt/Desk lamp/availability", `{"state":"online"}`)
	if !mustGet(t, reg, "switch.desk_lamp").Available {
		t.Error("JSON online ignored")
	}
	send(t, z, "zigbee2mqtt/Upstairs/Bedroom lamp/availability", `{"state":"offline"}`)
	if mustGet(t, reg, "light.upstairs_bedroom_lamp").Available {
		t.Error("availability of a name with / ignored")
	}
	send(t, z, "zigbee2mqtt/bridge/state", `{"state":"offline"}`)
	for _, e := range reg.List(Filter{}) {
		if e.Available {
			t.Errorf("%s available with bridge offline", e.ID)
		}
	}
	send(t, z, "zigbee2mqtt/bridge/state", "online")
	if !mustGet(t, reg, "switch.desk_lamp").Available || mustGet(t, reg, "light.upstairs_bedroom_lamp").Available {
		t.Error("bridge online must restore device availability, not override it")
	}
	if err := z.HandleMessage("zigbee2mqtt/bridge/state", []byte("maybe"), false); err == nil {
		t.Error("unreadable bridge state accepted")
	}
}

func TestZ2MIgnoredTopics(t *testing.T) {
	reg, z, _, _ := newZ2MFixture(t, nil)
	rec := recordBatches(t, reg)
	for _, topic := range []string{
		"zigbee2mqtt/Desk lamp/set", "zigbee2mqtt/Desk lamp/get", "zigbee2mqtt/Desk lamp/set/state",
		"zigbee2mqtt/bridge/info", "zigbee2mqtt/bridge/logging", "zigbee2mqtt/bridge/response/device/rename",
		"other/Desk lamp", "zigbee2mqtt", "zigbee2mqtt/",
	} {
		if err := z.HandleMessage(topic, []byte(`{"state":"ON"}`), false); err != nil {
			t.Errorf("%s: %v", topic, err)
		}
	}
	if n := len(rec.all()); n != 0 || mustGet(t, reg, "switch.desk_lamp").State != StateUnknown {
		t.Errorf("ignored topics changed state (%d notifications)", n)
	}
}

func TestZ2MGarbageInput(t *testing.T) {
	reg, z, _, _ := newZ2MFixture(t, nil)
	before := jsonOf(t, reg.List(Filter{}))
	huge := strings.Repeat("x", maxStatePayload+1)
	cases := []struct {
		topic, payload string
		wantErr        bool
	}{
		{"zigbee2mqtt/Desk lamp", "", true},
		{"zigbee2mqtt/Desk lamp", "not json", true},
		{"zigbee2mqtt/Desk lamp", "[1,2,3]", true},
		{"zigbee2mqtt/Desk lamp", "null", true},
		{"zigbee2mqtt/Desk lamp", `{"state":42}`, false},
		{"zigbee2mqtt/Desk lamp", `{"state":"TOGGLE"}`, false},
		{"zigbee2mqtt/Kitchen ceiling", `{"brightness":"bright","color_temp":0,"linkquality":{}}`, false},
		{"zigbee2mqtt/Kitchen ceiling", `{"color_temp":-5}`, false},
		{"zigbee2mqtt/Garage door", `{"state":["OPEN"],"position":"10","moving":7}`, false},
		{"zigbee2mqtt/Desk lamp", huge, true},
		{"zigbee2mqtt/Desk lamp/availability", "sideways", true},
		{"zigbee2mqtt/Desk lamp/availability", `{"state":`, true},
		{"zigbee2mqtt/bridge/devices", `{"not":"an array"}`, true},
		{"zigbee2mqtt/bridge/devices", `[`, true},
		{"zigbee2mqtt/Desk lamp", "{\"state\":\"ON\"\x00}", true},
	}
	for i, c := range cases {
		err := z.HandleMessage(c.topic, []byte(c.payload), false)
		if (err != nil) != c.wantErr {
			t.Errorf("case %d: err %v, want error %v", i, err, c.wantErr)
		}
	}
	if after := jsonOf(t, reg.List(Filter{})); after != before {
		t.Errorf("garbage changed the registry:\n%s\n%s", before, after)
	}
	// A device list with malformed entries keeps the good ones.
	send(t, z, "zigbee2mqtt/bridge/devices", `[
	 {"ieee_address":"0x1","friendly_name":"Good lamp","type":"Router","definition":{"exposes":[{"type":"switch","features":[{"type":"binary","name":"state","property":"state","access":7}]}]}},
	 {"ieee_address":7,"friendly_name":"Bad"},
	 {"ieee_address":"0x2","friendly_name":"Bad exposes","definition":{"exposes":"nope"}},
	 {"ieee_address":"0x3","friendly_name":"Deep","definition":{"exposes":[{"type":"light","features":[{"type":"composite","features":[{"type":"composite","features":[{"type":"composite","features":[{"type":"binary","name":"state","property":"state","access":7}]}]}]}]}]}},
	 "string", null, 12
	]`)
	if got := ids(reg.List(Filter{})); !reflect.DeepEqual(got, []string{"switch.good_lamp"}) {
		t.Errorf("after malformed list: %v", got)
	}
}

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Kitchen ceiling":              "kitchen_ceiling",
		"  Upstairs/Bedroom  ":         "upstairs_bedroom",
		"Küche--Licht!!":               "k_che_licht",
		"___":                          "",
		"A" + strings.Repeat("b", 100): "a" + strings.Repeat("b", 59),
		"0x00158d0001":                 "0x00158d0001",
	}
	for in, want := range cases {
		if got := slugify(in, maxSlugLen); got != want {
			t.Errorf("slugify(%q) = %q want %q", in, got, want)
		}
	}
	long := idBase(DomainBinarySensor, strings.Repeat("a", 60), strings.Repeat("b", 40))
	if len(long) > maxBaseIDLen || !ValidID(long) {
		t.Errorf("idBase too long or invalid: %q", long)
	}
}

func device(ieee, name string) string {
	return fmt.Sprintf(`{"ieee_address":%q,"friendly_name":%q,"type":"Router","definition":{"exposes":[{"type":"switch","features":[{"type":"binary","name":"state","property":"state","access":7}]}]}}`, ieee, name)
}

func TestZ2MSlugCollisionsAreStable(t *testing.T) {
	reg := newReg(t, RegistryOptions{})
	z, err := NewZ2M(Z2MConfig{BaseTopic: "z2m"}, reg, &fakePublisher{})
	if err != nil {
		t.Fatal(err)
	}
	// "Desk lamp" and "Desk-Lamp" both slug to desk_lamp; the lower key wins the base.
	send(t, z, "z2m/bridge/devices", "["+device("0xb", "Desk-Lamp")+","+device("0xa", "Desk lamp")+"]")
	if a, b := mustGet(t, reg, "switch.desk_lamp"), mustGet(t, reg, "switch.desk_lamp_2"); a.Device != "Desk lamp" || b.Device != "Desk-Lamp" {
		t.Fatalf("collision order: %s / %s", a.Device, b.Device)
	}
	// A third device joining, and the first one leaving, moves nobody.
	send(t, z, "z2m/bridge/devices", "["+device("0xb", "Desk-Lamp")+","+device("0x9", "desk LAMP")+"]")
	if got := mustGet(t, reg, "switch.desk_lamp_2").Device; got != "Desk-Lamp" {
		t.Errorf("existing id moved to %s", got)
	}
	if got := mustGet(t, reg, "switch.desk_lamp").Device; got != "desk LAMP" {
		t.Errorf("freed base went to %s", got)
	}
	if n := len(reg.List(Filter{})); n != 2 {
		t.Errorf("%d entities, want 2", n)
	}
}

func TestZ2MRenameAndRemove(t *testing.T) {
	reg, z, _, _ := newZ2MFixture(t, nil)
	send(t, z, "zigbee2mqtt/Desk lamp", `{"state":"ON"}`)
	rec := recordBatches(t, reg)
	rec.all() // drain the state update above
	base := len(rec.all())
	renamed := strings.Replace(devicesFixture, `"friendly_name":"Desk lamp"`, `"friendly_name":"Office lamp"`, 1)
	// and drop Garage door entirely
	start := strings.Index(renamed, `{"ieee_address":"0x00000000000000a7"`)
	end := strings.Index(renamed, `{"ieee_address":"0x00000000000000a8"`)
	renamed = renamed[:start] + renamed[end:]
	send(t, z, "zigbee2mqtt/bridge/devices", renamed)

	if _, ok := reg.Get("switch.desk_lamp"); ok {
		t.Error("old id kept after rename")
	}
	if _, ok := reg.Get("cover.garage_door"); ok {
		t.Error("removed device kept")
	}
	e := mustGet(t, reg, "switch.office_lamp")
	if e.State != "on" || e.Name != "Office lamp" {
		t.Errorf("renamed entity lost state or name: %+v", e)
	}
	batches := rec.all()[base:]
	if len(batches) != 1 {
		t.Fatalf("%d batches", len(batches))
	}
	got := map[string]string{}
	for _, c := range batches[0] {
		got[c.ID] = c.State
	}
	want := map[string]string{"switch.office_lamp": "on", "switch.desk_lamp": StateUnknown, "cover.garage_door": StateUnknown}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("notifications %v want %v", got, want)
	}
	// State now follows the new name; the old topic is ignored.
	send(t, z, "zigbee2mqtt/Office lamp", `{"state":"OFF"}`)
	send(t, z, "zigbee2mqtt/Desk lamp", `{"state":"ON"}`)
	if mustGet(t, reg, "switch.office_lamp").State != "off" {
		t.Error("state did not follow the rename")
	}
	// Re-sending the same list changes nothing.
	n := len(rec.all())
	send(t, z, "zigbee2mqtt/bridge/devices", renamed)
	if len(rec.all()) != n {
		t.Error("identical device list notified")
	}
}

func TestZ2MStateBeforeDeviceList(t *testing.T) {
	reg := newReg(t, RegistryOptions{})
	z, err := NewZ2M(Z2MConfig{}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	send(t, z, "zigbee2mqtt/Desk lamp", `{"state":"ON"}`)
	send(t, z, "zigbee2mqtt/Kitchen ceiling/availability", "offline")
	for i := 0; i < maxPending+10; i++ { // flood: bounded, oldest evicted
		send(t, z, fmt.Sprintf("zigbee2mqtt/ghost %d", i), `{"state":"ON"}`)
	}
	if len(z.pending) > maxPending || len(z.pendOrder) > maxPending {
		t.Fatalf("pending grew to %d", len(z.pending))
	}
	send(t, z, "zigbee2mqtt/Desk lamp", `{"state":"ON"}`) // re-sent after the flood
	send(t, z, "zigbee2mqtt/Kitchen ceiling/availability", "offline")
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	if e := mustGet(t, reg, "switch.desk_lamp"); e.State != "on" || e.Controllable {
		t.Errorf("pending state not applied or controllable without publisher: %+v", e)
	}
	if mustGet(t, reg, "light.kitchen_ceiling").Available {
		t.Error("pending availability not applied")
	}
	if _, ok := z.pending["Desk lamp"]; ok {
		t.Error("consumed pending entry kept")
	}
}

func TestZ2MConfig(t *testing.T) {
	reg := newReg(t, RegistryOptions{})
	if _, err := NewZ2M(Z2MConfig{BaseTopic: "z2m/#"}, reg, nil); err == nil {
		t.Error("wildcard base accepted")
	}
	z, err := NewZ2M(Z2MConfig{BaseTopic: "/home/z2m/"}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if z.Subscription() != "home/z2m/#" || z.Name() != "zigbee2mqtt" {
		t.Errorf("subscription %q name %q", z.Subscription(), z.Name())
	}
	if _, err := NewZ2M(Z2MConfig{}, reg, nil); err == nil {
		t.Error("duplicate source name accepted")
	}
}
