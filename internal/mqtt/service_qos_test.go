package mqtt

import (
	"testing"

	"conduit/internal/config"
)

// Status reports the configured QoS for publishes that do not choose
// their own (surface action taps), clamped to 0-2.
func TestStatusReportsConfiguredQoS(t *testing.T) {
	for _, tc := range []struct {
		cfg  int
		want byte
	}{{0, 0}, {1, 1}, {2, 2}, {3, 0}, {-1, 0}} {
		cfg := config.DefaultMQTTConfig()
		cfg.QoS = tc.cfg
		if got := NewService(cfg).Status().QoS; got != tc.want {
			t.Errorf("qos %d: Status().QoS = %d, want %d", tc.cfg, got, tc.want)
		}
	}
}
