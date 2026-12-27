package tools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"conduit/internal/ai"
)

type reasoningProvider struct{ requests [][]ai.ChatMessage }

func (p *reasoningProvider) Name() string { return "studio" }

func (p *reasoningProvider) GenerateResponse(_ context.Context, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
	p.requests = append(p.requests, append([]ai.ChatMessage(nil), req.Messages...))
	if len(p.requests) == 1 {
		return &ai.GenerateResponse{
			ToolCalls: []ai.ToolCall{{ID: "c2", Name: "Probe", Args: map[string]interface{}{}}},
			Reasoning: &ai.Reasoning{Text: "second thought"},
		}, nil
	}
	return &ai.GenerateResponse{Content: "All good."}, nil
}

// Every round of the loop carries the thinking of every round before it.
func TestToolLoopKeepsReasoning(t *testing.T) {
	engine, _ := codeTestEngine(t, []*fakeTool{{name: "Probe"}})
	p := &reasoningProvider{}
	_, err := engine.HandleToolCallFlow(context.Background(), p,
		&ai.GenerateRequest{Messages: []ai.ChatMessage{{Role: "user", Content: "check"}}},
		&ai.GenerateResponse{
			ToolCalls: []ai.ToolCall{{ID: "c1", Name: "Probe", Args: map[string]interface{}{}}},
			Reasoning: &ai.Reasoning{Text: "first thought"},
		})
	require.NoError(t, err)
	require.Len(t, p.requests, 2)
	var thoughts []string
	for _, m := range p.requests[1] {
		if m.Reasoning != nil {
			thoughts = append(thoughts, m.Reasoning.Text)
		}
	}
	assert.Equal(t, []string{"first thought", "second thought"}, thoughts)
}
