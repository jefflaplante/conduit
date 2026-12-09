package haclient

import (
	"testing"
	"time"

	"conduit/internal/entities/ha"
)

// The transport's call deadlines are ha's table: the gateway budgets its
// commands from the same constants and classes (ha.CallClassOf).
func TestCallTimeoutsAreHAsTable(t *testing.T) {
	d := defaultTiming
	if d.callTimeout != ha.OrdinaryCallTimeout || d.slowCallTimeout != ha.SlowCallTimeout || d.sceneCallTimeout != ha.SceneCallTimeout {
		t.Fatalf("default timing %s/%s/%s differs from ha's table", d.callTimeout, d.slowCallTimeout, d.sceneCallTimeout)
	}
	for domain, want := range map[string]time.Duration{
		"light": 5 * time.Second, "switch": 5 * time.Second, "script": 5 * time.Second, "scene": 9 * time.Second,
		"lock": 20 * time.Second, "cover": 20 * time.Second, "alarm_control_panel": 20 * time.Second, "climate": 20 * time.Second,
	} {
		if got := ha.CallClassOf(domain).Timeout(d.callTimeout, d.slowCallTimeout, d.sceneCallTimeout); got != want {
			t.Errorf("%s: %s, want %s", domain, got, want)
		}
	}
}
