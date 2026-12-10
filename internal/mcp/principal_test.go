package mcp

import (
	"context"
	"testing"
	"time"

	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Multi-user phase 0: an MCP call is the system principal, never the owner,
// even if the server's context somehow carried the owner.
func TestMCPToolCall_IsSystemPrincipal(t *testing.T) {
	var got principal.Principal
	var carried bool
	probe := &funcTool{name: "Probe", fn: func(ctx context.Context, _ map[string]interface{}) (*types.ToolResult, error) {
		got, carried = principal.From(ctx)
		return &types.ToolResult{Success: true, Content: "ok"}, nil
	}}
	reg := newMockRegistry(probe)
	for name, srv := range map[string]*Server{
		"engine":   NewServer(reg, 0, WithExecutor(newEngine(reg, 5*time.Second))),
		"registry": NewServer(reg, 0),
	} {
		t.Run(name, func(t *testing.T) {
			got, carried = principal.Principal{}, false
			callViaMCP(t, srv, "Probe", nil)
			if !carried || got != principal.System {
				t.Fatalf("MCP call principal = %+v (carried %v); want system", got, carried)
			}
		})
	}
}
