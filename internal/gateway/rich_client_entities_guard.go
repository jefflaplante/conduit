package gateway

import (
	"errors"
	"fmt"

	"conduit/internal/entities"
)

// Holding phase 0's raw MQTT actions to the entity tiers. An action node
// may publish a fixed topic and payload directly when the owner exempted
// the topic from approval (rich_client_action_mqtt.go). With home devices
// on, that publish must not get around what the entity control of the
// same device would ask for. Under the configured zigbee2mqtt base topic
// the guard fails closed: it ALLOWS only the command topic
// (<base>/<name>/set or /set/<attribute>) of a device that
//
//   - is in the current device list (so nothing passes before the first
//     list arrives) and derives at least one entity,
//   - has every derived entity in the registry (a device only partly in
//     it cannot be judged), and
//   - has no commandable entity that is not direct and controllable.
//     Entities with no command path at all (sensors, the power meter of a
//     plug) do not count; a locked or confirm-tier entity, or one the
//     policy makes uncontrollable (a lock not on control.allow, every
//     entity while publishing is off), refuses the whole device.
//
// Everything else under the base topic is REFUSED: bridge requests
// (permit join, remove or rename a device), devices the source does not
// know, /get, and state and availability topics (a message there would
// forge the state the entity controls show, or be applied to a device
// when it is announced). Topics outside the base topic are left to the
// exemption gate as before. The guard covers the one zigbee2mqtt instance
// configured (home.zigbee2mqtt.base_topic).
//
// A refusal is the tap path's mqtt_refused answer and audit
// (runDirectPublish); the error is for the log and the audit, and the
// client is told to use the device's own control.
func (h *homeEntities) mqttGuard(topic string) error {
	info := h.z2m.ClassifyTopic(topic)
	if !info.UnderBase {
		return nil
	}
	switch {
	case !info.DeviceList:
		return errors.New("no zigbee2mqtt device list has arrived yet")
	case info.Role == entities.TopicBridge:
		return errors.New("zigbee2mqtt bridge topics are never published directly")
	case info.Role == entities.TopicOther:
		return errors.New("the topic names no device the gateway knows")
	case info.Role != entities.TopicCommand:
		return fmt.Errorf("only a device's set topic may be published directly (this is %s)", info.Role)
	}
	for _, e := range info.Entities {
		if !e.InRegistry {
			return fmt.Errorf("the device's entity %s is not in the registry", e.ID)
		}
	}
	for _, e := range info.Entities {
		if !e.Commandable {
			continue // a sensor of the same device: nothing to command
		}
		if e.View.Tier != entities.TierDirect || !e.View.Controllable {
			return fmt.Errorf("the device has entity %s (tier %s, controllable %t): use its entity control",
				e.ID, e.View.Tier, e.View.Controllable)
		}
	}
	return nil
}
