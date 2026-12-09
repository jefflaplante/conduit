package gateway

import (
	"fmt"

	"conduit/internal/entities"
)

// Holding phase 0's raw MQTT actions to the entity tiers. An action node
// may publish a fixed topic and payload directly when the owner exempted
// the topic from approval (rich_client_action_mqtt.go). With home devices
// on, that publish must not get around what the entity control of the
// same device would ask for, so the direct path refuses:
//
//   - anything under <base>/bridge: zigbee2mqtt's own requests (permit
//     joining, remove or rename a device, restart), always;
//   - <base>/<known device>/set (and /set/<attribute>) unless every entity
//     of that device is direct and controllable: a cover, a lock or any
//     other guarded entity goes through its entity control, which
//     confirms;
//   - <base>/<known device> and its /availability: a message there would
//     forge the state the device's entity controls show.
//
// Topics outside the base topic and topics of devices zigbee2mqtt has not
// announced are left to the exemption gate as before. A refusal is the
// tap path's mqtt_refused answer and audit (runDirectPublish).

// mqttGuard is installed as actionMQTT.guard when the zigbee2mqtt source
// is configured. The error is for the log and the audit; the client is
// told to use the device's own control.
func (h *homeEntities) mqttGuard(topic string) error {
	role, list := h.z2m.ClassifyTopic(topic)
	switch role {
	case entities.TopicBridge:
		return fmt.Errorf("zigbee2mqtt bridge topics are never published directly")
	case entities.TopicDeviceState:
		return fmt.Errorf("the topic is a known device's state topic")
	case entities.TopicCommand:
		if len(list) == 0 {
			return fmt.Errorf("the device's entities are not in the registry")
		}
		for _, e := range list {
			if e.Tier != entities.TierDirect || !e.Controllable {
				return fmt.Errorf("the device has entity %s (tier %s, controllable %t): use its entity control", e.ID, e.Tier, e.Controllable)
			}
		}
	}
	return nil
}
