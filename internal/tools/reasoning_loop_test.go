package tools

import (
	"context"
	"testing"

	"conduit/internal/ai"
)

// The assistant message of a tool round carries the reply's thinking.
func TestHandleToolCallFlow_KeepsThinkingWithTheCall(t *testing.T) {
	engine := newChainTestEngine(t)
	p := ai.NewMockProvider("m")
	p.AddResponse("done", nil)
	r := &ai.Reasoning{Text: "plan", Field: "reasoning_content", Provider: "m"}
	initial := &ai.GenerateResponse{Reasoning: r, ToolCalls: []ai.ToolCall{{ID: "o", Name: "ok_a", Args: map[string]interface{}{}}}}
	if _, err := engine.HandleToolCallFlow(context.Background(), p, chainReq("go"), initial); err != nil {
		t.Fatal(err)
	}
	for _, m := range p.GetCalls()[0].Request.Messages {
		if len(m.ToolCalls) > 0 {
			if m.Reasoning != r {
				t.Errorf("thinking = %v, want %v", m.Reasoning, r)
			}
			return
		}
	}
	t.Fatal("no assistant message with the tool call")
}
