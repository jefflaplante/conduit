package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/fts"
	"conduit/internal/members"
	"conduit/internal/middleware"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// Multi-user design, phase 1: locked-down member chat.

// enableTestMembers gives gw a members registry under a temp data dir with
// the given members, and prices the test router's default model (members
// may only use priced models). It returns the data dir.
func enableTestMembers(t *testing.T, gw *Gateway, ids ...string) string {
	t.Helper()
	root := t.TempDir()
	f := &members.File{}
	for _, id := range ids {
		if _, err := f.Add(id, "Test "+id, members.KindMember, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	gw.members = members.NewStore(root)
	gw.memberAudit = members.NewAuditor(filepath.Join(root, "logs"))
	if gw.ai != nil {
		gw.ai.SetPricingResolver(ai.NewPricingResolver(map[string]config.PricingOverride{
			"llama3": {InputPerMToken: 1, OutputPerMToken: 1},
		}))
	}
	return root
}

// setMemberDisabled rewrites the registry with id disabled (as `conduit
// member disable` in another process would) and bumps its mtime.
func setMemberDisabled(t *testing.T, root, id string) {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetDisabled(id, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(members.Path(root), future, future)
}

func newMemberWSClient(id, member string) *Client {
	p, _ := principal.Member(member)
	return &Client{ID: id, Role: member, UserID: memberUserPrefix + member, principal: p, Send: make(chan []byte, 64)}
}

func auditEvents(t *testing.T, root, id string) []members.Event {
	t.Helper()
	evs, err := members.ReadAudit(filepath.Join(root, "logs", members.AuditFile), id)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func hasEvent(evs []members.Event, name string) bool {
	for _, e := range evs {
		if e.Event == name {
			return true
		}
	}
	return false
}

func TestMemberTurn_AdmittedAuditedThenRefusedWhenDisabled(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	root := enableTestMembers(t, gw, "m_ana")
	c := newMemberWSClient("c-ana", "m_ana")

	gw.handleWebSocketChat(context.Background(), c, &protocol.ChatMessage{Text: "hello"})
	got := p.last(t)
	if got.p.ID != "m_ana" || got.ownerTurn {
		t.Fatalf("member turn = %+v", got)
	}
	if got.source != "websocket" {
		t.Fatalf("member turn is not a live (interactive) turn: %+v", got)
	}
	sess, err := store.GetSession(got.session)
	if err != nil {
		t.Fatal(err)
	}
	if sess.UserID != "principal:m_ana" || sess.Context[sessions.ContextPrincipal] != "m_ana" {
		t.Fatalf("member session user %q principal %q", sess.UserID, sess.Context[sessions.ContextPrincipal])
	}
	evs := auditEvents(t, root, "m_ana")
	if !hasEvent(evs, members.EventTurnStart) || !hasEvent(evs, members.EventTurnEnd) {
		t.Fatalf("audit = %+v", evs)
	}

	calls := len(p.calls())
	setMemberDisabled(t, root, "m_ana")
	gw.handleWebSocketChat(context.Background(), c, &protocol.ChatMessage{Text: "again"})
	if len(p.calls()) != calls {
		t.Fatal("a disabled member's turn reached the model")
	}
	if !hasEvent(auditEvents(t, root, "m_ana"), members.EventTurnRefused) {
		t.Fatal("the refusal was not audited")
	}
	if !gw.wsMemberGone(c) {
		t.Fatal("a disabled member's connection was kept")
	}
}

func TestMemberTurn_UnregisteredMemberRefusedEverywhere(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	enableTestMembers(t, gw) // registry with nobody in it
	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{
		ChannelID: "telegram", UserID: "301", Text: "hello", Principal: "m_ghost",
	})
	if _, err := store.GetLatestSession("301", "telegram"); err == nil {
		t.Fatal("a session was created for an unregistered member's message")
	}
	gw.handleWebSocketChat(context.Background(), newMemberWSClient("c", "m_ghost"), &protocol.ChatMessage{Text: "hi"})
	if n := len(p.calls()); n != 0 {
		t.Fatalf("%d turns reached the model", n)
	}
	if _, refused := gw.wsConnectPrincipal("m_ghost", "tok", map[string]string{"role": "member", "principal": "m_ghost"}); !refused {
		t.Fatal("an unregistered member's token connected")
	}
	if _, refused := gw.wsConnectPrincipal("x", "tok", map[string]string{"role": "member"}); !refused {
		t.Fatal("a member token without a principal connected")
	}
	if p, refused := gw.wsConnectPrincipal("x", "tok", map[string]string{"role": "owner"}); refused || !p.IsOwner() {
		t.Fatal("an owner token was refused")
	}
}

// No turn crosses between a member's session and anyone else's: not the
// owner's, not a wake that names another principal.
func TestMemberSession_ForeignTurnsRefused(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	enableTestMembers(t, gw, "m_ana", "m_bo")
	ana := mustSession(t, store, "ws_ana", "principal:m_ana", "websocket")
	if _, err := store.StampSessionPrincipal(ana.Key, "m_ana"); err != nil {
		t.Fatal(err)
	}
	bo, _ := principal.Member("m_bo")
	for _, who := range []principal.Principal{principal.Owner, bo} {
		gw.turns().Run(context.Background(), TurnRequest{Session: ana, Text: "hi", Principal: who,
			Origin: &approval.Origin{Source: "websocket"}}, discardTurnSink{})
	}
	if n := len(p.calls()); n != 0 {
		t.Fatalf("%d foreign turns ran in a member's session", n)
	}
	// A member never runs in the owner's session either.
	own := mustSession(t, store, "telegram_owner", "42", "telegram")
	if _, err := store.StampSessionPrincipal(own.Key, "owner"); err != nil {
		t.Fatal(err)
	}
	ana2, _ := principal.Member("m_ana")
	gw.turns().Run(context.Background(), TurnRequest{Session: own, Text: "hi", Principal: ana2,
		Origin: &approval.Origin{Source: "websocket"}}, discardTurnSink{})
	if n := len(p.calls()); n != 0 {
		t.Fatal("a member's turn ran in the owner's session")
	}
	// The member's own wake runs.
	gw.turns().Run(context.Background(), TurnRequest{Session: ana, Text: "wake", NonInteractiveSource: "wake:inter_session"}, discardTurnSink{})
	if got := p.last(t); got.p.ID != "m_ana" {
		t.Fatalf("member wake = %+v", got)
	}
}

func TestMemberSession_HiddenFromOwnerTools(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")
	ana := mustSession(t, store, "ws_ana", "principal:m_ana", "websocket")
	if _, err := store.StampSessionPrincipal(ana.Key, "m_ana"); err != nil {
		t.Fatal(err)
	}
	ownerSess := mustSession(t, store, "telegram_owner", "42", "telegram")
	owner := principal.Owner
	if gw.CanAccessSession(liveCtx(&owner), ana.Key) {
		t.Fatal("the owner's live turn reached a member's session")
	}
	if !gw.CanAccessSession(liveCtx(&owner), ownerSess.Key) {
		t.Fatal("the owner lost its own sessions")
	}
	if _, err := gw.GetSessionStatus(liveCtx(&owner), ana.Key); err == nil {
		t.Fatal("SessionStatus described a member's session to the owner")
	}
	if !wsCanAccessSession(newTestWSClient("o"), ownerSess) || wsCanAccessSession(newTestWSClient("o"), mustContextSession(t, store, ana.Key)) {
		t.Fatal("owner WS access to member session is wrong")
	}
	m := newMemberWSClient("c", "m_ana")
	if !wsCanAccessSession(m, mustContextSession(t, store, ana.Key)) || wsCanAccessSession(m, ownerSess) {
		t.Fatal("member WS access is wrong")
	}
	// Another member's connection, and an automation token whose client
	// name copies the member's user ID, are both refused.
	if wsCanAccessSession(newMemberWSClient("c2", "m_bo"), mustContextSession(t, store, ana.Key)) {
		t.Fatal("another member opened the session")
	}
	impostor := &Client{ID: "imp", Role: "principal:m_ana", UserID: "principal:m_ana", Send: make(chan []byte, 1)}
	if wsCanAccessSession(impostor, mustContextSession(t, store, ana.Key)) {
		t.Fatal("an automation token named after the member opened the session")
	}
}

func mustContextSession(t *testing.T, store *sessions.Store, key string) *sessions.Session {
	t.Helper()
	s, err := store.GetSession(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// AUTO-1 for search: the owner's message search never returns a member's
// messages, through the FTS searcher or the store's own search.
func TestOwnerSearch_ExcludesMemberMessages(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana") // the filter applies once the install has members
	ana := mustSession(t, store, "ws_ana", "principal:m_ana", "websocket")
	if _, err := store.StampSessionPrincipal(ana.Key, "m_ana"); err != nil {
		t.Fatal(err)
	}
	own := mustSession(t, store, "telegram_owner", "42", "telegram")
	for _, k := range []string{ana.Key, own.Key} {
		if _, err := store.AddMessage(k, "user", "zebrafish canary from "+k, nil); err != nil {
			t.Fatal(err)
		}
	}
	searcher := gw.newOwnerSearcher(fts.NewSearcher(store.DB()))
	res, err := searcher.SearchMessages(context.Background(), "zebrafish", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].SessionKey != own.Key {
		t.Fatalf("owner search = %+v", res)
	}
	all, err := searcher.Search(context.Background(), "zebrafish", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if r.Message != nil && r.Message.SessionKey == ana.Key {
			t.Fatal("combined search returned a member's message")
		}
	}
	sr, err := store.SearchMessages("zebrafish", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sr) != 1 || sr[0].SessionKey != own.Key {
		t.Fatalf("store search = %+v", sr)
	}
	keys, err := store.MemberSessionKeys()
	if err != nil || len(keys) != 1 || !keys[ana.Key] {
		t.Fatalf("MemberSessionKeys = %v, %v", keys, err)
	}
}

func TestMemberCommandsAreLimited(t *testing.T) {
	for text, want := range map[string]bool{
		"/reset": true, "/new": true, "/stop": true, "/help": true, "/context": true, "/goodbye": true,
		"/model opus": true, "/provider x": false, "/topic work": true, "/home": true,
		"/status": false, "/cost": false, "/stop child": false, "/anything": false, "": false,
	} {
		if got := memberCommandAllowed(text); got != want {
			t.Errorf("memberCommandAllowed(%q) = %v, want %v", text, got, want)
		}
	}
}

// Low(1): member tokens are refused on counters and test turns; owner and
// automation tokens keep their access whether or not members exist.
func TestRefuseMemberTokens(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	call := func(md map[string]string) int {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req = req.WithContext(context.WithValue(req.Context(), middleware.AuthContextKey, &middleware.AuthInfo{ClientName: "c", Metadata: md}))
		rec := httptest.NewRecorder()
		gw.refuseMemberTokens(ok).ServeHTTP(rec, req)
		return rec.Code
	}
	member := map[string]string{"role": "member", "principal": "m_ana"}
	for _, withMembers := range []bool{false, true} {
		if withMembers {
			enableTestMembers(t, gw, "m_ana")
		}
		if code := call(map[string]string{"role": "automation"}); code != http.StatusOK {
			t.Fatalf("members=%v: automation got %d", withMembers, code)
		}
		if code := call(map[string]string{"role": "owner"}); code != http.StatusOK {
			t.Fatalf("members=%v: owner got %d", withMembers, code)
		}
		if code := call(member); code != http.StatusForbidden {
			t.Fatalf("members=%v: member got %d", withMembers, code)
		}
		if code := call(map[string]string{"role": "member"}); code != http.StatusForbidden {
			t.Fatalf("members=%v: member token without principal got %d", withMembers, code)
		}
	}
	if p := httpPrincipal(&middleware.AuthInfo{Metadata: member}); p.ID != "m_ana" {
		t.Fatalf("httpPrincipal(member) = %v", p)
	}
}

// gateway_info: unchanged without members; principal and features for a
// member.
func TestGatewayInfoPrincipal(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	info := &protocol.GatewayInfo{ToolCount: 40, SkillCount: 3}
	gw.describePrincipal(newTestWSClient("o"), info)
	if info.Principal != nil || info.Features != nil || info.ToolCount != 40 {
		t.Fatalf("no-member gateway_info changed: %+v", info)
	}
	enableTestMembers(t, gw, "m_ana")
	info = &protocol.GatewayInfo{ToolCount: 40, SkillCount: 3}
	gw.describePrincipal(newMemberWSClient("c", "m_ana"), info)
	if info.Principal == nil || info.Principal.ID != "m_ana" || info.Principal.Kind != "member" ||
		info.Principal.DisplayName != "Test m_ana" || info.Features == nil || info.Features.HomeScreen {
		t.Fatalf("member gateway_info = %+v", info)
	}
	// The plugins list is there and empty for a member, and absent for the
	// owner.
	if raw, _ := json.Marshal(info); !strings.Contains(string(raw), `"plugins":[]`) {
		t.Fatalf("member gateway_info has no empty plugins list: %s", raw)
	}
	own := &protocol.GatewayInfo{}
	gw.describePrincipal(newTestWSClient("o2"), own)
	if raw, _ := json.Marshal(own); strings.Contains(string(raw), `"plugins"`) {
		t.Fatalf("owner gateway_info lists plugins: %s", raw)
	}
	// Phase 2/3/4: memory, sharing and home are off for this member
	// (enableTestMembers), so the three memory tools, the two household
	// tools and Home are not counted, nor Image without a media store, nor Skill with none shared, and
	// the household features are off.
	if info.SkillCount != 0 || info.ToolCount != len(principal.MemberTools())-8 || info.Features.SharedSpace || info.Features.Relay {
		t.Fatalf("member counts = %d tools, %d skills", info.ToolCount, info.SkillCount)
	}
	info = &protocol.GatewayInfo{}
	gw.describePrincipal(newTestWSClient("o"), info)
	if info.Principal == nil || info.Principal.ID != "owner" {
		t.Fatalf("owner gateway_info with members = %+v", info)
	}
}

func TestWSTokenRecheck_MemberDisabledOrRetargeted(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana")
	db := gw.sessions.DB()
	ts := auth.NewTokenStorage(db, "test-secret")
	gw.auth = &AuthService{AuthStorage: ts}
	md, _ := auth.MemberTokenMetadata("m_ana")
	resp, err := ts.CreateToken(auth.CreateTokenRequest{ClientName: "m_ana", Metadata: md})
	if err != nil {
		t.Fatal(err)
	}
	c := newMemberWSClient("c", "m_ana")
	c.TokenID = resp.TokenInfo.TokenID
	if err := gw.wsTokenCheck(c); err != nil {
		t.Fatalf("active member: %v", err)
	}
	setMemberDisabled(t, root, "m_ana")
	if err := gw.wsTokenCheck(c); !errors.Is(err, errWSMemberDisabled) {
		t.Fatalf("disabled member: %v", err)
	}
	// A member connection presenting an owner token's ID is closed.
	ownerTok, _ := ts.CreateToken(auth.CreateTokenRequest{ClientName: "o", Metadata: map[string]string{"role": "owner"}})
	c.TokenID = ownerTok.TokenInfo.TokenID
	if err := gw.wsTokenCheck(c); err == nil {
		t.Fatal("a member connection accepted an owner token on re-check")
	}
}

// NULL-1: with no members, an owner turn creates no member files and
// gateway behaviour is unchanged.
func TestNoMembers_NoFilesCreated(t *testing.T) {
	gw, _, p := newPrincipalGateway(t)
	root := t.TempDir()
	gw.members = members.NewStore(root)
	gw.memberAudit = members.NewAuditor(filepath.Join(root, "logs"))
	gw.handleWebSocketChat(context.Background(), newTestWSClient("o"), &protocol.ChatMessage{Text: "hello"})
	if got := p.last(t); !got.p.IsOwner() {
		t.Fatalf("owner turn = %+v", got)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("files created with no members: %v", entries)
	}
	if gw.hasMembers() {
		t.Fatal("hasMembers with no registry")
	}
}

// A member's tool calls are audited with no arguments or content.
func TestMemberToolGateAudit(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana")
	ana, _ := principal.Member("m_ana")
	g := gatewayMemberGate{gw}
	ctx := types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "ws_ana")
	if err := g.AdmitMemberTool(ctx, ana, "WebSearch"); err != nil {
		t.Fatal(err)
	}
	g.RecordMemberTool(ctx, ana, "Bash", false, "not_allowed")
	evs := auditEvents(t, root, "m_ana")
	if len(evs) != 1 || evs[0].Event != members.EventToolRefused || evs[0].Tool != "Bash" || evs[0].SessionKey != "ws_ana" {
		t.Fatalf("audit = %+v", evs)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "logs", members.AuditFile))
	if strings.Contains(string(raw), "args") {
		t.Fatal("audit line carries arguments")
	}
	setMemberDisabled(t, root, "m_ana")
	if err := g.AdmitMemberTool(ctx, ana, "WebSearch"); err == nil {
		t.Fatal("a disabled member's tool call was admitted")
	}
}

// M2: the owner's TUI and WS session management never read, list or
// clear a member's session.
func TestOwnerInterfacesSkipMemberSessions(t *testing.T) {
	c, store := newTestDirectClient(t)
	ana, err := store.GetOrCreateSessionByKey("ws_ana", c.userID, "tui_"+c.userID) // even under the owner's user id
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StampSessionPrincipal(ana.Key, "m_ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMessage(ana.Key, "user", "member text", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.SwitchSession(ana.Key); err == nil {
		t.Fatal("TUI switched to a member's session")
	}
	if err := c.SendChatWithID(ana.Key, "hello", "r1"); err == nil {
		t.Fatal("TUI chatted in a member's session")
	}
	for _, cmd := range []string{"reset", "status", "context"} {
		if err := c.SendCommand(ana.Key, cmd, ""); err != nil {
			t.Fatal(err)
		}
	}
	if msgs, _ := store.GetMessages(ana.Key, 10); len(msgs) != 1 {
		t.Fatalf("the TUI changed a member's session: %d messages", len(msgs))
	}
	if err := c.ListSessions(); err != nil {
		t.Fatal(err)
	}

	owner := newTestWSClient("o")
	if _, ok := wsUserID(owner, "principal:m_ana"); ok {
		t.Fatal("the owner's WS client may act as a member's identity")
	}
}

// M3(d): a chat converted between principals starts a fresh session; the
// old one keeps its principal and is not reused.
func TestChannelChatConversionStartsFreshSession(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	enableTestMembers(t, gw, "m_ana")
	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{ChannelID: "telegram", UserID: "88", Text: "owner here"})
	ownerSess := p.last(t).session
	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{ChannelID: "telegram", UserID: "88", Text: "member now", Principal: "m_ana"})
	memberSess := p.last(t).session
	if memberSess == ownerSess {
		t.Fatal("the member's message ran in the owner's session")
	}
	if rec := recordedPrincipal(t, store, ownerSess); rec != "owner" {
		t.Fatalf("old session principal = %q", rec)
	}
	if rec := recordedPrincipal(t, store, memberSess); rec != "m_ana" {
		t.Fatalf("new session principal = %q", rec)
	}
	// /reset from the member acts on the member's session only.
	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{ChannelID: "telegram", UserID: "88", Text: "/reset", Principal: "m_ana"})
	if msgs, _ := store.GetMessages(ownerSess, 10); len(msgs) == 0 {
		t.Fatal("the member's /reset cleared the owner's session")
	}
	// Back to the owner: the owner's session again, not the member's.
	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{ChannelID: "telegram", UserID: "88", Text: "owner again"})
	if got := p.last(t).session; got != ownerSess {
		t.Fatalf("owner message ran in %s, want %s", got, ownerSess)
	}
}

// Low(5): with no members the owner's queries carry no member filter and
// never list member sessions; with members they filter in SQL.
func TestOwnerQueries_NoMemberCostWithoutMembers(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	calls := 0
	o := &ownerSearcher{hasMembers: func() bool { return false }, memberSessions: func() (map[string]bool, error) {
		calls++
		return nil, nil
	}}
	if keys, ok := o.exclusions(); !ok || keys != nil || calls != 0 {
		t.Fatalf("no members: keys=%v ok=%v lookups=%d", keys, ok, calls)
	}
	store.SetHasMembers(func() bool { return false })
	ana := mustSession(t, store, "ws_ana", "principal:m_ana", "websocket")
	_, _ = store.StampSessionPrincipal(ana.Key, "m_ana")
	all, _ := store.ListOwnerSessions(10)
	store.SetHasMembers(gw.hasMembers)
	enableTestMembers(t, gw, "m_ana")
	filtered, _ := store.ListOwnerSessions(10)
	if len(all) != 1 || len(filtered) != 0 {
		t.Fatalf("unfiltered %d, filtered %d", len(all), len(filtered))
	}
	// LIMIT applies after the filter: the owner still gets its sessions.
	for i := 0; i < 3; i++ {
		mustSession(t, store, "telegram_o"+string(rune('a'+i)), "42", "telegram")
	}
	got, _ := store.ListOwnerSessions(2)
	if len(got) != 2 {
		t.Fatalf("owner sessions with LIMIT 2 = %d", len(got))
	}
}
