package ha

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"conduit/internal/entities"
)

// State events, registry refreshes, dumps, connection changes and Execute
// at once; run with -race.
func TestConcurrency(t *testing.T) {
	s, reg, _ := commandFixture(t)
	cancel := reg.Subscribe(func(entities.Change) {})
	defer cancel()
	var wg sync.WaitGroup
	run := func(n int, f func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				f(i)
			}
		}()
	}
	run(300, func(i int) {
		_ = s.HandleState(st("light.kitchen_ceiling", []string{"on", "off", "unavailable"}[i%3],
			map[string]any{"brightness": float64(i % 256), "supported_color_modes": []any{"brightness"}}))
		_ = s.HandleState(st(fmt.Sprintf("switch.s%d", i%20), "on", nil))
		if i%7 == 0 {
			_ = s.HandleState(StateEvent{EntityID: fmt.Sprintf("switch.s%d", i%20), Removed: true})
		}
	})
	run(100, func(i int) {
		_ = s.RegistryChanged("light.kitchen_ceiling")
		_ = s.HandleStates([]StateEvent{st("switch.desk_lamp", "off", nil), st(fmt.Sprintf("fan.f%d", i%5), "on", nil)})
		if i%10 == 0 {
			_ = s.RegistryChanged()
		}
	})
	run(50, func(i int) {
		_ = setRegs(s, []RegistryEntry{{EntityID: "light.kitchen_ceiling", UniqueID: fmt.Sprintf("u%d", i%2)}}, nil, nil)
	})
	run(30, func(i int) {
		_ = s.SetConnected(i%2 == 0)
		_ = s.SetStates([]StateEvent{st("light.kitchen_ceiling", "on", nil), st("switch.desk_lamp", "on", nil)})
		_ = s.SetUnitSystem([]string{"°C", "°F"}[i%2])
	})
	run(300, func(i int) {
		for _, id := range []string{"light.kitchen_ceiling", "switch.desk_lamp"} {
			if e, ok := reg.Get(id); ok {
				_ = s.Execute(context.Background(), e, entities.Command{Entity: id, Action: "turn_on"})
			}
		}
		_ = s.Stats()
		_ = s.ZigbeeIEEE()
		_ = s.Live()
		_ = s.LastEvent()
	})
	wg.Wait()
}
