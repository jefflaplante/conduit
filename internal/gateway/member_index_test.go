package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"conduit/internal/config"
	"conduit/internal/memberindex"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/tools/core"
	"conduit/internal/tools/types"
)

// topicEmbedder puts texts that share a topic near each other, whatever
// their words.
type topicEmbedder struct {
	mu    sync.Mutex
	texts []string
	fail  bool
}

func (*topicEmbedder) Dimensions() int { return 3 }
func (*topicEmbedder) Name() string    { return "test:topics" }
func (e *topicEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fail {
		return nil, errors.New("synthetic failure")
	}
	e.texts = append(e.texts, texts...)
	var out [][]float32
	for _, t := range texts {
		v := []float32{0.01, 0.01, 0.01}
		for i, words := range [][]string{{"kettle", "hot drink", "tea"}, {"bicycle", "cycling"}, {"garden", "tomatoes"}} {
			for _, w := range words {
				if strings.Contains(t, w) {
					v[i] = 1
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (e *topicEmbedder) seen() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.texts)
}

func newIndexGateway(t *testing.T) (*Gateway, *topicEmbedder) {
	t.Helper()
	gw, stores, _ := newPhase2Stores(t)
	e := &topicEmbedder{}
	stores.useEmbedder(e, "ollama", config.VectorConfig{})
	return gw, e
}

func addMemberMessage(t *testing.T, gw *Gateway, p principal.Principal, key, text string) {
	t.Helper()
	s, err := gw.sessions.GetOrCreatePrincipalSession("u_"+p.ID, key, p.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gw.sessions.AddMessage(s.Key, "user", text, nil); err != nil {
		t.Fatal(err)
	}
}

func meaning(t *testing.T, gw *Gateway, p principal.Principal, query string) types.MemberMeaningHits {
	t.Helper()
	h, err := gw.memberStores.For(p).Meaning.SearchByMeaning(context.Background(), query, 5)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Each member's index holds their own things only; what changed or was
// deleted is never found, whether the index knows yet or not.
func TestMemberIndex(t *testing.T) {
	gw, e := newIndexGateway(t)
	ctx, ana, bo := context.Background(), mustMember(t, "m_ana"), mustMember(t, "m_bo")
	for _, p := range []principal.Principal{ana, bo} {
		v := gw.memberStores.For(p)
		if _, err := v.Notes.Write(ctx, "kitchen", p.ID+": the kettle is broken"); err != nil {
			t.Fatal(err)
		}
		if err := v.Brain.Store(ctx, "drink", p.ID+" likes green tea", types.BrainTierLongTerm, "tool"); err != nil {
			t.Fatal(err)
		}
		addMemberMessage(t, gw, p, "c_"+p.ID, p.ID+" went cycling along the river")
	}
	gw.indexMembers(ctx)
	n := e.seen()
	if n != 6 {
		t.Fatalf("%d texts embedded", n)
	}
	gw.indexMembers(ctx)
	if e.seen() != n {
		t.Fatal("unchanged things embedded again")
	}
	h := meaning(t, gw, ana, "a hot drink")
	if len(h.Notes) != 1 || len(h.Facts) != 1 || len(h.Messages) != 0 || !strings.Contains(h.Notes[0].Text, "m_ana") || !strings.Contains(h.Facts[0].Value, "m_ana") {
		t.Fatalf("%+v", h)
	}
	if h := meaning(t, gw, ana, "my bicycle"); len(h.Messages) != 1 || !strings.HasPrefix(h.Messages[0].Content, "m_ana") {
		t.Fatalf("%+v", h)
	}

	// The tool merges both searches; a failing embedder leaves the words.
	svc := &types.ToolServices{Members: gw.memberStores}
	search := func(q string) string {
		r, err := core.NewMemorySearchTool(svc, config.SandboxConfig{}).Execute(principal.With(ctx, ana), map[string]interface{}{"query": q})
		if err != nil || !r.Success {
			t.Fatalf("%+v %v", r, err)
		}
		return r.Content
	}
	if got := search("hot drink"); !strings.Contains(got, "green tea") || !strings.Contains(got, "kettle") || strings.Contains(got, "m_bo") {
		t.Fatal(got)
	}
	e.fail = true
	if got := search("kettle"); !strings.Contains(got, "broken") {
		t.Fatal(got)
	}
	e.fail = false

	// Before the next pass, then after it.
	v := gw.memberStores.For(ana)
	if err := v.Notes.Delete(ctx, "kitchen"); err != nil {
		t.Fatal(err)
	}
	if err := v.Brain.Store(ctx, "drink", "m_ana likes tomatoes", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if err := gw.sessions.ClearSessionMessages(mustSessionOf(t, gw, ana)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if h := meaning(t, gw, ana, "a hot drink"); len(h.Notes)+len(h.Facts) != 0 {
			t.Fatalf("deleted things found: %+v", h)
		}
		if h := meaning(t, gw, ana, "my bicycle"); len(h.Messages) != 0 {
			t.Fatalf("deleted messages found: %+v", h)
		}
		gw.indexMembers(ctx)
	}
	if h := meaning(t, gw, ana, "garden"); len(h.Facts) != 1 {
		t.Fatalf("%+v", h)
	}
	x, err := gw.memberStores.openIndex(ctx, ana, false)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	for kind, want := range map[string]int{memberindex.KindNote: 0, memberindex.KindFact: 1, memberindex.KindMessage: 0} {
		if got, err := x.Stored(ctx, kind); err != nil || len(got) != want {
			t.Fatalf("%s: %d entries left (%v)", kind, len(got), err)
		}
	}
}

func mustSessionOf(t *testing.T, gw *Gateway, p principal.Principal) string {
	t.Helper()
	s, err := gw.sessions.GetOrCreatePrincipalSession("u_"+p.ID, "c_"+p.ID, p.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	return s.Key
}

// No index for a member with memory off, none with a paid embedder, and a
// damaged one is built again.
func TestMemberIndex_OffAndDamaged(t *testing.T) {
	gw, e := newIndexGateway(t)
	ctx, ana := context.Background(), mustMember(t, "m_ana")
	if _, err := gw.memberStores.For(ana).Notes.Write(ctx, "kitchen", "the kettle"); err != nil {
		t.Fatal(err)
	}
	dir, err := gw.memberStores.memberDir("m_ana")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, memberindex.FileName)
	root := filepath.Dir(filepath.Dir(dir))
	setTestMemberLimits(t, root, "m_ana", members.Limits{})
	gw.indexMembers(ctx)
	if _, err := os.Stat(path); !os.IsNotExist(err) || e.seen() != 0 {
		t.Fatal("indexed with memory off")
	}
	setTestMemberLimits(t, root, "m_ana", members.Limits{Memory: true})
	gw.indexMembers(ctx)
	before, _ := members.DirBytes(dir)
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if after, _ := members.DirBytes(dir); after != before {
		t.Fatal("the index counts against the member's store")
	}
	gw.indexMembers(ctx)
	gw.indexMembers(ctx)
	if h := meaning(t, gw, ana, "a hot drink"); len(h.Notes) != 1 {
		t.Fatalf("%+v", h)
	}

	other := &memberStores{}
	other.useEmbedder(e, "openai", config.VectorConfig{})
	if other.embed != nil {
		t.Fatal("members' text goes to a paid service")
	}
}
