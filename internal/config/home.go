package config

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"conduit/internal/entities"
	"conduit/internal/entities/ha"
)

// HomeConfig is the "home" section: home devices shown and controlled
// from rich clients (entity nodes, entity_state, entity_command; see
// docs/rich-client.md, "Home devices"). Off by default: with it off
// nothing is constructed and the gateway behaves as without it.
//
// The safety-relevant part (enabled, control, home_assistant) is the
// owner's alone: update_config refuses it (HomeSafetyChanged), the way it
// refuses tool_policy.
type HomeConfig struct {
	// Enabled turns the feature on. The zigbee2mqtt and mappings sources
	// require mqtt.enabled, and their commands mqtt.publish_allowed
	// (without it their entities are read-only). Home Assistant alone
	// needs no MQTT.
	Enabled bool `json:"enabled"`
	// Zigbee2MQTT configures the zigbee2mqtt source (base_topic, default
	// "zigbee2mqtt"; max_devices_bytes, 0 = 8 MiB; name; priority). Absent
	// or null: no zigbee2mqtt source.
	Zigbee2MQTT *entities.Z2MConfig `json:"zigbee2mqtt,omitempty"`
	// Mappings turn plain MQTT topics into read-only sensors.
	Mappings []entities.MappingConfig `json:"mappings,omitempty"`
	// HomeAssistant configures the Home Assistant source (url, token,
	// zigbee, domains, exclude, read_only, ...). A named field, never
	// embedded: ha.Config's MarshalJSON (token redacted) must not become
	// HomeConfig's. Absent or null: no Home Assistant source. The config
	// file is never written back from this struct: the token would become
	// the redaction placeholder (see Config.Save).
	HomeAssistant *ha.Config `json:"home_assistant,omitempty"`
	// Control is the safety policy: which domains and entities are direct,
	// confirm or locked, the allow list for locked entities and the
	// command rate limits.
	Control entities.ControlConfig `json:"control,omitempty"`
}

// HomeAssistantEnabled reports whether a Home Assistant source is
// configured and enabled.
func (h *HomeConfig) HomeAssistantEnabled() bool {
	return h.HomeAssistant != nil && h.HomeAssistant.Enabled
}

// NeedsMQTT reports whether an MQTT-fed source is configured: zigbee2mqtt
// or mappings, or no Home Assistant source (then MQTT is the only way in,
// as before Home Assistant existed).
func (h *HomeConfig) NeedsMQTT() bool {
	return h.Zigbee2MQTT != nil || len(h.Mappings) > 0 || !h.HomeAssistantEnabled()
}

// Validate checks the section when it is enabled: MQTT must be on when an
// MQTT source is configured, and the policy, the zigbee2mqtt config, the
// mappings and the Home Assistant config must build, so a bad config
// fails at startup and not at the first tap.
func (h *HomeConfig) Validate(mqtt MQTTConfig) error {
	if !h.Enabled {
		return nil
	}
	if h.NeedsMQTT() && !mqtt.Enabled {
		return errors.New("home.enabled requires mqtt.enabled: zigbee2mqtt and mappings are read and controlled over MQTT (Home Assistant alone needs no MQTT)")
	}
	if _, err := entities.NewPolicy(h.Control); err != nil {
		return fmt.Errorf("home.%s", strings.TrimPrefix(err.Error(), "entities: "))
	}
	if h.Zigbee2MQTT != nil {
		if err := h.Zigbee2MQTT.Validate(); err != nil {
			return fmt.Errorf("home.zigbee2mqtt: %s", strings.TrimPrefix(err.Error(), "entities: "))
		}
	}
	if err := entities.ValidateMappings(h.Mappings); err != nil {
		return fmt.Errorf("home.mappings: %s", strings.TrimPrefix(err.Error(), "entities: "))
	}
	if h.HomeAssistant != nil {
		if err := h.HomeAssistant.Validate(); err != nil {
			return fmt.Errorf("home.%s", err.Error())
		}
		if h.HomeAssistant.Enabled && h.HomeAssistant.Zigbee == ha.ZigbeeViaHA && h.Zigbee2MQTT != nil {
			return fmt.Errorf("home.home_assistant.zigbee is %q while home.zigbee2mqtt is configured: every Zigbee device would appear twice, under two ids. "+
				"Remove home.zigbee2mqtt, or set home.home_assistant.zigbee to %q", ha.ZigbeeViaHA, ha.ZigbeeViaZ2M)
		}
	}
	return nil
}

// HomeSafetyChanged reports whether home.enabled, anything under
// home.control or anything under home.home_assistant differs between two
// configs. update_config refuses such a change: compared on the parsed
// configs, so no spelling, nesting, case or delete of the parent section
// hides one. home_assistant is refused whole: its url decides where the
// token and every command go, ca_file whom TLS trusts, and zigbee,
// domains, exclude, include_diagnostic, read_only and enabled which
// devices can be switched.
func HomeSafetyChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	return old.Home.Enabled != next.Home.Enabled ||
		!reflect.DeepEqual(old.Home.Control, next.Home.Control) ||
		!reflect.DeepEqual(old.Home.HomeAssistant, next.Home.HomeAssistant)
}

// IsHomeSafetyKey reports whether a config key path is home.enabled,
// home.control or below, home.home_assistant or below, or the whole home
// section.
func IsHomeSafetyKey(path []string) bool {
	if len(path) == 0 || !strings.EqualFold(path[0], "home") {
		return false
	}
	return len(path) == 1 || strings.EqualFold(path[1], "enabled") || strings.EqualFold(path[1], "control") ||
		strings.EqualFold(path[1], "home_assistant")
}
