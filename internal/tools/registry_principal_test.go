package tools

import (
	"context"
	"errors"
	"fmt"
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
	// Memory, sharing, home, reminders and photos on, a skill shared: those tools are part of
	// their allowlist.
	return principal.WithSkills(principal.WithPhotos(principal.WithReminders(principal.WithHome(principal.WithSharing(principal.WithMemory(principal.With(types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "sess-m"), p), true), true), true), true), true), []principal.SkillInfo{{Name: "baking"}})
}

// Without the switch (a guest, or a limit of none) Reminders is refused
// before it runs, and it never exists for the owner.
func TestExecuteTool_RemindersSwitch(t *testing.T) {
	r, counts := allToolsRegistry(t)
	for _, ctx := range []context.Context{principal.WithReminders(memberCtx(t), false), principal.WithReminders(principal.With(context.Background(), principal.Owner), true), context.Background()} {
		if res, _ := r.ExecuteTool(ctx, "Reminders", map[string]interface{}{}); res == nil || res.Success {
			t.Errorf("ran: %+v", res)
		}
	}
	if n := atomic.LoadInt64(counts["Reminders"]); n != 0 {
		t.Fatalf("ran %d times", n)
	}
}

// Review M1: with the member's memory off, Notes, Brain and MemorySearch
// are refused before they run, like any tool outside the allowlist.
func TestExecuteTool_MemberMemoryOff(t *testing.T) {
	r, counts := allToolsRegistry(t)
	ctx := principal.WithMemory(memberCtx(t), false)
	for _, name := range []string{"Notes", "MemorySearch", "memory_search"} {
		res, _ := r.ExecuteTool(ctx, name, map[string]interface{}{})
		if res == nil || res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "tool_disabled" {
			t.Errorf("%s with memory off: %+v", name, res)
		}
	}
	if n := atomic.LoadInt64(counts["Notes"]) + atomic.LoadInt64(counts["MemorySearch"]); n != 0 {
		t.Fatalf("memory tools ran %d times with memory off", n)
	}
	if res, _ := r.ExecuteTool(ctx, "WebSearch", map[string]interface{}{}); !res.Success {
		t.Fatalf("WebSearch refused: %+v", res)
	}
}

// Phase 3: Shared and Relay run only with the turn's sharing switch: a
// member's with sharing on, the owner's once the household has members,
// never the system's. Refusals happen before the tool runs.
func TestExecuteTool_SharingSwitch(t *testing.T) {
	r, counts := allToolsRegistry(t)
	owner := principal.With(context.Background(), principal.Owner)
	refused := []context.Context{
		principal.WithSharing(memberCtx(t), false),
		owner,
		context.Background(),
		principal.WithSharing(context.Background(), true),
		principal.WithSharing(principal.With(context.Background(), principal.System), true),
	}
	for i, ctx := range refused {
		for _, name := range []string{"Shared", "Relay", "relay"} {
			res, _ := r.ExecuteTool(ctx, name, map[string]interface{}{})
			if res == nil || res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "tool_disabled" {
				t.Errorf("case %d: %s not refused: %+v", i, name, res)
			}
		}
	}
	if n := atomic.LoadInt64(counts["Shared"]) + atomic.LoadInt64(counts["Relay"]); n != 0 {
		t.Fatalf("household tools ran %d times without the switch", n)
	}
	for _, ctx := range []context.Context{memberCtx(t), principal.WithSharing(owner, true)} {
		for _, name := range []string{"Shared", "Relay"} {
			if res, _ := r.ExecuteTool(ctx, name, map[string]interface{}{}); res == nil || !res.Success {
				t.Errorf("%s refused with sharing on: %+v", name, res)
			}
		}
	}
	// The owner's other tools do not depend on the switch.
	if res, _ := r.ExecuteTool(owner, "Bash", map[string]interface{}{}); !res.Success {
		t.Fatal("owner lost Bash without a household")
	}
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
	names := []string{"SomeFutureTool", "skill_email_send", "Code", "Chain", "SessionsSpawn", "Device", "Bash", "Home"}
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
	for _, alias := range []string{"bash", "BASH", "sessions_spawn", "debug_log"} {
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
	// Member-only tools (Notes) are refused to the owner and the system
	// before they run.
	for _, ctx := range []context.Context{principal.With(context.Background(), principal.Owner), context.Background()} {
		res, _ := r.ExecuteTool(ctx, "notes", map[string]interface{}{})
		if res == nil || res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "tool_disabled" {
			t.Errorf("owner/system reached Notes: %+v", res)
		}
	}
	if n := atomic.LoadInt64(counts["Notes"]); n != 1 {
		t.Errorf("Notes ran %d times, want 1 (the member's call)", n)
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

// H1: a round guard that reports a spent budget ends the loop before the
// next round; the rounds already run stay counted.
func TestHandleToolCallFlow_RoundGuardStopsLoop(t *testing.T) {
	registry := NewMockRegistry()
	var ran int64
	registry.AddTool(&MockTool{name: "ok_a", parameters: map[string]interface{}{"type": "object"},
		executeFunc: func(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
			atomic.AddInt64(&ran, 1)
			return &ToolResult{Success: true, Content: "a"}, nil
		}})
	engine := NewExecutionEngine(registry, 1, 30*time.Second, 25)
	p := ai.NewMockProvider("m")
	call := []ai.ToolCall{{ID: "x", Name: "ok_a", Args: map[string]interface{}{}}}
	p.SetResponses([]ai.MockResponse{{ToolCalls: call}, {ToolCalls: call}, {ToolCalls: call}, {Content: "done"}})
	rounds := 0
	ctx := WithRoundGuard(context.Background(), func() string {
		rounds++
		if rounds > 2 {
			return "limit reached"
		}
		return ""
	})
	resp, err := engine.HandleToolCallFlow(ctx, p, chainReq("go"), &ai.GenerateResponse{ToolCalls: call})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "limit reached" {
		t.Fatalf("content = %q", resp.Content)
	}
	if got := atomic.LoadInt64(&ran); got != 2 {
		t.Fatalf("tool ran %d times, want 2", got)
	}
}

// H1(e): a member's round runs at most memberMaxFetchesPerRound WebFetch
// calls; the rest are refused in place, other tools are untouched.
func TestExecuteToolCalls_MemberFetchCap(t *testing.T) {
	registry := NewMockRegistry()
	var fetches int64
	registry.AddTool(&MockTool{name: "WebFetch", executeFunc: func(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
		atomic.AddInt64(&fetches, 1)
		return &ToolResult{Success: true}, nil
	}})
	registry.AddTool(&MockTool{name: "WebSearch"})
	engine := NewExecutionEngine(registry, 8, 30*time.Second, 25)
	var calls []ai.ToolCall
	for i := 0; i < 6; i++ {
		calls = append(calls, ai.ToolCall{ID: fmt.Sprint(i), Name: "WebFetch"})
	}
	calls = append(calls, ai.ToolCall{ID: "s", Name: "WebSearch"})
	res, err := engine.ExecuteToolCalls(memberCtx(t), calls)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != len(calls) || atomic.LoadInt64(&fetches) != memberMaxFetchesPerRound {
		t.Fatalf("%d results, %d fetches", len(res), fetches)
	}
	for i, r := range res {
		if r.ToolCall.ID != calls[i].ID {
			t.Fatalf("result %d is for call %s", i, r.ToolCall.ID)
		}
		refused := r.Result != nil && r.Result.ErrorDetails != nil && r.Result.ErrorDetails.Type == "rate_limited"
		if refused != (i >= memberMaxFetchesPerRound && i < 6) {
			t.Fatalf("call %d refused=%v", i, refused)
		}
	}
	// The owner is not capped.
	atomic.StoreInt64(&fetches, 0)
	if _, err := engine.ExecuteToolCalls(principal.With(context.Background(), principal.Owner), calls); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(&fetches) != 6 {
		t.Fatalf("owner fetches = %d", fetches)
	}
}

// Phase 4: with the member's home off, Home is refused before it runs.
func TestExecuteTool_MemberHomeOff(t *testing.T) {
	r, counts := allToolsRegistry(t)
	ctx := principal.WithHome(memberCtx(t), false)
	for _, name := range []string{"Home", "home"} {
		res, _ := r.ExecuteTool(ctx, name, map[string]interface{}{})
		if res == nil || res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "tool_disabled" {
			t.Errorf("%s with home off: %+v", name, res)
		}
	}
	if n := atomic.LoadInt64(counts["Home"]); n != 0 {
		t.Fatalf("Home ran %d times with home off", n)
	}
	if res, _ := r.ExecuteTool(memberCtx(t), "Home", map[string]interface{}{}); res == nil || !res.Success {
		t.Fatalf("Home with home on: %+v", res)
	}
}
