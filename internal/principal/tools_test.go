package principal

import (
	"context"
	"reflect"
	"testing"
)

// TestMemberToolsGolden pins the member allowlist. Changing it is a
// security decision: update the multi-user design and this list together.
func TestMemberToolsGolden(t *testing.T) {
	want := []string{"Canvas", "StatusUpdate", "WebFetch", "WebSearch", "Widget"}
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
	for _, name := range []string{"Bash", "Read", "Code", "Chain", "SessionsSpawn", "MemorySearch",
		"Brain", "Device", "Gateway", "Message", "Tts", "skill_email", "MQTT", "Home", "SomeFutureTool", ""} {
		if ana.ToolAllowed(name) {
			t.Errorf("member allowed %q", name)
		}
	}
	for _, p := range []Principal{Owner, System} {
		if !p.ToolAllowed("Bash") || !p.ToolAllowed("SomeFutureTool") {
			t.Errorf("%s lost a tool", p)
		}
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
