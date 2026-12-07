package gateway

import "testing"

func TestToolEventArgsAreJSON(t *testing.T) {
	if got := toolEventArgs(nil); got != "" {
		t.Errorf("no args = %q", got)
	}
	got := toolEventArgs(map[string]interface{}{"action": "set", "n": 2})
	if got != `{"action":"set","n":2}` {
		t.Errorf("args = %s", got)
	}
	// A value JSON cannot encode still produces something readable.
	if got := toolEventArgs(map[string]interface{}{"f": func() {}}); got == "" {
		t.Error("unencodable args produced nothing")
	}
}
