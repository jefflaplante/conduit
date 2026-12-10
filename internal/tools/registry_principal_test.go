package tools

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/tools/debuglog"
	"conduit/internal/tools/types"
)

func memberCtx(t *testing.T) context.Context {
	t.Helper()
	p, err := principal.Member("m_ana")
	if err != nil {
		t.Fatal(err)
	}
	return principal.With(types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "sess-m"), p)
}

// allToolsRegistry registers every built-in tool the registry knows (with
// all services nil), enables them all, and swaps each for a counting fake
// of the same name, so the test proves the refusal happens before any tool
// code runs.
func allToolsRegistry(t *testing.T) (*Registry, map[string]*int64) {
	t.Helper()
	dir := t.TempDir()
	r := NewRegistry(config.ToolsConfig{Sandbox: config.SandboxConfig{WorkspaceDir: dir, AllowedPaths: []string{dir}}})
	r.SetServices(&types.ToolServices{})
	counts := map[string]*int64{}
	r.mu.Lock()
	names := []string{"SomeFutureTool", "skill_email_send", "Code", "Chain", "SessionsSpawn", "Device", "Bash"}
	for name := range r.tools {
		names = append(names, name)
	}
	for _, name := range names {
		n := new(int64)
		counts[name] = n
		name := name
		r.tools[name] = &fakeTool{name: name, fn: func(map[string]interface{}) (*types.ToolResult, error) {
			atomic.AddInt64(counts[name], 1)
			return &types.ToolResult{Success: true, Content: "ran " + name}, nil
		}}
		r.enabledTools[normalizeToolName(name)] = true
	}
	r.mu.Unlock()
	return r, counts
}

// PRIV-2 bypass test: a member's turn naming any tool outside the
// allowlist (including one registered after the allowlist was written) is
// refused at ExecuteTool and nothing runs; allowlisted tools run.
func TestExecuteTool_MemberDefaultDeny(t *testing.T) {
	r, counts := allToolsRegistry(t)
	ctx := memberCtx(t)
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	sort.Strings(names)
	allowed := map[string]bool{}
	for _, n := range principal.MemberTools() {
		allowed[n] = true
	}
	for _, name := range names {
		res, err := r.ExecuteTool(ctx, name, map[string]interface{}{})
		if allowed[name] {
			if err != nil || res == nil || !res.Success {
				t.Errorf("allowlisted %s refused: %+v %v", name, res, err)
			}
			continue
		}
		if err != nil || res == nil || res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "tool_disabled" {
			t.Errorf("%s: member call not refused: %+v %v", name, res, err)
		}
		if got := atomic.LoadInt64(counts[name]); got != 0 {
			t.Errorf("%s ran %d times for a member", name, got)
		}
	}
	// Case and underscore variants resolve like the registry does.
	for _, alias := range []string{"bash", "BASH", "sessions_spawn", "memory_search"} {
		if res, _ := r.ExecuteTool(ctx, alias, nil); res == nil || res.Success {
			t.Errorf("alias %q not refused", alias)
		}
	}
	// The owner and the system are unaffected.
	for _, p := range []principal.Principal{principal.Owner, principal.System} {
		res, err := r.ExecuteTool(principal.With(context.Background(), p), "Bash", map[string]interface{}{})
		if err != nil || !res.Success {
			t.Errorf("%s lost Bash: %+v %v", p, res, err)
		}
	}
	if res, _ := r.ExecuteTool(context.Background(), "Bash", map[string]interface{}{}); !res.Success {
		t.Error("a context without a principal lost Bash (system, unchanged)")
	}
}

// Code, Chain and every other path reach tools through executeSingle and
// ExecuteTool: a member's call of Code is refused before the script runs,
// and a member's inner call is refused too.
func TestExecuteSingle_MemberCannotReachDeniedToolsViaCode(t *testing.T) {
	var ran int64
	bash := &fakeTool{name: "Bash", fn: func(map[string]interface{}) (*types.ToolResult, error) {
		atomic.AddInt64(&ran, 1)
		return &types.ToolResult{Success: true}, nil
	}}
	e, _ := codeTestEngine(t, []*fakeTool{bash, echoTool("WebSearch")})
	ctx := memberCtx(t)
	res := runCode(t, e, ctx, `result = tools.Bash(command="cat /proc/self/environ")`)
	if res.Result == nil || res.Result.Success {
		t.Fatalf("member Code call was not refused: %+v", res.Result)
	}
	inner := e.executeSingle(ctx, ai.ToolCall{ID: "t2", Name: "Bash"})
	if inner.Result == nil || inner.Result.Success {
		t.Fatalf("member Bash call was not refused: %+v", inner.Result)
	}
	if ran != 0 {
		t.Fatalf("Bash ran %d times", ran)
	}
	// The owner's Code still reaches Bash.
	if res := runCode(t, e, principal.With(context.Background(), principal.Owner), `result = tools.Bash(command="true")`); res.Result == nil || !res.Result.Success {
		t.Fatalf("owner Code call failed: %+v", res.Result)
	}
}

type fakeGate struct {
	mu      sync.Mutex
	refuse  error
	records []string
}

func (g *fakeGate) AdmitMemberTool(_ context.Context, _ principal.Principal, _ string) error {
	return g.refuse
}

func (g *fakeGate) RecordMemberTool(_ context.Context, p principal.Principal, tool string, ok bool, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := p.ID + ":" + tool + ":" + reason
	if ok {
		s += ":ok"
	}
	g.records = append(g.records, s)
}

func TestExecuteTool_MemberGateQuotaAndAudit(t *testing.T) {
	r, counts := allToolsRegistry(t)
	gate := &fakeGate{}
	r.SetMemberToolGate(gate)
	ctx := memberCtx(t)

	if res, _ := r.ExecuteTool(ctx, "WebSearch", map[string]interface{}{}); !res.Success {
		t.Fatalf("WebSearch refused: %+v", res)
	}
	if res, _ := r.ExecuteTool(ctx, "Bash", nil); res.Success {
		t.Fatal("Bash allowed")
	}
	gate.refuse = errors.New("today's limit for this tool is used up")
	if res, _ := r.ExecuteTool(ctx, "WebSearch", map[string]interface{}{}); res.Success || res.ErrorDetails.Type != "rate_limited" {
		t.Fatalf("quota not applied: %+v", res)
	}
	if n := atomic.LoadInt64(counts["WebSearch"]); n != 1 {
		t.Fatalf("WebSearch ran %d times, want 1", n)
	}
	want := []string{"m_ana:WebSearch::ok", "m_ana:Bash:not_allowed", "m_ana:WebSearch:limit"}
	if len(gate.records) != len(want) {
		t.Fatalf("records = %v", gate.records)
	}
	for i := range want {
		if gate.records[i] != want[i] {
			t.Fatalf("records = %v, want %v", gate.records, want)
		}
	}
	// The owner's calls are not gated or recorded.
	gate.records = nil
	_, _ = r.ExecuteTool(principal.With(context.Background(), principal.Owner), "WebSearch", map[string]interface{}{})
	if len(gate.records) != 0 {
		t.Fatalf("owner call was recorded: %v", gate.records)
	}
}

func TestMaxToolRoundsPerTurn(t *testing.T) {
	e := NewExecutionEngine(nil, 1, time.Second, 25)
	if got := e.maxChainsFor(context.Background()); got != 25 {
		t.Fatalf("default = %d", got)
	}
	if got := e.maxChainsFor(WithMaxToolRounds(context.Background(), 12)); got != 12 {
		t.Fatalf("member cap = %d", got)
	}
	if got := e.maxChainsFor(WithMaxToolRounds(context.Background(), 40)); got != 25 {
		t.Fatalf("a cap cannot raise the engine limit: %d", got)
	}
}

// A member's tool calls never reach the owner's DebugLog ring buffer.
func TestDebugBufferSkipsMembers(t *testing.T) {
	e := NewExecutionEngine(nil, 1, time.Second, 25)
	e.SetDebugBuffer(debuglog.NewRingBuffer(10))
	if e.debugBufferFor(memberCtx(t)) != nil {
		t.Fatal("member turn got the debug buffer")
	}
	if e.debugBufferFor(principal.With(context.Background(), principal.Owner)) == nil {
		t.Fatal("owner turn lost the debug buffer")
	}
}
