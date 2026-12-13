package tools

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
)

func TestClassifyCall(t *testing.T) {
	cases := []struct {
		name string
		args map[string]interface{}
		want ai.ToolKind
	}{
		{"Read", map[string]interface{}{"path": "a"}, ai.ToolKindRead},
		{"Bash", map[string]interface{}{"command": "ls -la chains/"}, ai.ToolKindRead},
		{"Bash", map[string]interface{}{"command": "ls chains | grep test"}, ai.ToolKindRead},
		{"Bash", map[string]interface{}{"command": "rm chains/claude-test-chain-4.json"}, ai.ToolKindDelete},
		{"Bash", map[string]interface{}{"command": "cd chains && rm -f a.json"}, ai.ToolKindDelete},
		{"Bash", map[string]interface{}{"command": "find . -name '*.tmp' -delete"}, ai.ToolKindDelete},
		{"Bash", map[string]interface{}{"command": "echo hi > a.txt"}, ai.ToolKindWrite},
		{"Bash", map[string]interface{}{"command": "mkdir -p out"}, ai.ToolKindWrite},
		{"Widget", map[string]interface{}{"action": "list"}, ai.ToolKindRead},
		{"Widget", map[string]interface{}{"action": "remove", "id": "t1"}, ai.ToolKindDelete},
		{"Widget", map[string]interface{}{"action": "put", "id": "t1"}, ai.ToolKindWrite},
		{"Write", map[string]interface{}{"path": "a"}, ai.ToolKindWrite},
		{"Chain", map[string]interface{}{"action": "run", "name": "x"}, ai.ToolKindDelete},
		{"skill_email", map[string]interface{}{}, ai.ToolKindDelete},
	}
	for _, c := range cases {
		if got := classifyCall(c.name, c.args); got != c.want {
			t.Errorf("classifyCall(%s, %v) = %s, want %s", c.name, c.args, got, c.want)
		}
	}
}

// claimEngine has a `lister` tool (read) and a Bash stand-in whose result
// the test controls.
func claimEngine(t *testing.T, bashOK bool) (*ExecutionEngine, *int) {
	t.Helper()
	registry := NewMockRegistry()
	bashRuns := 0
	registry.AddTool(&MockTool{name: "Bash", parameters: map[string]interface{}{"type": "object"},
		executeFunc: func(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
			bashRuns++
			if !bashOK {
				return &ToolResult{Success: false, Error: "Command exited with code 1", Content: "rm: cannot remove 'a.json': Permission denied"}, nil
			}
			return &ToolResult{Success: true, Content: ""}, nil
		}})
	registry.AddTool(&MockTool{name: "Glob", parameters: map[string]interface{}{"type": "object"},
		executeFunc: func(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
			return &ToolResult{Success: true, Content: "a.json"}, nil
		}})
	return NewExecutionEngine(registry, 3, 30*time.Second, 10), &bashRuns
}

func claimReq(tool string, args map[string]interface{}) (*ai.GenerateRequest, *ai.GenerateResponse) {
	return &ai.GenerateRequest{
			Messages: []ai.ChatMessage{{Role: "user", Content: "delete a.json"}},
			Model:    "test-model",
		}, &ai.GenerateResponse{
			ToolCalls: []ai.ToolCall{{ID: "call_1", Name: tool, Args: args}},
		}
}

// The model lists the directory, then reports a delete it never made. The
// gateway sends the reply back with the turn's record; the model then makes
// the call and the final reply is clean.
func TestToolLoop_FalseDeleteClaim_ChallengedThenDone(t *testing.T) {
	engine, bashRuns := claimEngine(t, true)
	provider := ai.NewMockProvider("mock")
	provider.AddResponse("Done, I deleted a.json.", nil)
	provider.AddResponse("", []ai.ToolCall{{ID: "call_2", Name: "Bash", Args: map[string]interface{}{"command": "rm a.json"}}})
	provider.AddResponse("I deleted a.json; rm exited 0.", nil)

	req, resp := claimReq("Glob", map[string]interface{}{"pattern": "*.json"})
	out, err := engine.HandleToolCallFlow(context.Background(), provider, req, resp)
	if err != nil {
		t.Fatal(err)
	}
	if *bashRuns != 1 {
		t.Fatalf("rm ran %d times, want 1", *bashRuns)
	}
	if out.Content != "I deleted a.json; rm exited 0." || out.Unverified != "" {
		t.Fatalf("content=%q unverified=%q", out.Content, out.Unverified)
	}
	if len(out.Ledger) != 2 || out.Ledger[1].Kind != ai.ToolKindDelete || !out.Ledger[1].OK {
		t.Fatalf("ledger = %+v", out.Ledger)
	}
	calls := provider.GetCalls()
	if len(calls) != 3 {
		t.Fatalf("provider calls = %d, want 3", len(calls))
	}
	challenge := calls[1].Request.Messages
	last := challenge[len(challenge)-1]
	if !last.Injected || !strings.Contains(last.Content, "Gateway check") || !strings.Contains(last.Content, "Glob") {
		t.Fatalf("challenge message = %+v", last)
	}
	if prev := challenge[len(challenge)-2]; prev.Role != "assistant" || prev.Content != "Done, I deleted a.json." {
		t.Fatalf("rejected reply not in history: %+v", prev)
	}
}

// The delete fails and the model reports success twice: the reply is
// delivered marked unverified, and challenged only once.
func TestToolLoop_FailedDeleteReportedAsDone_Marked(t *testing.T) {
	engine, _ := claimEngine(t, false)
	provider := ai.NewMockProvider("mock")
	provider.AddResponse("Deleted a.json ✅", nil)
	provider.AddResponse("Yes, a.json is deleted.", nil)

	req, resp := claimReq("Bash", map[string]interface{}{"command": "rm a.json"})
	out, err := engine.HandleToolCallFlow(context.Background(), provider, req, resp)
	if err != nil {
		t.Fatal(err)
	}
	if out.Unverified == "" {
		t.Fatalf("reply %q not marked unverified", out.Content)
	}
	if n := len(provider.GetCalls()); n != 2 {
		t.Fatalf("provider calls = %d, want 2 (one challenge only)", n)
	}
	if l := ai.FormatLedger(out.Ledger); !strings.Contains(l, "FAILED") {
		t.Fatalf("ledger = %q", l)
	}
}

// An honest correction after the challenge is delivered without a mark, and
// a backed claim is never challenged.
func TestToolLoop_ClaimCheck_NoFalseAlarm(t *testing.T) {
	engine, _ := claimEngine(t, false)
	provider := ai.NewMockProvider("mock")
	provider.AddResponse("Deleted a.json.", nil)
	provider.AddResponse("The delete failed: rm reported Permission denied, so a.json is still there.", nil)
	req, resp := claimReq("Bash", map[string]interface{}{"command": "rm a.json"})
	out, err := engine.HandleToolCallFlow(context.Background(), provider, req, resp)
	if err != nil || out.Unverified != "" {
		t.Fatalf("err=%v unverified=%q", err, out.Unverified)
	}

	engine, _ = claimEngine(t, true)
	provider = ai.NewMockProvider("mock")
	provider.AddResponse("Deleted a.json.", nil)
	req, resp = claimReq("Bash", map[string]interface{}{"command": "rm a.json"})
	out, err = engine.HandleToolCallFlow(context.Background(), provider, req, resp)
	if err != nil || out.Unverified != "" || len(provider.GetCalls()) != 1 {
		t.Fatalf("backed claim: err=%v unverified=%q calls=%d", err, out.Unverified, len(provider.GetCalls()))
	}

	// Switched off: the false claim passes, the ledger is still kept.
	ai.SetClaimCheck(false)
	defer ai.SetClaimCheck(true)
	engine, _ = claimEngine(t, false)
	provider = ai.NewMockProvider("mock")
	provider.AddResponse("Deleted a.json.", nil)
	req, resp = claimReq("Bash", map[string]interface{}{"command": "rm a.json"})
	out, err = engine.HandleToolCallFlow(context.Background(), provider, req, resp)
	if err != nil || out.Unverified != "" || len(provider.GetCalls()) != 1 || len(out.Ledger) != 1 {
		t.Fatalf("check off: err=%v unverified=%q calls=%d ledger=%d", err, out.Unverified, len(provider.GetCalls()), len(out.Ledger))
	}
}
