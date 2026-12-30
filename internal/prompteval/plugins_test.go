package prompteval

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"conduit/internal/ai"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadManifests(t *testing.T) {
	ms, err := loadManifests("")
	require.NoError(t, err)
	assert.Len(t, ms, 9)
	ms, err = loadManifests(PluginsNone)
	require.NoError(t, err)
	assert.Empty(t, ms)

	dir := t.TempDir()
	_, err = loadManifests(dir)
	assert.ErrorContains(t, err, "no manifests")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.json"), []byte(`{"name":"acme"}`), 0o600))
	ms, err = loadManifests(dir)
	require.NoError(t, err)
	assert.Contains(t, ms, "acme")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"name":"../x"}`), 0o600))
	_, err = loadManifests(dir)
	assert.Error(t, err)
}

// A turn through Plugin is answered as the gateway answers it, and scored
// by the tools it really called.
func TestRunner_OnDemand(t *testing.T) {
	c := testCapture("one")
	c.Tools = append(c.Tools, ai.Tool{Name: "Plugin", Parameters: map[string]any{}})
	c.OnDemand = []ai.Tool{{Name: "acme_add", Description: "Add.", Parameters: map[string]any{
		"properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []any{"text"}}}}
	cs := &Case{ID: "x", User: "add milk",
		World:  []Script{{Match: Match{Tool: "acme_add", Args: "milk"}, Result: "added"}},
		Expect: Expect{Calls: []Match{{Tool: "acme_add", Args: "milk"}}}}
	require.NoError(t, cs.compile())

	turns := []map[string]any{
		{"action": "describe", "tools": []any{"acme_add"}},
		{"action": "call", "tool": "acme_add", "args": map[string]any{}},
		{"action": "call", "tool": "acme_add", "args": map[string]any{"text": "milk"}},
	}
	var results []string
	round := 0
	m := model(func(req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		if last := req.Messages[len(req.Messages)-1]; last.Role == "tool" {
			results = append(results, last.Content)
		}
		if round == len(turns) {
			return say("Done.")
		}
		round++
		return &ai.GenerateResponse{ToolCalls: []ai.ToolCall{{ID: "c", Name: "Plugin", Args: turns[round-1]}}}, nil
	})
	got := (&Runner{Provider: m, Model: "p/m"}).ask(context.Background(), c, cs)
	assert.True(t, got.Passed, "%v", got.Failures)
	assert.Zero(t, got.Unscripted)
	require.Len(t, got.Calls, 3)
	assert.Equal(t, []string{"Plugin", "Plugin", "acme_add"}, []string{got.Calls[0].Tool, got.Calls[1].Tool, got.Calls[2].Tool})
	assert.Empty(t, got.Calls[0].Invalid)
	assert.Contains(t, got.Calls[1].Invalid, "Missing text")
	require.Len(t, results, 3)
	assert.Contains(t, results[0], "Parameters: {")
	assert.Equal(t, "added", results[2])
}
