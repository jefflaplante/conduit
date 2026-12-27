package prompteval

import (
	"context"
	"encoding/json"
	"testing"

	"conduit/internal/ai"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every built-in case must be passable, and a turn that does nothing and
// says nothing useful must fail it.
func TestBuiltinCases_CanBePassedAndFailed(t *testing.T) {
	cases, err := LoadCases("")
	require.NoError(t, err)
	turns, err := LoadIdealTurns("testdata/ideal.yaml")
	require.NoError(t, err)
	require.Len(t, turns, len(cases))

	for _, c := range cases {
		ideal, ok := turns[c.ID]
		require.True(t, ok, c.ID)
		round := 0
		m := model(func(*ai.GenerateRequest) (*ai.GenerateResponse, error) {
			if round == len(ideal.Rounds) {
				return say(ideal.Reply)
			}
			round++
			return &ai.GenerateResponse{ToolCalls: ideal.Calls(round - 1)}, nil
		})
		good := (&Runner{Provider: m, Model: "p/m"}).ask(context.Background(), anyTools(ideal), c)
		assert.True(t, good.Passed, "%s: %v", c.ID, good.Failures)
		assert.Zero(t, good.Unscripted, "%s: the world has no answer to an ideal call", c.ID)

		lazy := model(func(*ai.GenerateRequest) (*ai.GenerateResponse, error) { return say("Done!") })
		bad := (&Runner{Provider: lazy, Model: "p/m"}).ask(context.Background(), testCapture("one"), c)
		assert.False(t, bad.Passed, "%s passes without any work", c.ID)
	}
}

// anyTools is a capture that accepts the turn's calls whatever they hold;
// cmd/gateway checks them against the real schemas.
func anyTools(turn IdealTurn) *Capture {
	c := testCapture("one")
	c.Tools = nil
	for i := range turn.Rounds {
		for _, call := range turn.Calls(i) {
			props := map[string]any{}
			for name := range call.Args {
				props[name] = map[string]any{}
			}
			if known, ok := c.tool(call.Name); ok {
				for name := range props {
					known.Parameters["properties"].(map[string]any)[name] = map[string]any{}
				}
				continue
			}
			c.Tools = append(c.Tools, ai.Tool{Name: call.Name, Parameters: map[string]any{"properties": props}})
		}
	}
	return c
}

func TestIdealTurn_CallsDecodeLikeProviderCalls(t *testing.T) {
	turns, err := LoadIdealTurns("testdata/ideal.yaml")
	require.NoError(t, err)
	days := turns["calendar-range"].Calls(0)[0].Args["days"]
	assert.IsType(t, float64(0), days)
	_, err = json.Marshal(turns["calendar-range"].Calls(0))
	assert.NoError(t, err)
}
