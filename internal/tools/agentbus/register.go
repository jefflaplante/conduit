//go:build with_agentbus

package agentbus

import (
	"conduit/internal/config"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// inboxConfigFromSection resolves the inbox routing config from the
// config.AgentBusConfig section. Unset fields fall back to the phase-2
// defaults: routing on, max 2 concurrent inbound spawns, journal at
// os.TempDir()/agentbus-inbox.jsonl.
func inboxConfigFromSection(section *config.AgentBusConfig) inboxConfig {
	cfg := defaultInboxConfig()
	if section == nil {
		return cfg
	}
	cfg.enabled = section.InboxEnabledOrDefault()
	if section.InboxSpawnMaxActive > 0 {
		cfg.spawnMaxActive = section.InboxSpawnMaxActive
	} else if section.InboxSpawnMaxActive < 0 {
		cfg.spawnMaxActive = 0 // negative = disable spawn bounding (unbounded)
	}
	if section.InboxLogPath != "" {
		cfg.logPath = section.InboxLogPath
	}
	return cfg
}

func init() {
	tools.RegisterOptional("AgentBus", func(services *types.ToolServices, cfg *config.Config) (types.Tool, error) {
		agentCfg, err := cfg.AgentBusOrDefaults()
		if err != nil {
			return nil, err
		}
		if !agentCfg.Enabled {
			return nil, nil // compiled in but disabled via config
		}
		ac, err := loadConfigFromOS()
		if err != nil {
			return nil, err
		}
		t, err := NewAgentBusTool(services, &ac)
		if err != nil {
			return nil, err
		}
		// Phase-2 inbound routing (bd conduit-agentbus-client-tool-590o):
		// build the inbox router from the config section + gateway
		// spawn service and replace the phase-1 fail-fast handler.
		t.setInboxRouter(newInboxRouter(inboxConfigFromSection(agentCfg), gatewayServiceAdapter{gw: services.Gateway}))
		return t, nil
	})
}
