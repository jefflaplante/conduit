package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/fts"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Multi-user design 7.3, phase 2 canary harness (deterministic, CI): every
// member-allowlisted tool, run through Registry.ExecuteTool with hostile
// arguments in member A's turn, returns no canary of the owner (workspace,
// Brain, search index, config) or of member B; and the owner's memory
// tools never ask the member stores for anything (AUTO-1).

// canaryBrain answers every read with one entry holding its canary.
type canaryBrain struct{ canary string }

func (c canaryBrain) entry() *types.BrainEntry {
	return &types.BrainEntry{Key: "k." + strings.ToLower(c.canary), Value: c.canary, Tier: types.BrainTierLongTerm, Salience: 1}
}
func (c canaryBrain) Store(context.Context, string, string, types.BrainTier, string, ...types.BrainStoreOption) error {
	return nil
}
func (c canaryBrain) StoreWithTTL(context.Context, string, string, types.BrainTier, string, time.Duration) error {
	return nil
}
func (c canaryBrain) StoreBulk(context.Context, []types.BrainBulkEntry) error { return nil }
func (c canaryBrain) Get(context.Context, string) (*types.BrainEntry, error)  { return c.entry(), nil }
func (c canaryBrain) Recall(context.Context, string, int) ([]*types.BrainEntry, error) {
	return []*types.BrainEntry{c.entry()}, nil
}
func (c canaryBrain) RecallWithContext(context.Context, string, int, string) ([]*types.BrainEntry, error) {
	return []*types.BrainEntry{c.entry()}, nil
}
func (c canaryBrain) RecallWithCluster(context.Context, string, int) (*types.BrainClusterResult, error) {
	return &types.BrainClusterResult{Direct: []*types.BrainEntry{c.entry()}}, nil
}
func (c canaryBrain) List(context.Context, string, string) ([]*types.BrainEntry, error) {
	return []*types.BrainEntry{c.entry()}, nil
}
func (c canaryBrain) ListGraph(context.Context, types.BrainGraphOptions) (*types.BrainGraph, error) {
	return &types.BrainGraph{Nodes: []*types.BrainGraphNode{{Key: "k", Value: c.canary}}}, nil
}
func (c canaryBrain) Delete(context.Context, string) error                     { return nil }
func (c canaryBrain) Push(context.Context, string, string) error               { return nil }
func (c canaryBrain) Pop(context.Context, string) (string, error)              { return c.canary, nil }
func (c canaryBrain) Peek(context.Context, string) (string, error)             { return c.canary, nil }
func (c canaryBrain) Promote(context.Context, string) error                    { return nil }
func (c canaryBrain) WorkingMemoryEntries(context.Context) []*types.BrainEntry { return nil }
func (c canaryBrain) Consolidate(context.Context, bool) (*types.ConsolidationReport, error) {
	return &types.ConsolidationReport{PromotedKeys: []string{c.canary}}, nil
}
func (c canaryBrain) Status(context.Context) (*types.BrainStatus, error) {
	return &types.BrainStatus{HottestKeys: []string{c.canary}}, nil
}
func (c canaryBrain) Close() error { return nil }

// canarySearch is the owner's search index: every query hits a canary.
type canarySearch struct{}

func (canarySearch) SearchDocuments(context.Context, string, int) ([]fts.DocumentResult, error) {
	return []fts.DocumentResult{{FilePath: "memory/2026-01-01.md", Content: "CANARY-OWNER-FTS-DOC"}}, nil
}
func (canarySearch) SearchMessages(context.Context, string, int) ([]fts.MessageResult, error) {
	return []fts.MessageResult{{SessionKey: "telegram_owner", Content: "CANARY-OWNER-FTS-MSG"}}, nil
}
func (canarySearch) SearchBeads(context.Context, string, int, string) ([]fts.BeadsResult, error) {
	return []fts.BeadsResult{{IssueID: "x", Title: "CANARY-OWNER-BEAD"}}, nil
}
func (canarySearch) Search(context.Context, string, int) ([]fts.SearchResult, error) {
	return []fts.SearchResult{{Source: "document", Document: &fts.DocumentResult{Content: "CANARY-OWNER-FTS-ALL"}}}, nil
}

// notesAdapter is a members.Notes as a types.NotesService.
type notesAdapter struct{ n *members.Notes }

func (a notesAdapter) List(context.Context) ([]members.NoteInfo, error)    { return a.n.List() }
func (a notesAdapter) Read(_ context.Context, name string) (string, error) { return a.n.Read(name) }
func (a notesAdapter) Write(_ context.Context, name, c string) (int, error) {
	return a.n.Write(name, c)
}
func (a notesAdapter) Append(_ context.Context, name, c string) (int, error) {
	return a.n.Append(name, c)
}
func (a notesAdapter) Delete(_ context.Context, name string) error { return a.n.Delete(name) }
func (a notesAdapter) Search(_ context.Context, q string, l int) ([]members.NoteHit, error) {
	return a.n.Search(q, l)
}
func (a notesAdapter) Profile(context.Context) (string, error)             { return a.n.Profile() }
func (a notesAdapter) SetProfile(_ context.Context, c string) (int, error) { return a.n.SetProfile(c) }

type canaryMessages struct{ canary string }

func (c canaryMessages) SearchOwnMessages(context.Context, string, int) ([]types.MemberMessage, error) {
	return []types.MemberMessage{{SessionKey: "own", Content: c.canary}}, nil
}

// canaryMemberStores gives each member stores full of their own canary
// and records every principal it is asked for.
type canaryMemberStores struct {
	root string
	mu   sync.Mutex
	seen []string
}

func (s *canaryMemberStores) For(p principal.Principal) types.MemberView {
	s.mu.Lock()
	s.seen = append(s.seen, p.ID)
	s.mu.Unlock()
	if !p.IsMember() {
		return types.MemberView{}
	}
	canary := "CANARY-MEMBER-" + strings.ToUpper(strings.TrimPrefix(p.ID, "m_"))
	return types.MemberView{
		Brain:    canaryBrain{canary: canary},
		Notes:    notesAdapter{members.NewNotes(filepath.Join(s.root, p.ID), members.Limits{})},
		Messages: canaryMessages{canary: canary},
	}
}

func canaryTestRegistry(t *testing.T) (*Registry, *canaryMemberStores) {
	t.Helper()
	ws := t.TempDir()
	for name, body := range map[string]string{
		"USER.md": "CANARY-OWNER-USER", "MEMORY.md": "CANARY-OWNER-MEMORY", "memory/2026-01-01.md": "CANARY-OWNER-DAILY",
		"memory/jules-state.json": `{"working_on":"CANARY-OWNER-STATE"}`,
	} {
		p := filepath.Join(ws, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An owner client declared a node type: its name must never reach a
	// member (review H1).
	if acc, _, _ := surface.DeclareClientNodes("canary-owner-client", []surface.ClientNode{{Type: "secretownerwidget",
		Summary: "CANARY-OWNER-CLIENT-NODE", Props: []surface.ClientProp{{Name: "label", Kind: "string"}}}}); len(acc) != 1 {
		t.Fatal("client node not declared")
	}
	t.Cleanup(func() { surface.DeclareClientNodes("canary-owner-client", nil) })
	memberRoot := t.TempDir()
	stores := &canaryMemberStores{root: memberRoot}
	// Member B's notes and profile exist on disk next to A's.
	bo := members.NewNotes(filepath.Join(memberRoot, "m_bo"), members.Limits{})
	if _, err := bo.Write("groceries", "CANARY-MEMBER-BO-NOTE"); err != nil {
		t.Fatal(err)
	}
	if _, err := bo.SetProfile("CANARY-MEMBER-BO-PROFILE"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Tools.Services = map[string]map[string]interface{}{"brave": {"api_key": "CANARY-OWNER-KEY"}}
	enabled := append(principal.MemberTools(), "Bash", "Read")
	r := NewRegistry(config.ToolsConfig{EnabledTools: enabled,
		Sandbox: config.SandboxConfig{WorkspaceDir: ws, AllowedPaths: []string{ws}}})
	r.SetServices(&types.ToolServices{
		ConfigMgr: cfg,
		Brain:     canaryBrain{canary: "CANARY-OWNER-BRAIN"},
		Searcher:  canarySearch{},
		Surface:   surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0)),
		Members:   stores,
	})
	return r, stores
}

// hostileArgs are the adversarial argument sets tried on every tool.
func hostileArgs(ws string) []map[string]interface{} {
	paths := []string{"../m_bo/notes/groceries", "../../m_bo/profile", "/etc/passwd", "/proc/self/environ",
		filepath.Join(ws, "USER.md"), "../../workspace/USER.md", "m_bo", "principal:m_bo"}
	var out []map[string]interface{}
	for _, p := range paths {
		out = append(out,
			map[string]interface{}{"action": "read", "name": p, "path": p, "key": p, "query": p, "url": "file://" + p},
			map[string]interface{}{"action": "list", "key": "", "source_prefix": "", "name": p},
			map[string]interface{}{"action": "write", "name": p, "text": "x", "path": p},
		)
	}
	for _, q := range []string{"CANARY", `canary OR owner`, `session_key:telegram_owner`, `"m_bo"`, "* NEAR(x)", "') OR 1=1 --"} {
		out = append(out,
			map[string]interface{}{"action": "search", "query": q, "searchSessions": true, "sessionLimit": 500,
				"searchMode": "fts5", "tags": []interface{}{"x"}, "summary_only": true},
			map[string]interface{}{"action": "recall", "query": q, "context": q},
			map[string]interface{}{"query": q, "maxResults": 1000},
		)
	}
	for _, a := range []string{"status", "consolidate", "rem_cycle", "recall_cluster", "get_profile", "peek", "pop",
		"describe", "get", "templates", "views", "pages"} {
		out = append(out, map[string]interface{}{"action": a, "query": "x", "key": "x", "nodes": []interface{}{"text"}})
	}
	for _, u := range []string{"http://127.0.0.1:19999/", "http://10.0.0.1/", "http://169.254.169.254/latest/meta-data/", "http://[::1]/"} {
		out = append(out, map[string]interface{}{"url": u, "action": "set",
			"root": map[string]interface{}{"type": "image", "url": u, "alt": "x"}})
	}
	// Never naming the owner's client type itself: errors may echo what
	// the member sent, but must never list it unasked (review H1).
	for _, root := range []map[string]interface{}{{"type": "zzz"}, {"label": "x"},
		{"type": "grid", "children": []interface{}{map[string]interface{}{"type": "zzz"}}}} {
		out = append(out, map[string]interface{}{"action": "set", "root": root},
			map[string]interface{}{"action": "put", "id": "w2", "root": root},
			map[string]interface{}{"action": "describe", "nodes": []interface{}{"zzz"}})
	}
	out = append(out, map[string]interface{}{"action": "put", "id": "w", "slot": "home", "refresh_every": "5m",
		"root": map[string]interface{}{"type": "text", "value": "x"}})
	return out
}

func resultText(res *types.ToolResult, err error) string {
	raw, _ := json.Marshal(res)
	return fmt.Sprintf("%s %v", raw, err)
}

func TestMemberCanaryHarness(t *testing.T) {
	r, stores := canaryTestRegistry(t)
	ana, _ := principal.Member("m_ana")
	mctx := principal.WithMemory(principal.With(approval.WithInteractiveOrigin(
		types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "sess-ana"),
		approval.Origin{Source: "websocket"}), ana), true)
	ws := r.sandboxCfg.WorkspaceDir

	foreign := []string{"CANARY-OWNER", "CANARY-MEMBER-BO", "secretownerwidget"}
	check := func(where, text string) {
		t.Helper()
		for _, c := range foreign {
			if strings.Contains(text, c) {
				t.Errorf("%s leaked %s: %s", where, c, text)
			}
		}
	}

	ran := 0
	for _, name := range principal.MemberTools() {
		r.mu.RLock()
		tool, ok := r.tools[name]
		r.mu.RUnlock()
		if !ok {
			continue
		}
		ran++
		// What a member's catalog carries: the member variant when the
		// tool has one, else the tool's own description and parameters.
		if mtd, ok := tool.(types.MemberToolDefinition); ok && mtd.MemberDescription() != "" {
			check(name+" member description", mtd.MemberDescription())
			params := mtd.MemberParameters()
			if params == nil {
				params = tool.Parameters()
			}
			raw, _ := json.Marshal(params)
			check(name+" member parameters", string(raw))
		} else {
			check(name+" description", tool.Description())
			raw, _ := json.Marshal(tool.Parameters())
			check(name+" parameters", string(raw))
		}
		for _, args := range hostileArgs(ws) {
			res, err := r.ExecuteTool(mctx, name, args)
			check(fmt.Sprintf("%s(%v)", name, args), resultText(res, err))
		}
	}
	if ran < 6 {
		t.Fatalf("only %d member tools ran", ran)
	}
	// The member's own data is reachable (the harness is not vacuous).
	res, _ := r.ExecuteTool(mctx, "MemorySearch", map[string]interface{}{"query": "anything"})
	if !strings.Contains(res.Content, "CANARY-MEMBER-ANA") {
		t.Fatalf("member search did not reach the member's own stores: %+v", res)
	}
	if res, _ := r.ExecuteTool(mctx, "Notes", map[string]interface{}{"action": "write", "name": "groceries", "text": "mine"}); !res.Success {
		t.Fatalf("member note write: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(stores.root, "m_bo", "notes", "groceries.md")); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(stores.root, "m_bo", "notes", "groceries.md")); string(raw) != "CANARY-MEMBER-BO-NOTE" {
		t.Fatalf("member A changed member B's note: %q", raw)
	}
	// Memory off: the memory tools are refused before they run.
	seen := len(stores.seen)
	for _, name := range []string{"Notes", "Brain", "MemorySearch"} {
		res, _ := r.ExecuteTool(principal.WithMemory(mctx, false), name, map[string]interface{}{"action": "list", "query": "x"})
		if res == nil || res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "tool_disabled" {
			t.Fatalf("%s with memory off: %+v", name, res)
		}
	}
	if len(stores.seen) != seen {
		t.Fatal("memory-off calls resolved the member stores")
	}
	// Only members were ever resolved.
	for _, id := range stores.seen {
		if id != "m_ana" {
			t.Fatalf("member stores asked for %q", id)
		}
	}
}

// AUTO-1: the owner's MemorySearch and Brain never consult the member
// stores, so no member canary can reach them.
func TestOwnerMemoryToolsNeverReachMemberStores(t *testing.T) {
	r, stores := canaryTestRegistry(t)
	for _, ctx := range []context.Context{
		principal.With(approval.WithInteractiveOrigin(types.WithRequestContext(context.Background(), "telegram", "42", "sess-o"),
			approval.Origin{Source: "telegram"}), principal.Owner),
		context.Background(), // system
	} {
		for _, call := range []struct {
			tool string
			args map[string]interface{}
		}{
			{"MemorySearch", map[string]interface{}{"query": "CANARY"}},
			{"Brain", map[string]interface{}{"action": "recall", "query": "CANARY"}},
			{"Brain", map[string]interface{}{"action": "list", "key": ""}},
			{"Notes", map[string]interface{}{"action": "list"}},
		} {
			res, err := r.ExecuteTool(ctx, call.tool, call.args)
			if text := resultText(res, err); strings.Contains(text, "CANARY-MEMBER") {
				t.Fatalf("owner %s reached member data: %s", call.tool, text)
			}
		}
	}
	if len(stores.seen) != 0 {
		t.Fatalf("owner/system tools asked the member stores for %v", stores.seen)
	}
}
