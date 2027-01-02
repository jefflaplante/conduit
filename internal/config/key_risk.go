package config

import "strings"

// KeyRisk is the deterministic classifier behind update_config's approval
// prompt. Every update needs the owner's approval anyway; KeyRisk marks the
// keys whose change can widen what the agent may do, or where its output
// goes, so the prompt can flag them. It is a fixed table, not a model, so
// content the agent read cannot argue a key into the benign bucket. When
// in doubt a key is sensitive.

// riskSections are top-level sections whose every key is security-
// sensitive, with the reason shown in the prompt.
var riskSections = map[string]string{
	"tools":           "tool enablement, sandbox or command policy",
	"tool_policy":     "tool action policy",
	"auth":            "authentication",
	"mcp":             "MCP server access",
	"ssh":             "SSH access to the gateway",
	"remote_ssh":      "remote command execution",
	"kubernetes":      "Kubernetes access",
	"allowed_origins": "WebSocket origins",
	"websocket":       "WebSocket access",
	"tailnet":         "which networks can reach the gateway",
	"tls":             "transport encryption and which interfaces accept clients",
	"lan":             "where clients connect to the gateway on the local network",
	"ratelimiting":    "rate limits",
	"channels":        "channels and who can talk to the agent",
	"secrets_file":    "credentials",
	"skills":          "skills (code and instructions the agent runs)",
	"tui":             "terminal UI access",
	"database":        "database location",
	"data_dir":        "data location",
	"workspace":       "files loaded into the agent's prompt",
	"agent_heartbeat": "unattended runs and where alerts go",
	"heartbeat":       "unattended runs",
	"maintenance":     "data retention",
	"threads":         "how long archived conversations are kept and what summarising them may cost",
	"home":            "device control",
	"cameras":         "security cameras and where their pictures come from",
	"plugins":         "programs the gateway runs as agent tools (the owner edits it in the config file)",
	"push":            "where notifications about your conversations are sent, and with which Apple credential (the owner edits it in the config file)",
}

// riskKeySubstrings mark a key anywhere in a path.
var riskKeySubstrings = []struct{ sub, reason string }{
	{"approval", "human approval"},
	{"exempt", "human approval"},
	{"sandbox", "sandbox"},
	{"denylist", "command policy"},
	{"allowlist", "allowlist"},
	{"allowed_", "allowlist"},
	{"blocked_", "blocklist"},
	{"require_auth", "authentication"},
	{"pairing", "who can talk to the agent"},
	{"owner", "who counts as the owner"},
	{"publish_allowed", "device control"},
	{"alert_target", "where alerts go"},
}

// KeyRisk returns why changing the key at path is security-sensitive, or
// "" when it is not. path is a canonical key path (JoinPath segments).
func KeyRisk(path []string) string {
	if len(path) == 0 {
		return ""
	}
	// What home devices the agent and clients may switch, and how. Refused
	// by update_config outright (HomeSafetyChanged); classified here too
	// so every prompt that shows the key flags it.
	if IsHomeSafetyKey(path) {
		if len(path) > 1 && strings.EqualFold(path[1], "home_assistant") {
			return "home device control: the Home Assistant connection and device selection (where the token and every command go, which devices can be switched; the owner edits it in the config file)"
		}
		return "home device safety policy (what may be switched without asking; the owner edits it in the config file)"
	}
	if len(path) > 1 && strings.EqualFold(path[0], "maintenance") && strings.EqualFold(path[1], "backups") {
		return "where archives containing secrets are written (the owner edits dir and no_secrets in the config file)"
	}
	if IsRetentionKey(path) {
		return "whether and how soon data is deleted for good by age (the owner edits it in the config file)"
	}
	if IsThreadDeletionKey(path) {
		return "whether and when archived conversations may be deleted for good (the owner edits it in the config file)"
	}
	// Which chains a swipe may run with no turn and no prompt. Refused by
	// update_config outright; classified here too. A change to the bare
	// "surface" or "surface.list" object can carry the list, so it is
	// flagged as well.
	if IsTapChainsKey(path) {
		return "the old list of chains a tap may run (no longer used: the owner approves a chain with `conduit chain approve`)"
	}
	if IsListAgentKey(path) {
		return "how soon and how often list row actions run the agent (a cost limit)"
	}
	if r, ok := riskSections[strings.ToLower(path[0])]; ok {
		return r
	}
	for i, seg := range path {
		s := strings.ToLower(seg)
		if IsSecretKey(s) {
			return "credential"
		}
		if s == "auth" {
			return "authentication"
		}
		if s == "base_url" || s == "broker_url" || s == "url" || strings.HasSuffix(s, "_url") || s == "site" {
			return "where requests and data are sent"
		}
		// Turning an integration with write actions on or off.
		if s == "enabled" && i == 1 {
			switch strings.ToLower(path[0]) {
			case "mqtt", "pagerduty", "datadog", "mcp", "remote_ssh", "kubernetes":
				return "enables an integration that can act"
			}
		}
		for _, k := range riskKeySubstrings {
			if strings.Contains(s, k.sub) {
				return k.reason
			}
		}
	}
	return ""
}
