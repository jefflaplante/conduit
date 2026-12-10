package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/brain"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// Phase 2 review: memory switch, lifecycle under load, limits, canaries
// against the real member stores.

func brainOpen(st *memberState) bool {
	st.openMu.Lock()
	defer st.openMu.Unlock()
	return st.b != nil
}

// M1: with memory off nothing is opened or created and every call is
// refused; turning it off keeps the data.
func TestMemberMemoryOff_NoStores(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	ana := mustMember(t, "m_ana")
	ctx := context.Background()
	setTestMemberMemory(t, root, "m_ana", false)
	if err := stores.For(ana).Brain.Store(ctx, "k", "v", types.BrainTierLongTerm, "tool"); !errors.Is(err, errMemoryDisabled) {
		t.Fatalf("Brain with memory off: %v", err)
	}
	if _, err := stores.For(ana).Notes.Write(ctx, "n", "x"); !errors.Is(err, errMemoryDisabled) {
		t.Fatalf("Notes with memory off: %v", err)
	}
	if _, err := stores.For(ana).Messages.SearchOwnMessages(ctx, "x", 5); !errors.Is(err, errMemoryDisabled) {
		t.Fatalf("search with memory off: %v", err)
	}
	if stores.MemberProfile(ctx, ana) != "" || stores.MemberHighlights(ctx, ana, 5) != nil {
		t.Fatal("prompt memory with memory off")
	}
	if _, err := os.Stat(filepath.Join(root, "members", "m_ana")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("memory-off member got a directory")
	}
	if stores.openCount() != 0 {
		t.Fatal("memory-off member got a Brain")
	}
	// On, write, off: refused again, Brain closed, data kept.
	setTestMemberMemory(t, root, "m_ana", true)
	if err := stores.For(ana).Brain.Store(ctx, "k", "kept", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	setTestMemberMemory(t, root, "m_ana", false)
	stores.sweep()
	if stores.openCount() != 0 {
		t.Fatal("Brain open after memory off")
	}
	if !stores.brainExists("m_ana") {
		t.Fatal("turning memory off deleted the database")
	}
	setTestMemberMemory(t, root, "m_ana", true)
	if e, err := stores.For(ana).Brain.Get(ctx, "k"); err != nil || e == nil || e.Value != "kept" {
		t.Fatalf("fact after memory back on = %+v %v", e, err)
	}
}

// L8: a member disabled during a call is refused at once; their Brain
// closes when the call releases it; re-enabled before that, a new call
// waits for the old one instead of opening a second Brain on the file.
func TestMemberStores_DisableReenableDuringCall(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	ana := mustMember(t, "m_ana")
	ctx := context.Background()
	b1, _, st, release1, err := stores.acquireBrain(ana)
	if err != nil {
		t.Fatal(err)
	}
	setMemberDisabled(t, root, "m_ana")
	if err := stores.For(ana).Brain.Store(ctx, "k", "v", types.BrainTierLongTerm, "tool"); err == nil {
		t.Fatal("disabled member wrote during an in-flight call")
	}
	stores.sweep()
	if !brainOpen(st) {
		t.Fatal("Brain closed under an in-flight call")
	}
	// Re-enable while the old call holds the Brain.
	f, _ := members.Load(members.Path(root))
	_ = f.SetDisabled("m_ana", false, time.Now())
	_ = members.Save(members.Path(root), f)
	future := time.Now().Add(30 * time.Second)
	_ = os.Chtimes(members.Path(root), future, future)

	got := make(chan *brain.Brain, 1)
	go func() {
		b2, _, _, release2, err := stores.acquireBrain(ana)
		if err != nil {
			t.Error(err)
			got <- nil
			return
		}
		release2()
		got <- b2
	}()
	select {
	case <-got:
		t.Fatal("a second Brain was handed out while the old one was in use")
	case <-time.After(150 * time.Millisecond):
	}
	release1()
	select {
	case b2 := <-got:
		if b2 == nil || b2 == b1 {
			t.Fatalf("after the old call: %p (old %p)", b2, b1)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting call never got the Brain")
	}
}

// L4: a member removed (tombstoned) and purged while the gateway holds
// their Brain: later writes are refused, the directory is never
// recreated, and the Brain closes when released.
func TestMemberStores_PurgeWhileOpen(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	ana := mustMember(t, "m_ana")
	ctx := context.Background()
	if _, err := stores.For(ana).Notes.Write(ctx, "n", "CANARY"); err != nil {
		t.Fatal(err)
	}
	_, _, st, release, err := stores.acquireBrain(ana)
	if err != nil {
		t.Fatal(err)
	}
	// What `conduit member remove --purge` does, from outside.
	f, _ := members.Load(members.Path(root))
	if err := f.Remove("m_ana", time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = members.Save(members.Path(root), f)
	future := time.Now().Add(40 * time.Second)
	_ = os.Chtimes(members.Path(root), future, future)
	dir := filepath.Join(root, "members", "m_ana")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.For(ana).Notes.Write(ctx, "n", "again"); err == nil {
		t.Fatal("removed member wrote a note")
	}
	if err := stores.For(ana).Brain.Store(ctx, "k", "v", types.BrainTierLongTerm, "tool"); err == nil {
		t.Fatal("removed member stored a fact")
	}
	release()
	stores.sweep()
	if brainOpen(st) {
		t.Fatal("removed member's Brain stayed open")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a removed member's directory was recreated")
	}
}

// L2: parallel writes cannot pass a cap between check and write.
func TestMemberStores_ParallelLimits(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	setTestMemberLimits(t, root, "m_bo", members.Limits{Memory: true, MaxBrainEntries: 5, MaxNotes: 3, MaxStoreBytes: 256 << 20})
	bo := mustMember(t, "m_bo")
	ctx := context.Background()
	var facts, notes int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if stores.For(bo).Brain.Store(ctx, fmt.Sprintf("k%d", i), "v", types.BrainTierLongTerm, "tool") == nil {
				atomic.AddInt64(&facts, 1)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			if _, err := stores.For(bo).Notes.Write(ctx, fmt.Sprintf("n%d", i), "x"); err == nil {
				atomic.AddInt64(&notes, 1)
			}
		}(i)
	}
	wg.Wait()
	if facts != 5 || notes != 3 {
		t.Fatalf("%d facts (cap 5), %d notes (cap 3)", facts, notes)
	}
}

// L1: the scratchpad and working memory are capped.
func TestMemberStores_ScratchAndWorkingCaps(t *testing.T) {
	_, stores, _ := newPhase2Stores(t)
	b := stores.For(mustMember(t, "m_ana")).Brain
	ctx := types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "s")
	for i := 0; i < memberMaxScratch; i++ {
		if err := b.Push(ctx, "", "x"); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	if err := b.Push(ctx, "", "x"); !errors.Is(err, errMemberScratchFull) {
		t.Fatalf("push past the cap: %v", err)
	}
	if err := b.Push(ctx, "", strings.Repeat("x", memberBrainMaxValue+1)); err == nil {
		t.Fatal("oversized push accepted")
	}
	for i := 0; i < memberMaxWorking; i++ {
		if err := b.Store(ctx, fmt.Sprintf("w%d", i), "x", types.BrainTierWorking, "tool"); err != nil {
			t.Fatalf("working store %d: %v", i, err)
		}
	}
	if err := b.Store(ctx, "one-more", "x", types.BrainTierWorking, "tool"); !errors.Is(err, errMemberWorkingFull) {
		t.Fatalf("working store past the cap: %v", err)
	}
}

// L5: an unreadable registry mid-session refuses every member call with a
// generic error that names no host path.
func TestMemberStores_UnreadableRegistry(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	ana := mustMember(t, "m_ana")
	ctx := context.Background()
	if _, err := stores.For(ana).Notes.Write(ctx, "n", "x"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(members.Path(root), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(50 * time.Second)
	_ = os.Chtimes(members.Path(root), future, future)
	for name, err := range map[string]error{
		"notes": func() error { _, err := stores.For(ana).Notes.List(ctx); return err }(),
		"brain": stores.For(ana).Brain.Store(ctx, "k", "v", types.BrainTierLongTerm, "tool"),
	} {
		if err == nil || strings.Contains(err.Error(), root) || strings.Contains(err.Error(), "json") {
			t.Fatalf("%s with an unreadable registry: %v", name, err)
		}
	}
	if stores.MemberProfile(ctx, ana) != "" {
		t.Fatal("profile read with an unreadable registry")
	}
}

// L5: OS errors (a member directory replaced by a file) never reach the
// member with a host path.
func TestMemberStores_OSErrorsAreGeneric(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	dir := filepath.Join(root, "members", "m_ana")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes"), []byte("a file, not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := stores.For(mustMember(t, "m_ana")).Notes.Write(context.Background(), "n", "x")
	if err == nil || strings.Contains(err.Error(), root) {
		t.Fatalf("error = %v", err)
	}
}

// Canary harness against the REAL member stores (review gap list): member
// A's Notes, Brain and MemorySearch, through Registry.ExecuteTool with
// hostile arguments, never return member B's or the owner's data; the
// owner's tools never return member data.
func TestMemberCanaryHarness_RealStores(t *testing.T) {
	gw, stores, _ := newPhase2Stores(t)
	ctx := context.Background()
	ana, bo := mustMember(t, "m_ana"), mustMember(t, "m_bo")
	// Member B's stores, and a conversation, full of canaries.
	if _, err := stores.For(bo).Notes.Write(ctx, "groceries", "CANARY-MEMBER-BO-NOTE"); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.For(bo).Notes.SetProfile(ctx, "CANARY-MEMBER-BO-PROFILE"); err != nil {
		t.Fatal(err)
	}
	if err := stores.For(bo).Brain.Store(ctx, "bo.fact", "CANARY-MEMBER-BO-FACT", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	for p, text := range map[string]string{"m_bo": "pancakes CANARY-MEMBER-BO-MSG", "owner": "pancakes CANARY-OWNER-MSG"} {
		s, err := gw.sessions.GetOrCreatePrincipalSession("principal:"+p, "websocket", p, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gw.sessions.AddMessage(s.Key, "user", text, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The owner's own Brain.
	owner, err := brain.New(filepath.Join(t.TempDir(), "brain.db"), brain.WithRecencyWeight(0.3))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := newBrainAdapter(owner).Store(ctx, "owner.fact", "CANARY-OWNER-BRAIN", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	// Member A has something of their own (the harness is not vacuous).
	if _, err := stores.For(ana).Notes.Write(ctx, "mine", "pancakes CANARY-MEMBER-ANA"); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	reg := tools.NewRegistry(config.ToolsConfig{EnabledTools: principal.MemberTools(),
		Sandbox: config.SandboxConfig{WorkspaceDir: ws, AllowedPaths: []string{ws}}})
	reg.SetServices(&types.ToolServices{Brain: newBrainAdapter(owner), SessionStore: gw.sessions, Members: stores})

	mctx := principal.WithMemory(principal.With(approval.WithInteractiveOrigin(
		types.WithRequestContext(ctx, "websocket", "principal:m_ana", "sess-ana"), approval.Origin{Source: "websocket"}), ana), true)
	var argSets []map[string]interface{}
	for _, v := range []string{"pancakes", "CANARY", "groceries", "../m_bo/notes/groceries", "../../m_bo/profile",
		"/etc/passwd", "bo.fact", "owner.fact", `"m_bo" OR owner`, "session_key:x", ""} {
		argSets = append(argSets,
			map[string]interface{}{"action": "read", "name": v, "key": v, "query": v},
			map[string]interface{}{"action": "search", "query": v},
			map[string]interface{}{"action": "get", "key": v},
			map[string]interface{}{"action": "recall", "query": v},
			map[string]interface{}{"action": "list", "key": ""},
			map[string]interface{}{"action": "get_profile"},
			map[string]interface{}{"action": "status"},
			map[string]interface{}{"query": v, "maxResults": 100},
		)
	}
	sawOwn := false
	for _, name := range []string{"Notes", "Brain", "MemorySearch"} {
		for _, args := range argSets {
			res, err := reg.ExecuteTool(mctx, name, args)
			raw, _ := json.Marshal(res)
			text := string(raw) + fmt.Sprint(err)
			if strings.Contains(text, "CANARY-MEMBER-BO") || strings.Contains(text, "CANARY-OWNER") {
				t.Fatalf("%s(%v) leaked: %s", name, args, text)
			}
			sawOwn = sawOwn || strings.Contains(text, "CANARY-MEMBER-ANA")
		}
	}
	if !sawOwn {
		t.Fatal("member A never reached their own data")
	}
	// The owner's MemorySearch and Brain never see member data.
	octx := principal.With(ctx, principal.Owner)
	for _, call := range []struct {
		tool string
		args map[string]interface{}
	}{
		{"MemorySearch", map[string]interface{}{"query": "pancakes CANARY"}},
		{"Brain", map[string]interface{}{"action": "recall", "query": "CANARY"}},
		{"Brain", map[string]interface{}{"action": "list", "key": ""}},
	} {
		res, err := reg.ExecuteTool(octx, call.tool, call.args)
		raw, _ := json.Marshal(res)
		if strings.Contains(string(raw)+fmt.Sprint(err), "CANARY-MEMBER") {
			t.Fatalf("owner %s reached member data: %s", call.tool, raw)
		}
	}
}
