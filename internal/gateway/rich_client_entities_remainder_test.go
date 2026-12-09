package gateway

import (
	"encoding/json"
	"slices"
	"testing"

	"conduit/internal/entities"
)

// The rest of an oversized snapshot advances on every tick, even when
// each tick's own changes would nearly fill a frame by themselves: the
// rest goes first, the changes take what room is left, and the changes
// that do not fit follow on later ticks. No frame exceeds the cap.
func TestEntityRemainderAdvancesBesideBusyTicks(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c) // the client holds a complete snapshot
	p := eh.h.push

	restIDs := []string{"sensor.water_flow", "switch.desk_lamp"}
	changed := eh.h.reg.Snapshot([]string{"alarm_control_panel.house", "cover.garage_door", "light.kitchen_ceiling", "lock.front_door"})
	used, _ := p.size(changed)
	p.maxBytes = frameOverhead + used + 8 // the changes alone nearly fill a frame

	p.mu.Lock()
	ec := p.clients[c.ID]
	p.mu.Unlock()
	ec.remainder = append([]string(nil), restIDs...)

	pending := map[string]entities.Entity{}
	for _, e := range changed {
		pending[e.ID] = e
	}
	got := map[string]bool{}
	for tick := 0; tick < 12; tick++ {
		if len(ec.remainder) == 0 {
			break
		}
		first := ec.remainder[0]
		p.serve(entityWork{ec: ec}, pending)
		select {
		case data := <-c.Send:
			if len(data) > p.maxBytes {
				t.Fatalf("tick %d: frame of %d bytes over the cap %d", tick, len(data), p.maxBytes)
			}
			var m map[string]interface{}
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			ids := frameEntities(m)
			if ids[first] == nil {
				t.Fatalf("tick %d: the first of the rest (%s) is not in the frame: %v", tick, first, frameIDs(m))
			}
			for id := range ids {
				got[id] = true
			}
		default:
			t.Fatalf("tick %d: no frame", tick)
		}
		if ec.stale {
			t.Fatalf("tick %d: marked stale", tick)
		}
		if slices.Contains(restIDs, first) && slices.Contains(ec.remainder, first) {
			t.Fatalf("tick %d: %s was sent but is still owed: %v", tick, first, ec.remainder)
		}
	}
	for _, id := range restIDs {
		if !got[id] {
			t.Errorf("%s from the rest never arrived", id)
		}
	}
}
