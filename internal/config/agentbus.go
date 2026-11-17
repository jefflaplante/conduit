package config

// AgentBusConfig configures the optional AgentBus tool (a2a/v1 agent bus
// client, github.com/jefflaplante/agentbus). It is inert unless the
// gateway is built with the with_agentbus build tag AND enabled is true.
// Connection material comes from the environment (AGENTBUS_BROKER_URL
// required, AGENTBUS_AGENT default "conduit-home", AGENTBUS_TOKEN), the
// same env-var pattern the UniFi tool uses for UNVR_URL/UNVR_API_KEY.
type AgentBusConfig struct {
	// Enabled controls whether the AgentBus tool is registered.
	Enabled bool `json:"enabled"`

	// Inbox enables phase-2 inbound routing (bd conduit-agentbus-client-tool-590o):
	// classifying envelopes that arrive on conduit's inbox by priority and
	// spawning sub-agents for high/normal ones. It defaults to true when
	// the agentbus tool is enabled; setting it false keeps conduit
	// send-only (inbound envelopes are journaled but never acted on).
	InboxEnabled *bool `json:"inbox_enabled,omitempty"`

	// InboxSpawnMaxActive bounds how many sub-agents inbound events may
	// spawn concurrently (0 -> default 2; negative treated as 0, meaning
	// overflow drops the event to the inbox log).
	InboxSpawnMaxActive int `json:"inbox_spawn_max_active,omitempty"`

	// InboxLogPath overrides the JSONL inbox journal location (default
	// os.TempDir()/agentbus-inbox.jsonl). Empty string disables journaling.
	InboxLogPath string `json:"inbox_log_path,omitempty"`
}

// InboxEnabledOrDefault reports whether inbound routing is on. The pointer
// form distinguishes "unset" (default true) from an explicit false, so a
// config block that predates phase 2 gets the new behavior without edits.
func (c *AgentBusConfig) InboxEnabledOrDefault() bool {
	if c == nil || c.InboxEnabled == nil {
		return true
	}
	return *c.InboxEnabled
}

// AgentBusOrDefaults returns the AgentBus config, applying defaults for a
// nil section so a missing agentbus block behaves as disabled.
func (c *Config) AgentBusOrDefaults() (*AgentBusConfig, error) {
	cfg := c.AgentBus
	return &cfg, nil
}
