package ha

import (
	"testing"
	"time"
)

// The per-domain call budgets: haclient's deadlines and the gateway's
// command budgets both read this table.
func TestCallClassTable(t *testing.T) {
	for domain, want := range map[string]time.Duration{
		"light": 5 * time.Second, "switch": 5 * time.Second, "fan": 5 * time.Second, "script": 5 * time.Second,
		"sensor": 5 * time.Second, "scene": 9 * time.Second, "lock": 20 * time.Second, "cover": 20 * time.Second,
		"alarm_control_panel": 20 * time.Second, "climate": 20 * time.Second,
	} {
		if got := CallClassOf(domain).Timeout(OrdinaryCallTimeout, SlowCallTimeout, SceneCallTimeout); got != want {
			t.Errorf("%s: %s, want %s", domain, got, want)
		}
	}
	if SceneCallTimeout >= 10*time.Second {
		t.Error("a scene's budget must stay under the client's 10 s busy release")
	}
	if CallClassOf("scene").Timeout(1, 2, 3) != 3 || CallClassOf("lock").Timeout(1, 2, 3) != 2 || CallClassOf("light").Timeout(1, 2, 3) != 1 {
		t.Error("Timeout does not use the given budgets")
	}
}
