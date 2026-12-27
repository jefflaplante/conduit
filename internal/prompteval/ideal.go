package prompteval

import (
	"encoding/json"
	"fmt"
	"os"

	"conduit/internal/ai"

	"gopkg.in/yaml.v3"
)

// IdealTurn is a good answer to a case, written by hand: rounds of tool
// calls and the reply. Tests use it to prove that a case can be passed with
// the tools a build has.
type IdealTurn struct {
	Rounds [][]map[string]map[string]any `yaml:"rounds"`
	Reply  string                        `yaml:"reply"`
}

// LoadIdealTurns reads ideal turns by case id.
func LoadIdealTurns(path string) (map[string]IdealTurn, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out map[string]IdealTurn
	return out, yaml.Unmarshal(raw, &out)
}

// Calls is a round's calls as a provider would return them.
func (t IdealTurn) Calls(round int) []ai.ToolCall {
	var out []ai.ToolCall
	for _, call := range t.Rounds[round] {
		for name, args := range call {
			raw, _ := json.Marshal(args)
			var decoded map[string]any
			_ = json.Unmarshal(raw, &decoded) // numbers as float64
			out = append(out, ai.ToolCall{ID: fmt.Sprintf("call-%d-%d", round, len(out)), Name: name, Args: decoded})
		}
	}
	return out
}

// CheckCalls returns what is wrong with a turn's calls by the capture's
// schemas, "" when all are valid.
func (t IdealTurn) CheckCalls(c *Capture) string {
	for i := range t.Rounds {
		for _, call := range t.Calls(i) {
			if bad := checkSchema(c, call); bad != "" {
				return call.Name + ": " + bad
			}
		}
	}
	return ""
}
