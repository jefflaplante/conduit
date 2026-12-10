package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// IncomingMessage.Principal is set only by an in-process channel adapter:
// no wire form can carry or set it.
func TestIncomingMessagePrincipalIsNotOnTheWire(t *testing.T) {
	var m IncomingMessage
	if err := json.Unmarshal([]byte(`{"text":"hi","principal":"owner","Principal":"owner"}`), &m); err != nil {
		t.Fatal(err)
	}
	if m.Principal != "" {
		t.Fatalf("decoded principal %q from JSON", m.Principal)
	}
	b, err := json.Marshal(IncomingMessage{Text: "hi", Principal: "m_rex"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "principal") || strings.Contains(string(b), "m_rex") {
		t.Fatalf("encoded principal: %s", b)
	}
}
