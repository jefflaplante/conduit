package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"conduit/internal/database"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
)

func topicAs(t *testing.T, g *Gateway, p principal.Principal, channel, user, text string) string {
	t.Helper()
	ctx := principal.With(context.Background(), p)
	if p.IsOwner() {
		ctx = withTopicOwnerAccess(ctx)
	}
	reply, ok := g.topicCommand(ctx, channel, user, text)
	if !ok {
		t.Fatalf("%q is not a topic command", text)
	}
	if strings.Contains(reply, "m_") {
		t.Fatalf("%q shows the stored form: %s", text, reply)
	}
	return reply
}

func newMemberTopicGateway(t *testing.T) (*Gateway, string) {
	t.Helper()
	gw, _ := newTestGatewayWithSessions(t)
	return gw, enableTestMembers(t, gw, "m_ana", "m_ben")
}

func sessionFor(t *testing.T, g *Gateway, p principal.Principal, channel, user string) *sessions.Session {
	t.Helper()
	s, _, err := g.resolveChatSessionFor(p, channel, user)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMemberTopicsAreTheirOwn(t *testing.T) {
	gw, _ := newMemberTopicGateway(t)
	ana, ben := mustMember(t, "m_ana"), mustMember(t, "m_ben")
	gw.topicSummarize = func(context.Context, *sessions.Session) string { return "About a secret plan" }

	topicAs(t, gw, principal.Owner, "telegram", "1", "/topic trip")
	owners := sessionFor(t, gw, principal.Owner, "telegram", "1")

	// The same name for everybody, and nobody hears that it is taken.
	keys := map[string]bool{owners.Key: true}
	for _, m := range []struct {
		p    principal.Principal
		user string
	}{{ana, "2"}, {ben, "3"}} {
		home := sessionFor(t, gw, m.p, "telegram", m.user)
		reply := topicAs(t, gw, m.p, "telegram", m.user, "/topic trip")
		if !strings.Contains(reply, "[trip] — new") || !strings.Contains(reply, "Current: [trip]") {
			t.Fatalf("%s: %s", m.p, reply)
		}
		s := sessionFor(t, gw, m.p, "telegram", m.user)
		if p, rec := sessionPrincipal(s); !rec || p != m.p || s.Key == home.Key || keys[s.Key] {
			t.Fatalf("%s is in session %s recorded for %v", m.p, s.Key, p)
		}
		keys[s.Key] = true
		if tag := gw.topicTagPrefix(s.Key, "telegram", m.user); tag != "[trip] " {
			t.Fatalf("tag %q", tag)
		}
	}

	// Ana's second topic shows in her list only, the same in her other chat.
	topicAs(t, gw, ana, "telegram", "2", "/topic surprise")
	here := sessionFor(t, gw, ana, "telegram", "2")
	if l := topicAs(t, gw, ana, "tui_principal:m_ana", "principal:m_ana", "/topic"); !strings.Contains(l, "[surprise]") || !strings.Contains(l, "Current: [home]") {
		t.Fatalf("other chat: %s", l)
	}
	topicAs(t, gw, ana, "tui_principal:m_ana", "principal:m_ana", "/topic surprise")
	if s := sessionFor(t, gw, ana, "tui_principal:m_ana", "principal:m_ana"); s.Key != here.Key {
		t.Fatal("her topic is another conversation in the terminal")
	}
	for name, who := range map[string]struct {
		p    principal.Principal
		user string
	}{"ben": {ben, "3"}, "owner": {principal.Owner, "1"}} {
		if l := topicAs(t, gw, who.p, "telegram", who.user, "/topic"); strings.Contains(l, "surprise") || strings.Count(l, "[trip]") != 2 {
			t.Fatalf("%s lists: %s", name, l)
		}
		for _, cmd := range []string{"/topic park surprise", "/topic close surprise", "/topic rename surprise x", "/topic persona surprise hi", "/topic stitch surprise trip", "/topic park m_ana/surprise"} {
			if r := topicAs(t, gw, who.p, "telegram", who.user, cmd); !strings.Contains(r, "No topic") || strings.Contains(r, "secret plan") {
				t.Fatalf("%s: %s: %s", name, cmd, r)
			}
		}
	}

	// Everything works on her own.
	for _, step := range [][2]string{
		{"/topic rename surprise party", "[surprise] → [party]"},
		{"/topic rename party trip", "already have a topic [trip]"},
		{"/topic persona party Be brief", "Persona set for [party]"},
		{"/topic stitch trip party", "Stitched [trip] → [party]"},
	} {
		if r := topicAs(t, gw, ana, "telegram", "2", step[0]); !strings.Contains(r, step[1]) {
			t.Fatalf("%s: %s", step[0], r)
		}
	}
	s := sessionFor(t, gw, ana, "telegram", "2")
	if s.Key != here.Key {
		t.Fatal("a rename moved the chat")
	}
	if p := gw.topicPromptFor(s); !strings.Contains(p, "Be brief") || !strings.Contains(p, "From topic [trip]") || strings.Contains(p, "m_ana") {
		t.Fatalf("prompt: %s", p)
	}
	topicAs(t, gw, ana, "telegram", "2", "/topic close party")
	if s := sessionFor(t, gw, ana, "telegram", "2"); isTopicSessionKey(s.Key) {
		t.Fatal("still in a closed topic")
	}
}

// A chat that pointed at someone else's topic goes home, and is not told
// the topic's name.
func TestMemberTopicPointerOfAnother(t *testing.T) {
	gw, _ := newMemberTopicGateway(t)
	ana := mustMember(t, "m_ana")
	topicAs(t, gw, principal.Owner, "telegram", "9", "/topic lawyer")
	if r := topicAs(t, gw, ana, "telegram", "9", "/topic"); strings.Contains(r, "lawyer") {
		t.Fatalf("the owner's topic shows: %s", r)
	}
	s, notice, err := gw.resolveChatSessionFor(ana, "telegram", "9")
	if err != nil || notice != "" || isTopicSessionKey(s.Key) {
		t.Fatalf("session %v, notice %q, %v", s.Key, notice, err)
	}
	if p, _ := sessionPrincipal(s); p != ana {
		t.Fatalf("recorded for %v", p)
	}
	// And the other way round.
	topicAs(t, gw, ana, "telegram", "9", "/topic diary")
	s, _, err = gw.resolveChatSessionFor(principal.Owner, "telegram", "9")
	if err != nil || isTopicSessionKey(s.Key) {
		t.Fatalf("the owner is in %s, %v", s.Key, err)
	}
}

// A topic begun in Telegram opens on the member's own connection, and on
// nobody else's.
func TestMemberTopicOverWebSocket(t *testing.T) {
	gw, _ := newMemberTopicGateway(t)
	ana := mustMember(t, "m_ana")
	topicAs(t, gw, ana, "telegram", "2", "/topic trip")
	topicSession := sessionFor(t, gw, ana, "telegram", "2")
	home := sessionFor(t, gw, ana, "telegram", "4")
	c, other := newMemberWSClient("c1", "m_ana"), newMemberWSClient("c2", "m_ben")
	if !wsCanAccessSession(c, topicSession) || wsCanAccessSession(other, topicSession) {
		t.Fatal("access to the topic's session")
	}
	if wsCanAccessSession(c, home) {
		t.Fatal("a Telegram chat of theirs that is no topic opened too")
	}
	uid := wsIdentity(c)
	gw.handleWebSocketCommandFromChat(context.Background(), c, wsChatChannel(uid), uid, "", "/topic trip")
	s, _, err := gw.resolveWSChatSession(c, wsChatChannel(uid), uid)
	if err != nil || s.Key != topicSession.Key {
		t.Fatalf("session %v, %v", s, err)
	}
	gw.handleWebSocketCommandFromChat(context.Background(), c, wsChatChannel(uid), uid, "", "/home")
	if s, _, err = gw.resolveWSChatSession(c, wsChatChannel(uid), uid); err != nil || isTopicSessionKey(s.Key) {
		t.Fatalf("not home: %v, %v", s, err)
	}
}

func TestMemberTopicsGuestLimitAndPurge(t *testing.T) {
	gw, root := newMemberTopicGateway(t)
	ana := mustMember(t, "m_ana")
	for i := 0; i < memberTopicsMax; i++ {
		if _, err := gw.topicStore().CreateOwned("m_ana/t"+strings.Repeat("x", i+1), "t", "topic_x"+strings.Repeat("y", i), memberTopicChannel, "m_ana"); err != nil {
			t.Fatal(err)
		}
	}
	if r := topicAs(t, gw, ana, "telegram", "2", "/topic more"); !strings.Contains(r, "close one first") {
		t.Fatal(r)
	}
	topicAs(t, gw, ana, "telegram", "2", "/topic close tx")
	topicAs(t, gw, ana, "telegram", "2", "/topic more")
	topicAs(t, gw, mustMember(t, "m_ben"), "telegram", "3", "/topic keep")
	topicAs(t, gw, principal.Owner, "telegram", "1", "/topic keep")

	if _, _, err := database.PurgePrincipalHome(context.Background(), gw.sessions.DB(), "m_ana"); err != nil {
		t.Fatal(err)
	}
	all, err := gw.topicStore().List()
	if err != nil || len(all) != 2 {
		t.Fatalf("left after the purge: %d, %v", len(all), err)
	}
	if p, _ := gw.topicStore().Pointer(topicChatKey("telegram", "2")); p != "" {
		t.Fatalf("pointer left: %s", p)
	}

	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour)
	if _, err := f.Add("m_gus", "Gus", members.KindGuest, time.Now(), &until); err != nil {
		t.Fatal(err)
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	gus := mustMember(t, "m_gus")
	for _, cmd := range []string{"/topic", "/topic x", "/home", "/model"} {
		if gw.memberMayRun(gus, cmd) || !gw.memberMayRun(ana, cmd) {
			t.Fatalf("%s: guest %v, member %v", cmd, gw.memberMayRun(gus, cmd), gw.memberMayRun(ana, cmd))
		}
	}
	if strings.Contains(gw.memberHelpText(gus), "/topic") || !strings.Contains(gw.memberHelpText(ana), "/topic") {
		t.Fatal("help")
	}
	if _, err := gw.topicStore().Get("m_ben/keep"); err != nil {
		t.Fatal(err)
	}
}

// The summary of a member's topic is made on their model and their bill.
func TestMemberTopicSummaryIsTheirs(t *testing.T) {
	g := newMemberModelGateway(t)
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Model: "cloud/small"})
	ana := mustMember(t, "m_ana")
	topicAs(t, g.Gateway, ana, "telegram", "2", "/topic trip")
	s := sessionFor(t, g.Gateway, ana, "telegram", "2")
	if _, err := g.sessions.AddMessage(s.Key, "user", "Find a cabin", nil); err != nil {
		t.Fatal(err)
	}
	topicAs(t, g.Gateway, ana, "telegram", "2", "/topic park trip")
	if len(g.cloud.models()) != 1 || len(g.local.models()) != 0 {
		t.Fatalf("cloud %v, local %v", g.cloud.models(), g.local.models())
	}
	if memberDaySpend(t, g.Gateway, "m_ana") == 0 {
		t.Fatal("not charged to the member")
	}
}

// In a terminal tab with its own session, /topic moves that tab, and
// parking a topic from elsewhere moves nobody.
func TestMemberTopicMovesTheTab(t *testing.T) {
	gw, _ := newMemberTopicGateway(t)
	c := newMemberWSClient("c1", "m_ana")
	uid := wsIdentity(c)
	tab, err := gw.sessions.GetOrCreatePrincipalSession(uid, wsChatChannel(uid)+"_1", "m_ana", true)
	if err != nil {
		t.Fatal(err)
	}
	key := tab.Key
	// send types text in a tab and returns the session the tab is in after.
	send := func(text string) string {
		t.Helper()
		gw.handleWebSocketCommand(context.Background(), c, &protocol.CommandMessage{SessionKey: key, Command: text})
		moved := false
		for _, raw := range frames(c) {
			var f map[string]any
			if err := json.Unmarshal([]byte(raw), &f); err != nil {
				t.Fatal(err)
			}
			switch f["type"] {
			case "session_switch":
				key, moved = f["session_key"].(string), true
			case "command_response":
				if f["session_key"] != key {
					t.Fatalf("%s answered in %v, the tab is in %s (moved %v)", text, f["session_key"], key, moved)
				}
			}
		}
		return key
	}
	if k := send("/topic"); k != tab.Key {
		t.Fatal("a list moved the tab")
	}
	trip := send("/topic trip")
	if !isTopicSessionKey(trip) {
		t.Fatalf("still in %s", trip)
	}
	key = tab.Key // another tab
	if k := send("/topic persona trip Be brief"); k != tab.Key {
		t.Fatal("persona moved another tab")
	}
	if k := send("/topic TRIP"); k != trip {
		t.Fatal("not moved to the topic the chat was in already")
	}
	if k := send("/topic park trip"); isTopicSessionKey(k) || k == tab.Key {
		t.Fatalf("after parking: %s", k)
	}
	send("/topic trip")
	key = tab.Key
	if k := send("/topic close trip"); k != tab.Key {
		t.Fatal("closing it from another tab moved that tab")
	}
	send("/topic trip")
	if k := send("/home"); isTopicSessionKey(k) {
		t.Fatal("not home")
	}
	if k := send("/topic park nothing"); isTopicSessionKey(k) {
		t.Fatal("moved by a command that failed")
	}
}
