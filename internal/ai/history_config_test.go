package ai

import (
	"testing"

	"conduit/internal/config"
)

// A config file without agent.history parses to a zero HistoryConfig, and
// the gateway always hands the router a pointer to it. Zero fields must
// take their defaults, or the model is sent no history.
func TestGetHistoryConfigFillsZeroFields(t *testing.T) {
	def := config.DefaultHistoryConfig()

	r := &Router{}
	if got := r.getHistoryConfig(); got != def {
		t.Fatalf("nil config: got %+v, want defaults %+v", got, def)
	}

	r.SetHistoryConfig(&config.HistoryConfig{})
	if got := r.getHistoryConfig(); got != def {
		t.Fatalf("zero config: got %+v, want defaults %+v", got, def)
	}

	r.SetHistoryConfig(&config.HistoryConfig{MaxTokens: 5000, LowWaterFraction: 0.5})
	got := r.getHistoryConfig()
	if got.MaxTokens != 5000 || got.LowWaterFraction != 0.5 {
		t.Fatalf("set fields changed: %+v", got)
	}
	if got.MinMessages != def.MinMessages || got.MaxMessages != def.MaxMessages || got.CharsPerToken != def.CharsPerToken {
		t.Fatalf("unset fields not defaulted: %+v", got)
	}
}
