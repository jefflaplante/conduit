package gateway

// Holding phase 0's raw MQTT actions to the entity tiers. An action node
// may publish a fixed topic and payload directly when the owner exempted
// the topic from approval (rich_client_action_mqtt.go). With home devices
// on, that publish must not do what the entity control of the same device
// would not do without a confirmation, so under the configured zigbee2mqtt
// base topic the publish goes out only when entities.Z2M.CheckRawPublish
// allows it: the set topic of a device in the current device list, every
// entity of which is in the registry and direct, with at least one
// controllable commandable entity, setting only properties those entities
// govern (plus "transition"). Everything else under the base topic is
// refused, also before the first device list arrives; topics outside it
// are left to the exemption gate as before. The guard covers the one
// zigbee2mqtt instance configured (home.zigbee2mqtt.base_topic).
//
// A refusal is the tap path's error_response mqtt_refused, telling the
// client to use the device's own control; the audit record's result= is
// the precise reason (entities.RawPublishError, e.g. guard_unmapped_key).

// mqttGuard is installed as actionMQTT.guard when the zigbee2mqtt source
// is configured.
func (h *homeEntities) mqttGuard(topic string, payload []byte) error {
	return h.z2m.CheckRawPublish(topic, payload)
}
