package entities

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// TestConcurrentUse runs message handling, commands, subscriptions and
// reads at once; run with -race. It also checks that a subscriber may read
// the registry and run a command from inside its callback.
func TestConcurrentUse(t *testing.T) {
	reg, z, pub, _ := newZ2MFixture(t, nil)
	cmd := NewCommander(reg, CommanderOptions{})
	var notified atomic.Int64
	cancel := reg.Subscribe(func(ch Change) {
		changed := ch.Entities
		notified.Add(int64(len(changed)))
		for _, e := range changed {
			reg.Get(e.ID)
		}
		if len(changed) > 0 && changed[0].ID == "switch.desk_lamp" {
			if hall, ok := reg.Get("switch.hall_switch_l1"); ok {
				cmd.Do(context.Background(), Request{Origin: OriginAgent, Identity: hall.Identity, Command: Command{Entity: hall.ID, Action: ActionTurnOn}})
			}
		}
	})
	defer cancel()

	var wg sync.WaitGroup
	const n = 200
	wg.Add(5)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			state := []string{"ON", "OFF"}[i%2]
			_ = z.HandleMessage("zigbee2mqtt/Desk lamp", []byte(fmt.Sprintf(`{"state":%q,"linkquality":%d}`, state, i)), false)
			_ = z.HandleMessage("zigbee2mqtt/Kitchen ceiling", []byte(fmt.Sprintf(`{"brightness":%d}`, i%255)), false)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n/10; i++ {
			_ = z.HandleMessage("zigbee2mqtt/bridge/devices", []byte(devicesFixture), true)
			_ = z.HandleMessage("zigbee2mqtt/bridge/state", []byte([]string{"online", "offline"}[i%2]), false)
		}
		_ = z.HandleMessage("zigbee2mqtt/bridge/state", []byte("online"), false)
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			cmd.Do(context.Background(), Request{Origin: OriginTap, Conn: "c", Shown: shownAll,
				Command: Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn, Value: map[string]any{"brightness": float64(i%100 + 1)}}})
			cmd.Do(context.Background(), Request{Origin: OriginTap, Conn: "c", Shown: shownAll,
				Command: Command{Entity: "cover.garage_door", Action: ActionOpen}})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			c := reg.Subscribe(func(Change) {})
			reg.List(Filter{})
			reg.Snapshot([]string{"light.kitchen_ceiling", "lock.front_door", "sensor.none"})
			c()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n/10; i++ {
			p, _ := NewPolicy(ControlConfig{Allow: []string{"lock.front_door"}})
			if i%2 == 0 {
				p = nil
			}
			reg.SetPolicy(p)
		}
	}()
	wg.Wait()
	if notified.Load() == 0 || pub.count() == 0 {
		t.Errorf("notified %d, published %d", notified.Load(), pub.count())
	}
}
