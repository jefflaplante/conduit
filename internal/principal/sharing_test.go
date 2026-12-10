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
	for _, n := range []string{"Shared", "Relay", "shared", " relay "} {
		if !IsSharingTool(n) {
			t.Errorf("%q is not a sharing tool", n)
		}
		for _, p := range []Principal{ana, Owner} {
			pctx := With(off, p)
			if ToolAllowedIn(pctx, p, n) || ToolAllowedIn(WithSharing(pctx, false), p, n) {
				t.Errorf("%s allowed %q with sharing off", p, n)
			}
			if !ToolAllowedIn(WithSharing(pctx, true), p, n) {
				t.Errorf("%s refused %q with sharing on", p, n)
			}
		}
		if System.ToolAllowed(n) || ToolAllowedIn(WithSharing(off, true), System, n) {
			t.Errorf("system allowed %q", n)
		}
	}
	// The switch belongs to the principal it was set for: the owner's
	// switch does not apply to a member (work on a member's session), nor
	// a member's to another member or the owner.
	bo, _ := Member("m_bo")
	ownerOn := WithSharing(With(off, Owner), true)
	anaOn := WithSharing(With(off, ana), true)
	if ToolAllowedIn(ownerOn, ana, "Shared") || ToolAllowedIn(anaOn, bo, "Shared") || ToolAllowedIn(anaOn, Owner, "Shared") {
		t.Error("a sharing switch applied to another principal")
	}
	if ToolAllowedIn(WithSharing(off, true), Owner, "Shared") {
		t.Error("a switch set without a principal applied to the owner")
	}
	on := anaOn
	// Sharing and memory are separate switches.
	if !ToolAllowedIn(on, ana, "Shared") || ToolAllowedIn(on, ana, "Notes") {
		t.Error("sharing switch changed the memory tools")
	}
	if ToolAllowedIn(WithMemory(With(off, ana), true), ana, "Shared") {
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
