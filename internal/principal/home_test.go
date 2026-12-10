package principal

import (
	"context"
	"testing"
)

// Phase 4: a member's Home tool needs the member's home switch, bound to
// that member; the owner's and the system's Home tool do not depend on it.
func TestToolAllowedIn_Home(t *testing.T) {
	ana, _ := Member("m_ana")
	bo, _ := Member("m_bo")
	off := context.Background()
	for _, n := range []string{"Home", "home", " HOME "} {
		if !IsHomeTool(n) {
			t.Errorf("%q is not a home tool", n)
		}
		actx := With(off, ana)
		if ToolAllowedIn(actx, ana, n) || ToolAllowedIn(WithHome(actx, false), ana, n) {
			t.Errorf("member allowed %q with home off", n)
		}
		if !ToolAllowedIn(WithHome(actx, true), ana, n) {
			t.Errorf("member refused %q with home on", n)
		}
		if !ToolAllowedIn(off, Owner, n) || !ToolAllowedIn(off, System, n) {
			t.Errorf("owner or system lost %q", n)
		}
	}
	anaOn := WithHome(With(off, ana), true)
	ownerOn := WithHome(With(off, Owner), true)
	if ToolAllowedIn(anaOn, bo, "Home") || ToolAllowedIn(ownerOn, ana, "Home") {
		t.Error("a home switch applied to another principal")
	}
	if HomeEnabled(ownerOn, Owner) || HomeEnabled(WithHome(off, true), System) {
		t.Error("the owner or the system has a member home")
	}
	if HomeEnabled(nil, ana) { //nolint:staticcheck // nil context is the point
		t.Error("nil context has home")
	}
	// Home, memory and sharing are separate switches.
	if ToolAllowedIn(anaOn, ana, "Notes") || ToolAllowedIn(anaOn, ana, "Shared") {
		t.Error("home switch turned memory or sharing on")
	}
	if ToolAllowedIn(WithSharing(WithMemory(With(off, ana), true), true), ana, "Home") {
		t.Error("memory or sharing turned home on")
	}
	// Widget is not a home tool: the dock stays without the switch.
	if IsHomeTool("Widget") || !ToolAllowedIn(With(off, ana), ana, "Widget") {
		t.Error("Widget depends on the home switch")
	}
}
