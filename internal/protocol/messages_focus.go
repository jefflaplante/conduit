package protocol

import (
	"encoding/json"

	"conduit/internal/focus"
)

// Focus timer frames (docs/rich-client.md "Focus timer"). The gateway lists
// CapabilityFocusV1 in gateway_info.supports for owner connections. A
// client that declares it is sent focus_state after its hello and whenever
// another device changes the timer, and may send:
//
//   - focus_get {device_id}: names the install behind this connection, and
//     asks for the state again. focus_state.
//   - focus_update: a change, made from base_rev. focus_result: ok, or
//     conflict with the state it lost to.
//   - focus_activity_token: an ActivityKit push token of this install (an
//     empty token forgets it). focus_result.

// CapabilityFocusV1 is declared by clients that share the focus timer.
const CapabilityFocusV1 = "focus.v1"

const (
	TypeFocusGet           MessageType = "focus_get"
	TypeFocusUpdate        MessageType = "focus_update"
	TypeFocusActivityToken MessageType = "focus_activity_token"
	TypeFocusState         MessageType = "focus_state"
	TypeFocusResult        MessageType = "focus_result"
)

// FocusGet asks for the timer.
type FocusGet struct {
	BaseMessage
	DeviceID string `json:"device_id"`
}

// FocusUpdate is one change.
type FocusUpdate struct {
	BaseMessage
	RequestID string `json:"request_id"`
	OpID      string `json:"op_id"`
	BaseRev   int64  `json:"base_rev"`
	// ActedAt is when the person did it, ms since 1970.
	ActedAt  int64  `json:"acted_at"`
	DeviceID string `json:"device_id"`
	// CountOnly: only the day's count goes up.
	CountOnly bool        `json:"count_only,omitempty"`
	State     focus.State `json:"state"`
}

// FocusActivityToken registers a Live Activity push token.
type FocusActivityToken struct {
	BaseMessage
	RequestID   string `json:"request_id"`
	DeviceID    string `json:"device_id"`
	Kind        string `json:"kind"` // start | update
	Token       string `json:"token"`
	Environment string `json:"environment"`
	Topic       string `json:"topic"` // the app's bundle id
	ActivityID  string `json:"activity_id,omitempty"`
}

// FocusSnapshot is the timer in focus_state and focus_result. Rev 0 (no
// state) means nobody has used it yet.
type FocusSnapshot struct {
	Rev     int64  `json:"rev"`
	By      string `json:"by,omitempty"`
	ActedAt int64  `json:"acted_at,omitempty"`
	OpID    string `json:"op_id,omitempty"`
	// Now is the gateway's clock, ms since 1970.
	Now   int64        `json:"now"`
	State *focus.State `json:"state,omitempty"`
}

// FocusState carries the timer.
type FocusState struct {
	BaseMessage
	FocusSnapshot
}

// FocusResult answers focus_update and focus_activity_token. Code is one of
// conflict, invalid_request, unsupported_topic, unsupported_environment,
// rate_limited, not_allowed, unavailable.
type FocusResult struct {
	BaseMessage
	RequestID string `json:"request_id"`
	OK        bool   `json:"ok"`
	Code      string `json:"code,omitempty"`
	Message   string `json:"message,omitempty"`
	FocusSnapshot
}

// parseFocusFrame decodes the client -> gateway focus frames; ok is false
// for any other type.
func parseFocusFrame(t MessageType, data []byte) (interface{}, bool, error) {
	var msg interface{}
	switch t {
	case TypeFocusGet:
		msg = &FocusGet{}
	case TypeFocusUpdate:
		msg = &FocusUpdate{}
	case TypeFocusActivityToken:
		msg = &FocusActivityToken{}
	default:
		return nil, false, nil
	}
	if err := json.Unmarshal(data, msg); err != nil {
		return nil, true, err
	}
	return msg, true, nil
}
