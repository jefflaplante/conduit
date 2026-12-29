package ha

import (
	"context"
	"fmt"
	"time"
)

// StateEvent is one entity's state as Home Assistant reports it: an entry
// of get_states (or GET /api/states), or the new_state of a state_changed
// event. Removed is set for a state_changed event whose new_state is null.
// Attributes are decoded JSON (numbers as float64 or json.Number) and are
// treated as untrusted: wrong types, nulls and huge values are dropped.
type StateEvent struct {
	EntityID   string
	State      string
	Attributes map[string]any
	// LastChanged is Home Assistant's own timestamp. The source does not
	// use it for the entity (the registry stamps its own time, so clients
	// never see a clock they cannot compare); it is kept for the transport
	// and for tests.
	LastChanged time.Time
	Removed     bool
}

// RegistryEntry is one row of config/entity_registry/list. Empty strings
// stand for HA's nulls.
type RegistryEntry struct {
	EntityID, UniqueID, Platform, DeviceID, AreaID, Name, OriginalName string
	DisabledBy, HiddenBy                                               string
	EntityCategory                                                     string
	// RegistryID is HA's own id of the row, which an automation may name
	// instead of the entity id.
	RegistryID string
}

// Device is one row of config/device_registry/list. Identifiers are HA's
// (domain, id) pairs, e.g. ["mqtt", "zigbee2mqtt_0x00158d0001"].
type Device struct {
	ID, Name, AreaID string
	Identifiers      [][2]string
}

// Area is one row of config/area_registry/list.
type Area struct{ ID, Name string }

// Caller performs one Home Assistant service call. The data map is built
// for this call only and may hold an alarm code: an implementation must
// never log it or put it into an error. Errors the source should classify
// are *CallError.
type Caller interface {
	CallService(ctx context.Context, domain, service string, data map[string]any) error
}

// ErrorKind classifies a failed service call. The transport decides the
// kind from what Home Assistant answered, so this package never matches
// on error text.
type ErrorKind int

// Error kinds.
const (
	// KindFailed: Home Assistant refused or failed the call for a reason
	// the transport did not recognize (also the zero value).
	KindFailed ErrorKind = iota
	// KindUnauthorized: the token was rejected (HTTP 401/403, or a
	// WebSocket auth_invalid / unauthorized result).
	KindUnauthorized
	// KindNotFound: the service or the entity does not exist.
	KindNotFound
	// KindUnavailable: Home Assistant is up but cannot reach the device,
	// or is starting (HTTP 502/503/504).
	KindUnavailable
	// KindTimeout: no answer in time.
	KindTimeout
	// KindNetwork: Home Assistant could not be reached.
	KindNetwork
	// KindWrongCode: the alarm panel rejected the code. Only from HA's
	// structured WebSocket error (translation_key "invalid_code").
	KindWrongCode
	// KindRejected: HA refused the call without saying why in a form the
	// transport can trust (e.g. an HTTP 400, where a rejected alarm code
	// cannot be told from any other validation error). internal/haclient
	// does not return it (it sends calls over the WebSocket only); it is
	// for transports without structured errors, and counts as a wrong
	// code for disarm.
	KindRejected
	// KindCodeRequired: the panel needs a code for this action and none
	// was given (translation_key "code_arm_required").
	KindCodeRequired
)

var kindNames = [...]string{"failed", "unauthorized", "not_found", "unavailable", "timeout", "network", "wrong_code",
	"rejected", "code_required"}

func (k ErrorKind) String() string {
	if k >= 0 && int(k) < len(kindNames) {
		return kindNames[k]
	}
	return "failed"
}

// CallError is what a transport returns for a failed service call. It
// carries no Home Assistant text: the response body can echo request data
// (an alarm code), so the transport classifies and drops it.
type CallError struct {
	Status int // HTTP status, 0 when there was no HTTP response (WebSocket, network)
	Kind   ErrorKind
}

func (e *CallError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("home assistant service call: %s (HTTP %d)", e.Kind, e.Status)
	}
	return "home assistant service call: " + e.Kind.String()
}
