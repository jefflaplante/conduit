package types

import (
	"context"
	"time"

	"conduit/internal/entities"
	"conduit/internal/principal"
)

// HomeService is the gateway's home device registry as the Home tool sees
// it (config `home`; docs/rich-client.md, "Home devices"). The gateway
// implements it; every method is safe to call when home devices are off
// (HomeStatus().Enabled false), and then lists nothing and refuses
// commands as unavailable.
type HomeService interface {
	// HomeEnabled reports whether home devices are running. It is cheap
	// (every tool call asks).
	HomeEnabled() bool
	// HomeStatus reports whether home devices are running and how, with
	// counts (for SelfTest and health; it asks the broker's status too).
	HomeStatus() HomeStatus
	// HomeList returns copies of the matching entities, sorted by id.
	HomeList(f entities.Filter) []entities.Entity
	// HomeGet returns a copy of one entity.
	HomeGet(id string) (entities.Entity, bool)
	// HomePrepare validates cmd against the registry and freezes it
	// (entities.Commander.Prepare). It also says whether the MQTT tool's
	// approval exemption covers the topic the command would be published
	// to; only a zigbee2mqtt command has such a topic.
	HomePrepare(cmd entities.Command) (HomePrepared, error)
	// HomeExecute runs a prepared command as the agent (Commander.Do with
	// OriginAgent and the frozen identity) and audits the outcome.
	HomeExecute(ctx context.Context, p entities.Prepared, caller HomeCaller) entities.Result
	// HomeAudit records an outcome the tool decided before HomeExecute
	// (refused, waiting for approval), through the same audit as every
	// entity command. It never carries a command value.
	HomeAudit(entity, action string, tier entities.Tier, result, detail string, caller HomeCaller)
}

// HomeStatus is the state of home devices.
type HomeStatus struct {
	// Enabled: home.enabled is on and the registry is running.
	Enabled bool
	// ReadOnly: mqtt.publish_allowed is off, so the MQTT sources'
	// entities (zigbee2mqtt) cannot be commanded. Always false when
	// MQTTUnused.
	ReadOnly bool
	// Connected: the MQTT broker is connected.
	Connected bool
	// MQTTUnused: no source reads MQTT (Home Assistant only), so the
	// broker and ReadOnly do not matter.
	MQTTUnused bool
	// HomeAssistant is the Home Assistant source; nil when none runs.
	HomeAssistant *HomeAssistantStatus
	// Counts of entities in the registry.
	Entities, Available, Controllable int
	// Zigbee2MQTT: a zigbee2mqtt source is configured. DevicesAt is when
	// its device list last arrived (zero: not yet).
	Zigbee2MQTT bool
	DevicesAt   time.Time
}

// HomeAssistantStatus is the state of the Home Assistant source.
type HomeAssistantStatus struct {
	// Connected: the WebSocket is up; commands need it.
	Connected bool
	// ReadOnly: home.home_assistant.read_only, so nothing is commanded.
	ReadOnly bool
}

// HomePrepared is a frozen command and what the approval gate needs.
type HomePrepared struct {
	entities.Prepared
	// Topic is the MQTT topic a zigbee2mqtt command is published to; ""
	// for any other source.
	Topic string
	// Exempt: Topic is set and the owner's MQTT approval settings would
	// let the MQTT tool publish to it without asking
	// (MQTTServiceStatus.PublishNeedsApproval false). The Home tool honours
	// it for interactive turns only: those settings also serve the owner's
	// own taps, and must not let a turn with no person in it switch a
	// device.
	Exempt bool
}

// HomeCaller is the turn that asked, for the audit. Set from the turn's
// context by the tool, never from model arguments.
type HomeCaller struct {
	SessionKey  string
	Source      string // the turn's origin, e.g. "telegram", "cron"
	Interactive bool
	// Principal is the turn's principal ID (principal.From), for the audit.
	Principal string
	// Approved: the command ran after a human approved it.
	Approved bool
}

// MemberHomeProvider is implemented by a HomeService that can give a
// household member their own view (multi-user phase 4): only the entities
// the owner granted them, every other id answered exactly like an unknown
// one, no approval exemption, and the member's own command limit.
// ToolServices.For uses it; a HomeService without it gives members no
// home devices.
type MemberHomeProvider interface {
	HomeFor(p principal.Principal) HomeService
}
