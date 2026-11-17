package config

import (
	"encoding/json"
	"testing"
)

func TestAgentBusInboxDefaults(t *testing.T) {
	// Phase-1 config blocks (no inbox fields) must keep working and get
	// inbox routing ON by default.
	var c Config
	if err := json.Unmarshal([]byte(`{"agentbus":{"enabled":true}}`), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ab, err := c.AgentBusOrDefaults()
	if err != nil {
		t.Fatalf("AgentBusOrDefaults() err: %v", err)
	}
	if !ab.InboxEnabledOrDefault() {
		t.Fatal("inbox_enabled unset must default to true")
	}
	if ab.InboxSpawnMaxActive != 0 {
		t.Fatalf("InboxSpawnMaxActive = %d, want 0 (tool applies its own default)", ab.InboxSpawnMaxActive)
	}
	if ab.InboxLogPath != "" {
		t.Fatalf("InboxLogPath = %q, want empty (tool applies its own default)", ab.InboxLogPath)
	}
}

func TestAgentBusInboxExplicitFalse(t *testing.T) {
	var c Config
	if err := json.Unmarshal([]byte(`{"agentbus":{"enabled":true,"inbox_enabled":false,"inbox_spawn_max_active":5,"inbox_log_path":"/tmp/x.jsonl"}}`), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ab, err := c.AgentBusOrDefaults()
	if err != nil {
		t.Fatalf("AgentBusOrDefaults() err: %v", err)
	}
	if ab.InboxEnabledOrDefault() {
		t.Fatal("explicit inbox_enabled=false must be honored")
	}
	if ab.InboxSpawnMaxActive != 5 {
		t.Fatalf("InboxSpawnMaxActive = %d, want 5", ab.InboxSpawnMaxActive)
	}
	if ab.InboxLogPath != "/tmp/x.jsonl" {
		t.Fatalf("InboxLogPath = %q, want /tmp/x.jsonl", ab.InboxLogPath)
	}
}

func TestAgentBusNilSectionSafe(t *testing.T) {
	var ab *AgentBusConfig
	if ab.InboxEnabledOrDefault() != true {
		t.Fatal("nil receiver must default to true (documented behavior)")
	}
}
