package protocol

import (
	"encoding/json"
	"testing"
)

// Only "history": false asks for an answer without history; an empty
// list, true, null and an absent field leave it as it was (L4).
func TestSessionSwitch_HistoryOffOnlyForFalse(t *testing.T) {
	cases := map[string]bool{
		`{"action":"watch","history":false}`: true,
		`{"action":"watch","history":[]}`:    false,
		`{"action":"watch","history":true}`:  false,
		`{"action":"watch","history":null}`:  false,
		`{"action":"watch"}`:                 false,
		`{"action":"watch","history":[{"role":"user","content":"x","timestamp":"2026-01-01T00:00:00Z"}]}`: false,
	}
	for in, want := range cases {
		var s SessionSwitch
		if err := json.Unmarshal([]byte(in), &s); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if s.HistoryOff() != want {
			t.Fatalf("%s: HistoryOff = %v, want %v", in, s.HistoryOff(), want)
		}
	}
}
