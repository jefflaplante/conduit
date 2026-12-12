package protocol

// Tool policy frames (capability tool_policy.v1): an owner client shows
// the tool action policy table (allow, ask or deny per action class) and
// changes an entry with a tap. The table is a runtime setting kept in the
// gateway database; a change applies at once and is audited. Owner
// connections only; the agent has no path to these frames' effect.

// CapabilityToolPolicyV1 is declared by clients that show the tool policy
// table: they are sent tool_policy after client_hello and whenever the
// table changes, and may send tool_policy_set.
const CapabilityToolPolicyV1 = "tool_policy.v1"

const (
	// gateway -> client: the table
	TypeToolPolicy MessageType = "tool_policy"
	// client -> gateway: change one entry
	TypeToolPolicySet MessageType = "tool_policy_set"
)

// ToolPolicyEntry is one row of the table.
type ToolPolicyEntry struct {
	// Class is an action class or class prefix ("message.group", "email").
	Class string `json:"class"`
	// Decision is allow, ask or deny.
	Decision string `json:"decision"`
	// Source says where the entry comes from: "default" (built in),
	// "config" (config.json) or "database" (a runtime setting, which wins).
	Source string `json:"source"`
}

// ToolPolicy is the table as the gateway decides on it now. Classes is
// sorted by class and never null. RequestID is set on the copy that
// answers a tool_policy_set.
type ToolPolicy struct {
	BaseMessage
	RequestID string `json:"request_id,omitempty"`
	// Mode is "shadow" (decisions recorded; only taps enforce) or "off".
	Mode string `json:"mode"`
	// Default is the decision for a class no entry matches.
	Default string            `json:"default"`
	Classes []ToolPolicyEntry `json:"classes"`
	// Editable is false when the gateway cannot store runtime settings or
	// the policy is off; tool_policy_set is then refused.
	Editable bool `json:"editable"`
}

// ToolPolicySet changes one entry: Decision is allow, ask or deny, or ""
// to remove the entry (the built-in default for the class applies again).
// The reply is a tool_policy carrying RequestID, or an error_response with
// code policy_not_allowed, invalid_request or policy_failed.
type ToolPolicySet struct {
	BaseMessage
	RequestID string `json:"request_id,omitempty"`
	Class     string `json:"class"`
	Decision  string `json:"decision"`
}
