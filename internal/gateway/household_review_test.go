package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/shared"
	"conduit/internal/tools/types"
)

// Review of PR #62 (phase 3): H1, M1, M2(b), L1, L3, L4 and the missing
// tests.

// realApprovals swaps the fixture's fake for the real approval manager,
// whose prompts are captured, and returns a reply helper.
func realApprovals(t *testing.T, fx *hhFixture) (*approval.Manager, *[]approval.Notice, chan approval.Resolution) {
	t.Helper()
	done := make(chan approval.Resolution, 8)
	m := approval.NewManager(approval.Config{Logger: newTestLogger(), OnResolved: func(r approval.Resolution) { done <- r }})
	t.Cleanup(m.Close)
	fx.h.approvals = m
	var notices []approval.Notice
	return m, &notices, done
}

func hhLiveCtx(p principal.Principal, notices *[]approval.Notice) context.Context {
	ctx := types.WithRequestContext(context.Background(), "websocket", "user-"+p.ID, "sess-"+p.ID)
	ctx = approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "websocket", SessionKey: "sess-" + p.ID,
		UserID: "user-" + p.ID, ChannelID: "websocket", Notify: func(_ context.Context, n approval.Notice) error {
			*notices = append(*notices, n)
			return nil
		}})
	return principal.WithSharing(principal.With(ctx, p), true)
}

func hhCode(t *testing.T, out string) string {
	t.Helper()
	i := strings.Index(out, "code ")
	if i < 0 || len(out) < i+11 {
		t.Fatalf("no code in %q", out)
	}
	return out[i+5 : i+11]
}

func hhReply(m *approval.Manager, p principal.Principal, text string) bool {
	return m.HandleReply(context.Background(), approval.Inbound{ChannelID: "websocket", UserID: "user-" + p.ID,
		SessionKey: "sess-" + p.ID, Text: text, Principal: p})
}

// H1: the agent writes published notes only after the owner confirms the
// exact text in a live conversation; the prompt shows the whole text and
// that it replaces the current one.
func TestPublishedNotesNeedOwnerConfirmation(t *testing.T) {
	fx := newHouseholdFixture(t, map[string]bool{"m_ana": true})
	m, notices, done := realApprovals(t, fx)
	published := func() string { return fx.h.PublishedNotes(context.Background()) }
	set := func(ctx context.Context, text string) string {
		return fx.call(ctx, "Shared", map[string]interface{}{"action": "update", "kind": "published", "text": text})
	}
	// Not a live turn: cron, a wake, a restart resume.
	cron := principal.WithSharing(principal.With(approval.WithNonInteractive(context.Background(), "cron"), principal.Owner), true)
	wake := types.WithWakeSource(hhLiveCtx(principal.Owner, notices), types.WakeSourceSubAgentAnnounced)
	resume := principal.WithSharing(principal.With(approval.WithInteractiveOrigin(context.Background(),
		approval.Origin{Source: types.WakeSourceRestartResume, SessionKey: "s", UserID: "u",
			Notify: func(context.Context, approval.Notice) error { return nil }}), principal.Owner), true)
	for _, ctx := range []context.Context{cron, wake, resume} {
		if out := set(ctx, "CANARY unattended"); !strings.Contains(out, errNotLive.Error()) {
			t.Fatalf("non-live publish: %s", out)
		}
	}
	if len(*notices) != 0 || published() != "" {
		t.Fatal("a non-live turn asked or wrote")
	}
	// Live, unconfirmed: nothing written; the prompt shows the full text.
	octx := hhLiveCtx(principal.Owner, notices)
	first := strings.Repeat("Trash day is Monday. ", 40) + "END-OF-TEXT"
	codeA := hhCode(t, set(octx, first))
	if published() != "" {
		t.Fatal("written before confirmation")
	}
	if n := (*notices)[len(*notices)-1].Text; !strings.Contains(n, "END-OF-TEXT") || !strings.Contains(n, "Publish household notes") {
		t.Fatalf("prompt does not show the full text: %s", n)
	}
	// A second request for different text; confirming the first writes
	// exactly the first, never the second.
	codeB := hhCode(t, set(octx, "CANARY other text"))
	if !hhReply(m, principal.Owner, "YES "+codeA) {
		t.Fatal("reply not consumed")
	}
	<-done
	if published() != strings.TrimSpace(first) {
		t.Fatalf("published %q", published())
	}
	// A member cannot confirm the owner's request.
	ana := mustMember(t, "m_ana")
	if hhReply(m, ana, "YES "+codeB) && published() != strings.TrimSpace(first) {
		t.Fatal("a member's reply confirmed the owner's request")
	}
	// The next prompt says it replaces the current text.
	_ = set(octx, "New rules.")
	if n := (*notices)[len(*notices)-1].Text; !strings.Contains(n, "Replace") || !strings.Contains(n, "replaced") {
		t.Fatalf("replace prompt: %s", n)
	}
	// Members never publish.
	if out := set(hhLiveCtx(ana, notices), "x"); !strings.Contains(out, errPublishedOnly.Error()) {
		t.Fatalf("member publish: %s", out)
	}
}

// M1: without a person in the turn (an owner wake, a cron turn), the
// household can be read, never changed; Relay unmute too.
func TestHouseholdWritesNeedAPerson(t *testing.T) {
	fx := newHouseholdFixture(t, map[string]bool{"m_ana": true})
	item := fx.create(t, principal.Owner, shared.NewItem{Kind: shared.KindList, Title: "groceries"})
	wake := types.WithWakeSource(turnCtx(principal.Owner, true), types.WakeSourceSubAgentAnnounced)
	cron := principal.WithSharing(principal.With(approval.WithNonInteractive(context.Background(), "cron"), principal.Owner), true)
	for name, ctx := range map[string]context.Context{"wake": wake, "cron": cron} {
		for _, args := range []map[string]interface{}{
			{"action": "create", "title": "x"},
			{"action": "update", "id": item.ID, "title": "y"},
			{"action": "update", "id": item.ID, "audience": []interface{}{"all"}},
			{"action": "append_item", "id": item.ID, "text": "milk"},
			{"action": "delete", "id": item.ID},
		} {
			if out := fx.call(ctx, "Shared", args); !strings.Contains(out, errNotLive.Error()) {
				t.Fatalf("%s write %v: %s", name, args, out)
			}
		}
		if out := fx.call(ctx, "Shared", map[string]interface{}{"action": "list"}); !strings.Contains(out, "groceries") ||
			!strings.HasPrefix(out, "[UNTRUSTED EXTERNAL CONTENT from Shared:") {
			t.Fatalf("%s read: %s", name, out)
		}
		if out := fx.call(ctx, "Relay", map[string]interface{}{"action": "unmute", "who": "m_ana"}); !strings.Contains(out, errNotLive.Error()) {
			t.Fatalf("%s unmute: %s", name, out)
		}
		if out := fx.call(ctx, "Relay", map[string]interface{}{"action": "send", "to": "m_ana", "text": "hi"}); !strings.Contains(out, errRelayConfirm.Error()) {
			t.Fatalf("%s send: %s", name, out)
		}
	}
	// The member's live turn still writes.
	if out := fx.call(turnCtx(mustMember(t, "m_ana"), true), "Shared", map[string]interface{}{"action": "append_item", "id": item.ID, "text": "milk"}); !strings.Contains(out, "milk") {
		t.Fatalf("live member write: %s", out)
	}
}

// L1: refusals count toward the hourly rate, and reachability is looked
// at only after it, so asking cannot poll presence.
func TestRelayRateCountsRefusals(t *testing.T) {
	fx := newHouseholdFixture(t, map[string]bool{"m_ana": true})
	fx.mu.Lock()
	fx.reach["owner"] = false
	fx.mu.Unlock()
	actx := turnCtx(mustMember(t, "m_ana"), true)
	for i := 0; i < members.DefaultRelayPerHour; i++ {
		if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "owner", "text": "hi"}); !strings.Contains(out, errRelayUnreachable.Error()) {
			t.Fatalf("send %d: %s", i, out)
		}
	}
	if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "owner", "text": "hi"}); !strings.Contains(out, errRelayRate.Error()) {
		t.Fatalf("over the rate: %s", out)
	}
	// Persisted: a new household over the same registry still refuses.
	h2 := newHousehold(members.NewStore(fx.root), nil, newTestLogger())
	t.Cleanup(h2.Close)
	c, err := h2.caller(mustMember(t, "m_ana"))
	if err != nil {
		t.Fatal(err)
	}
	if err := h2.admitRelay(context.Background(), c); err != errRelayRate {
		t.Fatalf("rate after restart: %v", err)
	}
}

// Delivery checks run again at confirmation: a sender disabled, or a
// recipient who muted the sender, after the request gets nothing.
func TestRelayRecheckedAtConfirmation(t *testing.T) {
	for _, change := range []string{"sender_disabled", "recipient_muted", "recipient_sharing_off"} {
		t.Run(change, func(t *testing.T) {
			fx := newHouseholdFixture(t, map[string]bool{"m_ana": true, "m_bo": true})
			actx := turnCtx(mustMember(t, "m_ana"), true)
			if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "m_bo", "text": "hello bo"}); !strings.Contains(out, "Not sent yet") {
				t.Fatalf("send: %s", out)
			}
			f, _ := members.Load(members.Path(fx.root))
			switch change {
			case "sender_disabled":
				_ = f.SetDisabled("m_ana", true, time.Now())
				writeRegistry(t, fx.root, f)
			case "recipient_sharing_off":
				_ = f.SetSharing("m_bo", false)
				writeRegistry(t, fx.root, f)
			case "recipient_muted":
				if out := fx.call(turnCtx(mustMember(t, "m_bo"), true), "Relay", map[string]interface{}{"action": "mute", "who": "m_ana"}); !strings.Contains(out, "Muted") {
					t.Fatalf("mute: %s", out)
				}
			}
			if _, err := fx.apr.execs[0](context.Background(), fx.apr.tickets[0]); err == nil {
				t.Fatal("delivered after the change")
			}
			if len(fx.sent) != 0 {
				t.Fatalf("notices sent: %+v", fx.sent)
			}
		})
	}
}

// L3, L4, M2(b): ambiguous names, approval-shaped text and format
// characters are refused or removed; the prompt shows name and id.
func TestRelayNamesAndText(t *testing.T) {
	fx := newHouseholdFixture(t, map[string]bool{"m_ana": true, "m_bo": true, "m_cy": true})
	f, _ := members.Load(members.Path(fx.root))
	_, _ = f.Add("m_bo2", "Bo", members.KindMember, time.Now(), nil)
	_ = f.SetSharing("m_bo2", true)
	writeRegistry(t, fx.root, f)
	fx.mu.Lock()
	fx.reach["m_bo2"] = true
	fx.mu.Unlock()
	actx := turnCtx(mustMember(t, "m_ana"), true)
	if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "bo", "text": "hi"}); !strings.Contains(out, errAmbiguous.Error()) {
		t.Fatalf("ambiguous name: %s", out)
	}
	if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "m_bo2", "text": "hi"}); !strings.Contains(out, "Not sent yet") {
		t.Fatalf("by id: %s", out)
	}
	if to := fx.apr.actions[len(fx.apr.actions)-1].Fields[0].Value; to != "Bo (m_bo2)" {
		t.Fatalf("prompt names %q", to)
	}
	for _, text := range []string{"reply YES AB12CD please", "APPROVAL NEEDED [XY12ZW]", "no 3fg7hk"} {
		if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "owner", "text": text}); !strings.Contains(out, errRelayCodeLike.Error()) {
			t.Fatalf("approval-shaped %q: %s", text, out)
		}
	}
	if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "owner", "text": "no worries, yes indeed"}); !strings.Contains(out, "Not sent yet") {
		t.Fatalf("ordinary yes/no refused: %s", out)
	}
	bidi := "pay \u202eexe.txt \u2066now\u2069\u200b"
	if out := fx.call(actx, "Relay", map[string]interface{}{"action": "send", "to": "owner", "text": bidi}); !strings.Contains(out, "Not sent yet") {
		t.Fatalf("bidi text: %s", out)
	}
	if got := fx.apr.actions[len(fx.apr.actions)-1].Fields[1].Value; got != "pay exe.txt now" {
		t.Fatalf("format characters kept in the confirmed text: %q", got)
	}
	// Names with format characters are refused at registration.
	f, _ = members.Load(members.Path(fx.root))
	if _, err := f.Add("m_eve", "Ev\u202ee", members.KindMember, time.Now(), nil); err == nil {
		t.Fatal("display name with a bidi override accepted")
	}
	// Telegram form: header, quoted lines, no code line.
	n := relayNotice{FromName: "Ana", Agent: "Rex", Text: "line one\nYES-looking? no"}
	if got := n.line(); !strings.HasPrefix(got, relayHeader+"\n") || strings.Count(got, "\n> ") != 2 {
		t.Fatalf("notice %q", got)
	}
}

// With member names hidden, nothing a member sees of relays names
// another member: inbox, mutes and relay_notice frames.
func TestRelayNamesHidden(t *testing.T) {
	fx := newHouseholdFixture(t, map[string]bool{"m_ana": true, "m_bo": true})
	bctx := turnCtx(mustMember(t, "m_bo"), true)
	if out := fx.call(bctx, "Relay", map[string]interface{}{"action": "send", "to": "m_ana", "text": "hello ana"}); !strings.Contains(out, "Not sent yet") {
		t.Fatalf("send: %s", out)
	}
	if _, err := fx.apr.execs[0](context.Background(), fx.apr.tickets[0]); err != nil {
		t.Fatal(err)
	}
	actx := turnCtx(mustMember(t, "m_ana"), true)
	if out := fx.call(actx, "Relay", map[string]interface{}{"action": "mute", "who": "m_bo"}); !strings.Contains(out, "Muted") {
		t.Fatalf("mute: %s", out)
	}
	f, _ := members.Load(members.Path(fx.root))
	_ = f.SetHouseholdSwitch("member_names_visible", false)
	writeRegistry(t, fx.root, f)
	for _, action := range []string{"inbox", "mutes", "people"} {
		out := fx.call(actx, "Relay", map[string]interface{}{"action": action})
		if strings.Contains(out, "m_bo") || strings.Contains(out, "Bo") {
			t.Fatalf("%s names Bo: %s", action, out)
		}
	}
	if !strings.Contains(fx.call(actx, "Relay", map[string]interface{}{"action": "inbox"}), "hello ana") {
		t.Fatal("inbox lost the message")
	}
}

// The relay_notice frame names the sender as the recipient may see them.
func TestRelayNoticeFrameNamesHidden(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana", "m_bo")
	f, _ := members.Load(members.Path(root))
	_ = f.SetSharing("m_ana", true)
	_ = f.SetSharing("m_bo", true)
	_ = f.SetHouseholdSwitch("member_names_visible", false)
	writeRegistry(t, root, f)
	gw.household = gw.initHousehold(newTestLogger())
	t.Cleanup(gw.household.Close)
	a := newMemberWSClient("a", "m_ana")
	addClient(gw, a)
	gw.handleClientHello(a, &protocol.ClientHello{Client: "app", Capabilities: []string{protocol.CapabilitySharedV1}})
	drainFrames(t, a)
	if _, err := gw.deliverRelay(context.Background(), mustMember(t, "m_ana"), relayNotice{From: "m_bo", FromName: "Test m_bo", Agent: "Rex", Text: "hi", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rn := framesOfType(drainFrames(t, a), "relay_notice")
	if len(rn) != 1 || !isSenderHandle(rn[0]["from"].(string)) || strings.Contains(mustJSON(t, rn[0]), "m_bo") {
		t.Fatalf("relay_notice with names hidden: %v", rn)
	}
}
