package ha

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"conduit/internal/entities"
)

var updateGolden = flag.Bool("update-ha-golden", false, "rewrite testdata/golden.json")

// One entity of each domain, as clients receive it in entity_state. The
// file is reviewed against the wire contract's table.
func TestGoldenEntities(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, s.SetUnitSystem("°C"))
	must(t, setRegs(s,
		[]RegistryEntry{{EntityID: "light.kitchen_ceiling", UniqueID: "u-1", Name: "Kitchen ceiling", DeviceID: "d1"}},
		[]Device{{ID: "d1", Name: "Ceiling", AreaID: "kitchen"}}, []Area{{ID: "kitchen", Name: "Kitchen"}}))
	must(t, s.SetStates([]StateEvent{
		{EntityID: "light.kitchen_ceiling", State: "on", LastChanged: time.Unix(0, 0), Attributes: attrs(t,
			`{"brightness":158,"color_temp_kelvin":3000,"supported_color_modes":["color_temp"],"min_color_temp_kelvin":2000,"max_color_temp_kelvin":6500}`)},
		st("switch.desk_lamp", "off", attrs(t, `{"friendly_name":"Desk lamp"}`)),
		st("fan.attic", "on", attrs(t, `{"friendly_name":"Attic fan","percentage":50,"supported_features":1}`)),
		st("cover.garage_door", "open", attrs(t, `{"friendly_name":"Garage door","current_position":100,"supported_features":15}`)),
		st("lock.front_door", "locked", attrs(t, `{"friendly_name":"Front door","battery_level":80}`)),
		st("climate.hallway", "heat", attrs(t, `{"friendly_name":"Hallway","current_temperature":20.5,"temperature":21,"hvac_action":"heating","current_humidity":41,"min_temp":7,"max_temp":35,"hvac_modes":["off","heat"],"supported_features":385}`)),
		st("alarm_control_panel.house", "disarmed", attrs(t, `{"friendly_name":"House","supported_features":7,"code_arm_required":false}`)),
		st("sensor.water_flow", "3.5", attrs(t, `{"friendly_name":"Water flow","unit_of_measurement":"L/min","device_class":"volume_flow_rate"}`)),
		st("binary_sensor.back_door", "off", attrs(t, `{"friendly_name":"Back door","device_class":"door"}`)),
		st("scene.movie_night", "2026-01-01T09:30:00.123456+00:00", attrs(t, `{"friendly_name":"Movie night","entity_id":["light.kitchen_ceiling"],"id":"1700000000000"}`)),
		st("script.goodnight", "on", attrs(t, `{"friendly_name":"Goodnight","last_triggered":"2026-01-01T09:59:00+00:00","mode":"single","current":1}`)),
	}))
	got, err := json.MarshalIndent(reg.List(entities.Filter{}), "", "  ")
	must(t, err)
	got = append(got, '\n')
	path := filepath.Join("testdata", "golden.json")
	if *updateGolden {
		must(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	must(t, err)
	if !bytes.Equal(got, want) {
		t.Errorf("entities differ from %s (run with -update-ha-golden after checking the contract):\n%s", path, got)
	}
}
