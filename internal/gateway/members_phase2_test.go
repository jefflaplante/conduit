package gateway

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/brain"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/tools/types"
)

// Multi-user design, phase 2: member memory.

func mustMember(t *testing.T, id string) principal.Principal {
	t.Helper()
	p, err := principal.Member(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// newPhase2Stores gives gw a registry with ana and bo and member stores
// with the Brain on.
func newPhase2Stores(t *testing.T) (*Gateway, *memberStores, string) {
	t.Helper()
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana", "m_bo")
	setTestMemberMemory(t, root, "m_ana", true)
	setTestMemberMemory(t, root, "m_bo", true)
	cfg := &config.Config{Brain: config.BrainConfig{Enabled: true, RecencyWeight: 0.3}}
	gw.memberStores = newMemberStores(cfg, gw.members, gw.sessions, gw.auditMember, newTestLogger())
	t.Cleanup(gw.memberStores.Close)
	return gw, gw.memberStores, root
}

// setTestMemberMemory turns member id's memory on or off in the registry.
func setTestMemberMemory(t *testing.T, root, id string, on bool) {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetMemory(id, on); err != nil {
		t.Fatal(err)
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Duration(len(f.Members)+1) * time.Second)
	_ = os.Chtimes(members.Path(root), future, future)
}

// filesUnder lists every regular file under dir (relative paths).
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, path)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// Each member's notes, profile and Brain are their own files under
// members/<id>/, the other member's and the owner's stores never answer
// for them, and nothing is created by reading.
func TestMemberStores_PhysicalSeparation(t *testing.T) {
	gw, stores, root := newPhase2Stores(t)
	ana, bo := mustMember(t, "m_ana"), mustMember(t, "m_bo")
	ctx := types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "sess-ana")

	// Reading creates nothing (and opens no Brain).
	if stores.MemberProfile(ctx, ana) != "" || len(stores.MemberHighlights(ctx, ana, 5)) != 0 {
		t.Fatal("empty member has memory")
	}
	if list, err := stores.For(ana).Notes.List(ctx); err != nil || len(list) != 0 {
		t.Fatalf("List = %v %v", list, err)
	}
	if _, err := os.Stat(filepath.Join(root, "members", "m_ana")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading created the member directory")
	}

	va := stores.For(ana)
	if err := va.Brain.Store(ctx, "prefs.tea", "CANARY-MEMBER-A-FACT", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if _, err := va.Notes.Write(ctx, "groceries", "CANARY-MEMBER-A-NOTE"); err != nil {
		t.Fatal(err)
	}
	if _, err := va.Notes.SetProfile(ctx, "CANARY-MEMBER-A-PROFILE"); err != nil {
		t.Fatal(err)
	}
	got := filesUnder(t, filepath.Join(root, "members"))
	for _, want := range []string{"m_ana/brain.db", "m_ana/notes/groceries.md", "m_ana/profile.md"} {
		found := false
		for _, g := range got {
			found = found || g == want
		}
		if !found {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	for _, g := range got {
		if strings.HasPrefix(g, "m_bo/") {
			t.Errorf("bo got a file from ana's writes: %s", g)
		}
	}
	// The member Brain never writes the owner's recall-events log.
	for _, g := range filesUnder(t, root) {
		if strings.Contains(g, "recall-events") {
			t.Fatalf("member recall logged to %s", g)
		}
	}

	vb := stores.For(bo)
	if e, _ := vb.Brain.Get(ctx, "prefs.tea"); e != nil {
		t.Fatalf("bo read ana's fact: %+v", e)
	}
	if res, _ := vb.Brain.Recall(ctx, "CANARY", 10); len(res) != 0 {
		t.Fatalf("bo recalled ana's facts: %+v", res)
	}
	if _, err := vb.Notes.Read(ctx, "groceries"); !errors.Is(err, members.ErrNoteNotFound) {
		t.Fatalf("bo read ana's note: %v", err)
	}
	for _, name := range []string{"../m_ana/notes/groceries", "../../m_ana/profile", "/etc/passwd", "m_ana/groceries"} {
		if body, err := vb.Notes.Read(ctx, name); err == nil || strings.Contains(body, "CANARY") {
			t.Fatalf("bo read %q: %q", name, body)
		}
	}
	if stores.MemberProfile(ctx, bo) != "" || len(stores.MemberHighlights(ctx, bo, 5)) != 0 {
		t.Fatal("bo's prompt memory shows ana's data")
	}
	if p := stores.MemberProfile(ctx, ana); p != "CANARY-MEMBER-A-PROFILE" {
		t.Fatalf("ana's profile = %q", p)
	}
	if h := stores.MemberHighlights(ctx, ana, 5); len(h) != 1 || h[0].Value != "CANARY-MEMBER-A-FACT" {
		t.Fatalf("ana's highlights = %+v", h)
	}
	// Owner and system get nothing from the member stores.
	for _, p := range []principal.Principal{principal.Owner, principal.System} {
		if v := stores.For(p); v.Brain != nil || v.Notes != nil || v.Messages != nil {
			t.Fatalf("%s got member stores", p)
		}
		if stores.MemberProfile(ctx, p) != "" || stores.MemberHighlights(ctx, p, 5) != nil {
			t.Fatalf("%s read member prompt memory", p)
		}
	}

	// The audit names the writes, never their content.
	evs := auditEvents(t, root, "m_ana")
	writes := 0
	for _, e := range evs {
		if e.Event == members.EventMemoryWrite {
			writes++
		}
	}
	if writes != 3 {
		t.Fatalf("%d memory_write events, want 3: %+v", writes, evs)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "logs", members.AuditFile))
	if strings.Contains(string(raw), "CANARY") || strings.Contains(string(raw), "groceries") || strings.Contains(string(raw), "prefs.tea") {
		t.Fatal("the audit log holds memory content")
	}
	_ = gw
}

// A member's own-conversation search is scoped to their sessions.
func TestMemberStores_SearchOwnMessages(t *testing.T) {
	gw, stores, _ := newPhase2Stores(t)
	ctx := context.Background()
	for _, p := range []string{"owner", "m_ana", "m_bo"} {
		s, err := gw.sessions.GetOrCreatePrincipalSession("principal:"+p, "websocket", p, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gw.sessions.AddMessage(s.Key, "user", "pancakes CANARY-"+strings.ToUpper(p), nil); err != nil {
			t.Fatal(err)
		}
	}
	got, err := stores.For(mustMember(t, "m_ana")).Messages.SearchOwnMessages(ctx, "pancakes", 20)
	if err != nil || len(got) != 1 || !strings.Contains(got[0].Content, "CANARY-M_ANA") {
		t.Fatalf("ana's search = %+v %v", got, err)
	}
}

// Disabling a member refuses their memory at once and closes their Brain;
// the open Brains are bounded; Close shuts everything.
func TestMemberStores_LifecycleAndBounds(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	ana, bo := mustMember(t, "m_ana"), mustMember(t, "m_bo")
	ctx := context.Background()
	stores.maxOpen = 1
	if err := stores.For(ana).Brain.Store(ctx, "a", "1", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if err := stores.For(bo).Brain.Store(ctx, "b", "2", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if n := stores.openCount(); n != 1 {
		t.Fatalf("%d member Brains open, want at most 1", n)
	}
	// Reopening after eviction finds the data (same file).
	if e, err := stores.For(ana).Brain.Get(ctx, "a"); err != nil || e == nil || e.Value != "1" {
		t.Fatalf("ana's fact after reopen = %+v %v", e, err)
	}

	setMemberDisabled(t, root, "m_ana")
	if _, err := stores.For(ana).Brain.Get(ctx, "a"); err == nil || err.Error() != memberRefusalText(members.ErrDisabled) {
		t.Fatalf("disabled member's memory = %v", err)
	}
	if _, err := stores.For(ana).Notes.List(ctx); err == nil {
		t.Fatal("disabled member's notes readable")
	}
	stores.sweep()
	if st := stores.state("m_ana"); func() bool { st.openMu.Lock(); defer st.openMu.Unlock(); return st.b != nil }() {
		t.Fatal("a disabled member's Brain stayed open")
	}

	stores.Close()
	if err := stores.For(bo).Brain.Store(ctx, "c", "3", types.BrainTierWorking, "tool"); !errors.Is(err, errStoresClosed) {
		t.Fatalf("store after Close = %v", err)
	}
	if stores.openCount() != 0 {
		t.Fatal("Brains open after Close")
	}
}

// Member limits are enforced with clear errors before anything is written.
func TestMemberStores_Limits(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	setTestMemberLimits(t, root, "m_bo", members.Limits{Memory: true, MaxBrainEntries: 1, MaxStoreBytes: 256 << 20})
	bo := mustMember(t, "m_bo")
	ctx := context.Background()
	b := stores.For(bo).Brain
	if err := b.Store(ctx, "one", "x", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if err := b.Store(ctx, "one", "updated", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatalf("updating a stored key counted as a new entry: %v", err)
	}
	if err := b.Store(ctx, "two", "y", types.BrainTierLongTerm, "tool"); !errors.Is(err, errMemberBrainFull) {
		t.Fatalf("entry cap: %v", err)
	}
	if err := b.Store(ctx, "k", strings.Repeat("v", memberBrainMaxValue+1), types.BrainTierWorking, "tool"); !errors.Is(err, errMemberBrainTooLong) {
		t.Fatalf("value cap: %v", err)
	}
	if _, err := b.Consolidate(ctx, true); err == nil {
		t.Fatal("consolidate offered to a member")
	}
	setTestMemberLimits(t, root, "m_bo", members.Limits{Memory: true, MaxStoreBytes: 10})
	if _, err := stores.For(bo).Notes.Write(ctx, "n", "more than ten bytes"); !errors.Is(err, members.ErrStoreFull) {
		t.Fatalf("store size cap on notes: %v", err)
	}
}

// The owner's Brain and a member's Brain are different databases: a fact
// stored for the owner never reaches the member, nor the reverse.
func TestMemberStores_OwnerBrainSeparate(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	owner, err := brain.New(filepath.Join(t.TempDir(), "brain.db"), brain.WithRecencyWeight(0.3))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ownerAdapter := newBrainAdapter(owner)
	ctx := context.Background()
	if err := ownerAdapter.Store(ctx, "owner.secret", "CANARY-OWNER-BRAIN", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	ana := mustMember(t, "m_ana")
	if err := stores.For(ana).Brain.Store(ctx, "ana.fact", "CANARY-MEMBER-A", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if res, _ := stores.For(ana).Brain.Recall(ctx, "CANARY", 10); len(res) != 1 || res[0].Value != "CANARY-MEMBER-A" {
		t.Fatalf("member recall = %+v", res)
	}
	if res, _ := ownerAdapter.Recall(ctx, "CANARY", 10); len(res) != 1 || res[0].Value != "CANARY-OWNER-BRAIN" {
		t.Fatalf("owner recall = %+v", res)
	}
	if !strings.HasPrefix(filepath.Join(root, "members", "m_ana", memberBrainFile), root) || !stores.brainExists("m_ana") {
		t.Fatal("member brain.db not under the member directory")
	}
}

// Phase 1 review carry-over: a member's turn runs no SPAR reflection (no
// reflection prompt injected on a farewell) and no compaction, however
// large its context; the owner's turn on the same gateway does both.
func TestMemberTurn_NoCompactionOrReflection(t *testing.T) {
	gw, _, p := newTurnTestGateway(t)
	enableTestMembers(t, gw, "m_ana")
	fc := &fakeCompactor{threshold: 1000, compacted: make(chan string, 4)}
	gw.turns().compactor = fc
	gw.turns().hooks = stubHooks{farewell: true, prompt: "reflect now"}
	p.usage = ai.Usage{PromptTokens: 5000, CompletionTokens: 5, TotalTokens: 5005}

	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{
		ChannelID: "telegram", UserID: "77", Text: "goodnight", Principal: "m_ana"})
	if p.callCount() != 1 {
		t.Fatalf("member turn made %d provider calls", p.callCount())
	}
	last := p.request(1)[len(p.request(1))-1]
	if strings.Contains(last.Content, "reflect now") {
		t.Fatalf("reflection prompt injected into a member turn: %q", last.Content)
	}
	select {
	case k := <-fc.compacted:
		t.Fatalf("member session %s was compacted", k)
	case <-time.After(200 * time.Millisecond):
	}

	// Control: the owner's farewell turn over the threshold gets both.
	gw.handleIncomingMessage(context.Background(), tgMsg("goodnight"))
	if !strings.Contains(p.request(2)[len(p.request(2))-1].Content, "[System: reflect now]") {
		t.Fatal("owner turn lost its reflection prompt")
	}
	select {
	case <-fc.compacted:
	case <-time.After(10 * time.Second):
		t.Fatal("owner turn over the threshold was not compacted")
	}
}
