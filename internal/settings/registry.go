// Package settings keeps runtime settings in gateway.db: config keys that
// do not need a restart are stored as rows that overlay config.json. The
// config file stays the base; for a registered key the database wins. A row
// is one config key path and its JSON value (or a tombstone that removes
// the key), sealed with an HMAC so a row written past the gateway is
// ignored.
//
// The package knows which keys may live here (the registry, in code) and
// who may write them (the tier); the gateway decides how a change is
// applied to the running process.
package settings

import "strings"

// Tier says who may change a runtime key while the gateway runs.
type Tier int

const (
	// TierAgent keys are low risk: the agent's update_config may change
	// them after the owner approves, as may every owner path.
	TierAgent Tier = iota + 1
	// TierOwner keys decide what the agent may do without asking. Only the
	// owner changes them: the host CLI, the in-process config editor or an
	// owner client. update_config refuses them.
	TierOwner
)

func (t Tier) String() string {
	if t == TierOwner {
		return "owner"
	}
	return "agent"
}

// providerFileOnly are the provider fields that identify or build a
// provider; they stay in the config file.
var providerFileOnly = map[string]bool{"name": true, "type": true, "claude_code": true}

// Classify reports whether the config key at path is a runtime key, and
// its tier. Paths are canonical (array elements by name).
func Classify(path []string) (Tier, bool) {
	if len(path) < 2 {
		return 0, false
	}
	switch path[0] {
	case "ai":
		switch path[1] {
		case "providers":
			if len(path) >= 4 && !providerFileOnly[path[3]] {
				return TierAgent, true
			}
		case "pricing_overrides", "call_log":
			return TierAgent, true
		case "smart_routing":
			if len(path) >= 3 && path[2] == "pricing_overrides" {
				return TierAgent, true
			}
		case "subagent_default_model":
			if len(path) == 2 {
				return TierAgent, true
			}
		}
	case "tool_policy":
		switch path[1] {
		case "classes", "recipients":
			return TierOwner, true
		case "default":
			if len(path) == 2 {
				return TierOwner, true
			}
		}
	}
	return 0, false
}

// Patterns lists the runtime keys for help texts and reports.
func Patterns() []Pattern {
	return []Pattern{
		{"ai.providers.<name>.<field>", TierAgent, "every provider field but name, type and claude_code"},
		{"ai.pricing_overrides", TierAgent, "model prices"},
		{"ai.smart_routing.pricing_overrides", TierAgent, "model prices (deprecated spelling)"},
		{"ai.call_log", TierAgent, "the provider call log"},
		{"ai.subagent_default_model", TierAgent, "default model of sub-agents"},
		{"tool_policy.classes", TierOwner, "allow, ask or deny per tool action class"},
		{"tool_policy.default", TierOwner, "decision for classes no entry matches"},
		{"tool_policy.recipients", TierOwner, "targets an ask-class action may reach without asking"},
	}
}

// Pattern is one registry entry as shown to people.
type Pattern struct {
	Key  string
	Tier Tier
	Doc  string
}

// ParseKey splits a dotted key as typed on a command line. A segment that
// itself contains dots (a model name, an action class) is written in
// double quotes: tool_policy.classes."message.dm".
func ParseKey(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
		case r == '.' && !quoted:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	out = append(out, cur.String())
	for _, seg := range out {
		if seg == "" {
			return nil
		}
	}
	return out
}

// FormatKey renders path so ParseKey reads it back.
func FormatKey(path []string) string {
	parts := make([]string, len(path))
	for i, seg := range path {
		if strings.Contains(seg, ".") {
			seg = `"` + seg + `"`
		}
		parts[i] = seg
	}
	return strings.Join(parts, ".")
}
