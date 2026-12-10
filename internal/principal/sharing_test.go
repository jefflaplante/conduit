package principal

import (
	"context"
	"testing"
)

// Phase 3: the household tools need the turn's sharing switch, for the
// owner and for members alike, and the system never has them.
func TestToolAllowedIn_Sharing(t *testing.T) {
	ana, _ := Member("m_ana")
	off := context.Background()
	on := WithSharing(off, true)
	for _, n := range []string{"Shared", "Relay", "shared", " relay "} {
		if !IsSharingTool(n) {
			t.Errorf("%q is not a sharing tool", n)
		}
		for _, p := range []Principal{ana, Owner} {
			if ToolAllowedIn(off, p, n) || ToolAllowedIn(WithSharing(off, false), p, n) {
				t.Errorf("%s allowed %q with sharing off", p, n)
			}
			if !ToolAllowedIn(on, p, n) {
				t.Errorf("%s refused %q with sharing on", p, n)
			}
		}
		if System.ToolAllowed(n) || ToolAllowedIn(on, System, n) {
			t.Errorf("system allowed %q", n)
		}
	}
	// Sharing and memory are separate switches.
	if !ToolAllowedIn(on, ana, "Shared") || ToolAllowedIn(on, ana, "Notes") {
		t.Error("sharing switch changed the memory tools")
	}
	if ToolAllowedIn(WithMemory(off, true), ana, "Shared") {
		t.Error("memory switch turned sharing on")
	}
	// The owner's other tools do not depend on the switch.
	for _, n := range []string{"Bash", "Brain", "SomeFutureTool"} {
		if !ToolAllowedIn(off, Owner, n) || !ToolAllowedIn(off, System, n) {
			t.Errorf("%q lost without sharing", n)
		}
	}
	if IsSharingTool("Notes") || IsSharingTool("Message") || IsSharingTool("") {
		t.Error("non-household tool counted as sharing")
	}
}
