package ha

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"conduit/internal/entities"
)

// Final-review case: the refresh that lands after a swap must never let
// a command confirmed for device X through to lock.a, which is now device
// Y, not even while the refresh is being applied. A goroutine executes
// the confirmed command in a loop during SetRegistries; no call may reach
// the Caller. Run under -race.
func TestSwapRefreshNeverExposesOldTarget(t *testing.T) {
	for i := 0; i < 2000; i++ {
		s, reg, fc := newSource(t, nil)
		must(t, setRegs(s, []RegistryEntry{{EntityID: "lock.a", Platform: "p", UniqueID: "X"}, {EntityID: "lock.b", Platform: "p", UniqueID: "Y"}}, nil, nil))
		must(t, s.SetStates([]StateEvent{st("lock.a", "locked", nil), st("lock.b", "locked", nil)}))
		confirmed := get(t, reg, "lock.a")
		must(t, s.RegistryChanged("lock.a", "lock.b"))
		var stop atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				_ = s.Execute(context.Background(), confirmed, entities.Command{Entity: "lock.a", Action: "unlock"})
			}
		}()
		must(t, setRegs(s, []RegistryEntry{{EntityID: "lock.a", Platform: "p", UniqueID: "Y"}, {EntityID: "lock.b", Platform: "p", UniqueID: "X"}}, nil, nil))
		stop.Store(true)
		wg.Wait()
		if n := len(fc.recorded()); n != 0 {
			t.Fatalf("iteration %d: %d unlock calls reached device Y under device X's confirmation", i, n)
		}
	}
}
