package gateway

import (
	"strings"
	"testing"

	"conduit/internal/members"
)

func TestMemberModelChoice(t *testing.T) {
	g := newMemberModelGateway(t)
	g.config.AI.ModelAliases = map[string]string{"big": "cloud/small", "claude": "anth/claude-haiku-4-5", "off": "tools/small", "default": "testprov/llama3"}
	ana := mustMember(t, "m_ana")
	g.say("m_ana", "hi")
	session := func() string {
		s := mustContextSession(t, g.sessions, "ws_m_ana")
		return s.Context[memberModelKey]
	}
	ask := func(text string) string {
		t.Helper()
		answer, _ := g.memberModelCommand(ana, mustContextSession(t, g.sessions, "ws_m_ana"), text)
		return answer
	}

	// No list: nothing to choose, whatever they type.
	for _, text := range []string{"/model", "/model big", "/model cloud/small"} {
		if a := ask(text); strings.Contains(a, "runs on cloud") || strings.Contains(a, "You may choose") {
			t.Fatalf("%s without a list: %s", text, a)
		}
	}
	info := g.sessionInfoFor(ana, nil)
	if len(info.Models) != 0 || !info.ModelIsDefault {
		t.Fatalf("models without a list: %+v", info.Models)
	}
	for _, c := range info.Commands {
		if c.Name == "/model" {
			t.Fatal("/model offered with nothing to choose")
		}
	}

	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Models: []string{"llama3", "cloud/small", "tools/small"}})
	list := ask("/model")
	if !strings.Contains(list, "- big (cloud/small)") || !strings.Contains(list, "testprov/llama3") ||
		strings.Contains(list, "claude") || strings.Contains(list, "tools") {
		t.Fatalf("list: %s", list)
	}
	for _, no := range []string{"claude", "anth/claude-haiku-4-5", "tools/small", "off", "small", "nothing"} {
		if a := ask("/model " + no); !strings.Contains(a, "not one of the models") || session() != "" {
			t.Fatalf("%s: %s (%q)", no, a, session())
		}
	}
	if a := ask("/model BIG"); !strings.Contains(a, "runs on cloud/small now") {
		t.Fatal(a)
	}
	before := len(g.local.models())
	if res := g.say("m_ana", "again"); res.Err != nil {
		t.Fatal(res.Err)
	}
	if got := g.cloud.models(); len(got) != 1 || got[0] != "cloud/small" || len(g.local.models()) != before {
		t.Fatalf("cloud asked for %v", got)
	}
	s := mustContextSession(t, g.sessions, "ws_m_ana")
	if g.sessionAsRun(s).Context["provider"] != "cloud" || s.Context["model"] != "" {
		t.Fatalf("as run: %v", g.sessionAsRun(s).Context)
	}
	info = g.sessionInfoFor(ana, s)
	if info.ModelIsDefault || info.Provider != "cloud" || len(info.Models) != 3 || info.Models[0].Current || info.Models[0].Alias != "default" || !info.Models[1].Current {
		t.Fatalf("info: %+v", info)
	}

	// The owner takes the model back: the next turn runs on the usual one.
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Models: []string{"llama3"}})
	if res := g.say("m_ana", "and now"); res.Err != nil {
		t.Fatal(res.Err)
	}
	if len(g.cloud.models()) != 1 || len(g.local.models()) != before+1 {
		t.Fatalf("cloud %v, local %v", g.cloud.models(), g.local.models())
	}
	if info = g.sessionInfoFor(ana, mustContextSession(t, g.sessions, "ws_m_ana")); !info.ModelIsDefault || !info.Models[0].Current {
		t.Fatalf("info: %+v", info)
	}
	if a := ask("/model default"); !strings.Contains(a, "usual model") || session() != "" {
		t.Fatal(a)
	}
	if a, _ := g.memberModelCommand(mustMember(t, "m_ben"), s, "/model llama3"); strings.Contains(a, "runs on") {
		t.Fatalf("on another's session: %s", a)
	}
}
