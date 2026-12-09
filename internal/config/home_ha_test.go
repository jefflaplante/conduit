package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/entities/ha"
)

const haTestToken = "ha-test-token-SECRET-4711" // leak-guard:allow (synthetic)

func setHAEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CONDUIT_TEST_HA_URL", "https://ha.example.com:8123")
	t.Setenv("CONDUIT_TEST_HA_TOKEN", haTestToken)
}

const haSection = `"home_assistant": {"enabled": true, "url": "${CONDUIT_TEST_HA_URL}", "token": "${CONDUIT_TEST_HA_TOKEN}"`

// Home Assistant alone needs no MQTT, and ${ENV} references in its url
// and token (a pointer field in HomeConfig) are expanded.
func TestHomeAssistantConfigParse(t *testing.T) {
	setHAEnv(t)
	cfg, err := Parse([]byte(homeDoc(`{"enabled": false}`, `{"enabled": true, `+haSection+`, "domains": ["light", "lock"], "read_only": true}}`)))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h := cfg.Home.HomeAssistant
	if h == nil || h.URL != "https://ha.example.com:8123" || h.Token != haTestToken || !h.ReadOnly || len(h.Domains) != 2 {
		t.Fatalf("home_assistant = %v", h)
	}
	if !cfg.Home.HomeAssistantEnabled() || cfg.Home.NeedsMQTT() {
		t.Errorf("enabled %v needs mqtt %v", cfg.Home.HomeAssistantEnabled(), cfg.Home.NeedsMQTT())
	}
	// The typed config never prints the token: not as JSON, not with %v.
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), haTestToken) || strings.Contains(cfg.Home.HomeAssistant.String(), haTestToken) {
		t.Error("the token is printed")
	}
	// Zigbee through Home Assistant is fine without a zigbee2mqtt source.
	if _, err := Parse([]byte(homeDoc(`{"enabled": false}`, `{"enabled": true, `+haSection+`, "zigbee": "home_assistant"}}`))); err != nil {
		t.Errorf("zigbee via home assistant alone: %v", err)
	}
	// Both sources, each taking its own devices.
	if _, err := Parse([]byte(homeDoc(homeMQTTOn, `{"enabled": true, "zigbee2mqtt": {}, `+haSection+`}}`))); err != nil {
		t.Errorf("both sources: %v", err)
	}
}

func TestHomeAssistantConfigValidation(t *testing.T) {
	setHAEnv(t)
	for _, tc := range []struct {
		name, mqtt, home, want string
	}{
		{"zigbee twice", homeMQTTOn, `{"enabled": true, "zigbee2mqtt": {}, ` + haSection + `, "zigbee": "home_assistant"}}`,
			"home.home_assistant.zigbee is \"home_assistant\" while home.zigbee2mqtt is configured"},
		{"mappings need mqtt", `{"enabled": false}`, `{"enabled": true, "mappings": [{"id": "sensor.x", "topic": "acme/x"}], ` + haSection + `}}`,
			"home.enabled requires mqtt.enabled"},
		{"zigbee2mqtt needs mqtt", `{"enabled": false}`, `{"enabled": true, "zigbee2mqtt": {}, ` + haSection + `}}`,
			"home.enabled requires mqtt.enabled"},
		{"placeholder token", `{"enabled": false}`, `{"enabled": true, "home_assistant": {"enabled": true, "url": "https://ha.example.com", "token": "[redacted]"}}`,
			"redaction placeholder"},
		{"unset token", `{"enabled": false}`, `{"enabled": true, "home_assistant": {"enabled": true, "url": "https://ha.example.com", "token": "${CONDUIT_TEST_HA_UNSET}"}}`,
			"home.home_assistant: token is empty"},
		{"bad url", `{"enabled": false}`, `{"enabled": true, "home_assistant": {"enabled": true, "url": "ftp://ha.example.com", "token": "x"}}`,
			"home.home_assistant: url scheme"},
		{"bad domain", `{"enabled": false}`, `{"enabled": true, ` + haSection + `, "domains": ["vacuum"]}}`, "home.home_assistant: domain"},
		{"disabled home assistant leaves mqtt required", `{"enabled": false}`, `{"enabled": true, "home_assistant": {"enabled": false}}`,
			"home.enabled requires mqtt.enabled"},
	} {
		_, err := Parse([]byte(homeDoc(tc.mqtt, tc.home)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), haTestToken) {
			t.Errorf("%s: the error carries the token", tc.name)
		}
	}
	// home.enabled off: nothing is checked.
	if _, err := Parse([]byte(homeDoc(`{"enabled": false}`, `{"enabled": false, "home_assistant": {"enabled": true, "url": "ftp://x"}}`))); err != nil {
		t.Errorf("disabled home validated: %v", err)
	}
}

func TestHomeAssistantKeysAreSafetyKeys(t *testing.T) {
	for _, path := range []string{"home.home_assistant", "home.home_assistant.url", "home.home_assistant.token",
		"home.home_assistant.zigbee", "home.home_assistant.domains", "home.home_assistant.exclude",
		"home.home_assistant.include_diagnostic", "home.home_assistant.enabled", "home.home_assistant.read_only",
		"home.home_assistant.ca_file", "home.home_assistant.priority", "home.home_assistant.max_entities",
		"Home.Home_Assistant.URL", "HOME.HOME_ASSISTANT.TOKEN"} {
		p := strings.Split(path, ".")
		if !IsHomeSafetyKey(p) {
			t.Errorf("IsHomeSafetyKey(%s) = false", path)
		}
		if r := KeyRisk(p); !strings.Contains(r, "home device control") {
			t.Errorf("KeyRisk(%s) = %q", path, r)
		}
	}
}

func TestHomeSafetyChangedHomeAssistant(t *testing.T) {
	base := func() *Config {
		return &Config{Home: HomeConfig{HomeAssistant: &ha.Config{Enabled: true, URL: "https://ha.example.com", Token: "a"}}}
	}
	if HomeSafetyChanged(base(), base()) {
		t.Fatal("equal configs")
	}
	for name, edit := range map[string]func(*Config){
		"url":                func(c *Config) { c.Home.HomeAssistant.URL = "https://evil.example.com" },
		"token":              func(c *Config) { c.Home.HomeAssistant.Token = "b" },
		"zigbee":             func(c *Config) { c.Home.HomeAssistant.Zigbee = ha.ZigbeeViaHA },
		"domains":            func(c *Config) { c.Home.HomeAssistant.Domains = []string{"lock"} },
		"exclude":            func(c *Config) { c.Home.HomeAssistant.Exclude = []string{"lock.*"} },
		"include_diagnostic": func(c *Config) { c.Home.HomeAssistant.IncludeDiagnostic = true },
		"enabled":            func(c *Config) { c.Home.HomeAssistant.Enabled = false },
		"read_only":          func(c *Config) { c.Home.HomeAssistant.ReadOnly = true },
		"ca_file":            func(c *Config) { c.Home.HomeAssistant.CAFile = "/tmp/ca.pem" },
		"removed":            func(c *Config) { c.Home.HomeAssistant = nil },
	} {
		next := base()
		edit(next)
		if !HomeSafetyChanged(base(), next) {
			t.Errorf("%s change missed", name)
		}
	}
	if !HomeSafetyChanged(&Config{}, base()) {
		t.Error("added section missed")
	}
}

// Save writes the parsed struct, which would turn the token into the
// redaction placeholder: it refuses.
func TestSaveRefusesHomeAssistantToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	c := Default()
	c.Home.HomeAssistant = &ha.Config{Enabled: true, URL: "https://ha.example.com", Token: haTestToken}
	if err := c.Save(path); err == nil {
		t.Fatal("Save wrote a config with a home_assistant token")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a file was written: %v", err)
	}
	c.Home.HomeAssistant = nil
	if err := c.Save(path); err != nil {
		t.Fatalf("default config: %v", err)
	}
}

// conduit config accept / the approval diff render the token redacted,
// whether the file holds a reference or a literal.
func TestConfigDiffHidesHomeAssistantToken(t *testing.T) {
	old := []byte(`{"home": {"home_assistant": {"url": "https://ha.example.com", "token": "${HA_TOKEN}"}}}`)
	next := []byte(`{"home": {"home_assistant": {"url": "https://ha2.example.com", "token": "` + haTestToken + `"}}}`)
	lines := DiffConfigFiles(old, next)
	if len(lines) != 2 {
		t.Fatalf("lines %+v", lines)
	}
	for _, l := range lines {
		if strings.Contains(l.Old+l.New, haTestToken) || strings.Contains(l.Old+l.New, "HA_TOKEN") && l.Path == "home.home_assistant.token" {
			t.Errorf("token shown: %+v", l)
		}
		if l.Risk == "" {
			t.Errorf("%s not flagged", l.Path)
		}
	}
	red, err := RedactedFile(next)
	if err != nil || strings.Contains(red, haTestToken) || !strings.Contains(red, RedactedValue) {
		t.Errorf("redacted file %q: %v", red, err)
	}
}
