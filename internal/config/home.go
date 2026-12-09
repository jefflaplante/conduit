package config

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"conduit/internal/entities"
)

// HomeConfig is the "home" section: home devices shown and controlled
// from rich clients (entity nodes, entity_state, entity_command; see
// docs/rich-client.md, "Home devices"). Off by default: with it off
// nothing is constructed and the gateway behaves as without it.
//
// The safety-relevant part (enabled, control) is the owner's alone:
// update_config refuses it (HomeSafetyChanged), the way it refuses
// tool_policy.
type HomeConfig struct {
	// Enabled turns the feature on. It requires mqtt.enabled; commands
	// also require mqtt.publish_allowed (without it every entity is
	// read-only).
	Enabled bool `json:"enabled"`
	// Zigbee2MQTT configures the zigbee2mqtt source (base_topic, default
	// "zigbee2mqtt"; max_devices_bytes, 0 = 8 MiB; name; priority). Absent
	// or null: no zigbee2mqtt source, mappings only.
	Zigbee2MQTT *entities.Z2MConfig `json:"zigbee2mqtt,omitempty"`
	// Mappings turn plain MQTT topics into read-only sensors.
	Mappings []entities.MappingConfig `json:"mappings,omitempty"`
	// Control is the safety policy: which domains and entities are direct,
	// confirm or locked, the allow list for locked entities and the
	// command rate limits.
	Control entities.ControlConfig `json:"control,omitempty"`
}

// Validate checks the section when it is enabled: MQTT must be on, and the
// policy, the zigbee2mqtt config and the mappings must build, so a bad
// config fails at startup and not at the first tap.
func (h *HomeConfig) Validate(mqtt MQTTConfig) error {
	if !h.Enabled {
		return nil
	}
	if !mqtt.Enabled {
		return errors.New("home.enabled requires mqtt.enabled: home devices are read and controlled over MQTT")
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
	return nil
}

// HomeSafetyChanged reports whether home.enabled or anything under
// home.control differs between two configs. update_config refuses such a
// change: compared on the parsed configs, so no spelling, nesting, case
// or delete of the parent section hides one.
func HomeSafetyChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	return old.Home.Enabled != next.Home.Enabled ||
		!reflect.DeepEqual(old.Home.Control, next.Home.Control)
}

// IsHomeSafetyKey reports whether a config key path is home.enabled,
// home.control or below, or the whole home section.
func IsHomeSafetyKey(path []string) bool {
	if len(path) == 0 || !strings.EqualFold(path[0], "home") {
		return false
	}
	return len(path) == 1 || strings.EqualFold(path[1], "enabled") || strings.EqualFold(path[1], "control")
}
