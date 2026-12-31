package principal

import (
	"context"
	"reflect"
	"testing"
)

// TestMemberToolsGolden pins the member allowlist. Changing it is a
// security decision: update the multi-user design and this list together.
func TestMemberToolsGolden(t *testing.T) {
	want := []string{"Brain", "Canvas", "Home", "Image", "MemorySearch", "Notes", "Relay", "Reminders", "Shared", "Skill", "StatusUpdate", "WebFetch", "WebSearch", "Widget"}
	if got := MemberTools(); !reflect.DeepEqual(got, want) {
		t.Fatalf("MemberTools = %v, want %v", got, want)
	}
}

func TestToolAllowed(t *testing.T) {
	ana, _ := Member("m_ana")
	for _, name := range []string{"WebSearch", "websearch", "web_search", " WebFetch "} {
		if !ana.ToolAllowed(name) {
			t.Errorf("member denied %q", name)
		}
	}
	// Default deny: anything not listed, including a tool that does not
	// exist yet.
	for _, name := range []string{"Bash", "Read", "Code", "Chain", "SessionsSpawn", "Find", "Facts",
		"Device", "Gateway", "Message", "Tts", "skill_email", "MQTT", "SomeFutureTool", ""} {
		if ana.ToolAllowed(name) {
			t.Errorf("member allowed %q", name)
		}
	}
	// Home is on the list but needs the member's home switch (phase 4).
	if ToolAllowedIn(With(context.Background(), ana), ana, "Home") {
		t.Error("member allowed Home without the home switch")
	}
	for _, p := range []Principal{Owner, System} {
		if !p.ToolAllowed("Bash") || !p.ToolAllowed("SomeFutureTool") || !p.ToolAllowed("Brain") {
			t.Errorf("%s lost a tool", p)
		}
		// Member-only tools are hidden from everyone else.
		for _, n := range []string{"Notes", "notes", " NOTES "} {
			if p.ToolAllowed(n) {
				t.Errorf("%s allowed member-only %q", p, n)
			}
		}
	}
	for _, n := range []string{"Notes", "notes"} {
		if !ana.ToolAllowed(n) || !MemberOnly(n) {
			t.Errorf("member-only %q", n)
		}
	}
	if MemberOnly("Brain") || MemberOnly("MemorySearch") {
		t.Error("Brain and MemorySearch are shared tool names, not member-only")
	}
	if (Principal{}).ToolAllowed("WebSearch") || (Principal{ID: "x", Kind: KindMember}).ToolAllowed("WebSearch") {
		t.Error("invalid principal allowed a tool")
	}
}

func TestEffective(t *testing.T) {
	ana, _ := Member("m_ana")
	bo, _ := Member("m_bo")
	cases := []struct {
		ctx      context.Context
		recorded string
		want     Principal
	}{
		{context.Background(), "", System},
		{context.Background(), "owner", System},
		{context.Background(), "m_ana", ana},
		{With(context.Background(), Owner), "", Owner},
		{With(context.Background(), Owner), "m_ana", ana},
		{With(context.Background(), ana), "owner", ana},
		{With(context.Background(), bo), "m_ana", bo},
		{With(context.Background(), Owner), "garbage", Owner},
	}
	for i, c := range cases {
		if got := Effective(c.ctx, c.recorded); got != c.want {
			t.Errorf("case %d: Effective = %v, want %v", i, got, c.want)
		}
	}
}

// Review M1: a member's memory tools need memory on for the turn; without
// the switch on the context they are refused.
func TestToolAllowedIn_Memory(t *testing.T) {
	ana, _ := Member("m_ana")
	off := With(context.Background(), ana)
	on := WithMemory(off, true)
	for _, n := range []string{"Notes", "Brain", "MemorySearch", "memory_search"} {
		if ToolAllowedIn(off, ana, n) || ToolAllowedIn(WithMemory(off, false), ana, n) {
			t.Errorf("%s allowed with memory off", n)
		}
		if !ToolAllowedIn(on, ana, n) {
			t.Errorf("%s refused with memory on", n)
		}
	}
	if !ToolAllowedIn(off, ana, "WebSearch") {
		t.Error("non-memory tool refused")
	}
	// Review L7: the switch is bound to the member it was set for.
	bo, _ := Member("m_bo")
	if ToolAllowedIn(on, bo, "Notes") || ToolAllowedIn(WithMemory(context.Background(), true), ana, "Notes") {
		t.Error("a memory switch applied to another principal")
	}
	if !ToolAllowedIn(off, Owner, "Brain") || ToolAllowedIn(on, Owner, "Notes") {
		t.Error("owner memory tools changed")
	}
}
