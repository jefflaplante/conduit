package protocol

import "encoding/json"

// Push notification frames (docs/push.md, docs/rich-client.md "Push
// notifications"). The gateway lists CapabilityPushV1 in
// gateway_info.supports when push is on and the connection's principal may
// use it (owner tokens, members with push on; never automation tokens). A
// client that declares it in client_hello may then send:
//
//   - push_presence {state: active|inactive}: whether the app is in front.
//     A push.v1 connection counts as looking only after it said active;
//     one that never declared push.v1 counts as looking while connected.
//     No answer.
//   - push_register: the app's APNs device token for this install, sent
//     after every hello once it holds one and again when anything in it
//     changes. Answered by push_result.
//   - push_unregister {device_id}: forget this install. push_result.
//   - push_test {device_id}: send a test notification. push_result.
//   - push_resolve {nid}: what a tapped notification opens. push_resolved.
//
// A connection that declared push.v1 but whose principal may not use push
// is answered push_result not_allowed (push_resolved found false).

// CapabilityPushV1 is declared by clients that register for push and
// report presence.
const CapabilityPushV1 = "push.v1"

const (
	TypePushPresence   MessageType = "push_presence"
	TypePushRegister   MessageType = "push_register"
	TypePushUnregister MessageType = "push_unregister"
	TypePushTest       MessageType = "push_test"
	TypePushResolve    MessageType = "push_resolve"
	TypePushResult     MessageType = "push_result"
	TypePushResolved   MessageType = "push_resolved"
)

// Push presence states.
const (
	PushActive   = "active"
	PushInactive = "inactive"
)

// PushPresence says whether the app is in front.
type PushPresence struct {
	BaseMessage
	State string `json:"state"`
}

// PushRegister registers an install's device token.
type PushRegister struct {
	BaseMessage
	RequestID string `json:"request_id"`
	// DeviceID is made once per install and kept by the app.
	DeviceID string `json:"device_id"`
	Platform string `json:"platform"` // ios | macos
	// Topic is the app's bundle id.
	Topic string `json:"topic"`
	// Environment is sandbox or production, read from the app's signature.
	Environment string `json:"environment"`
	// Token is the APNs device token in lowercase hex.
	Token      string          `json:"token"`
	DeviceName string          `json:"device_name,omitempty"`
	AppVersion string          `json:"app_version,omitempty"`
	OSVersion  string          `json:"os_version,omitempty"`
	Kinds      map[string]bool `json:"kinds,omitempty"`
	// Authorized is false when the person turned notifications off for
	// the app; the gateway then forgets the install.
	Authorized *bool `json:"authorized,omitempty"`
}

// PushUnregister forgets an install.
type PushUnregister struct {
	BaseMessage
	RequestID string `json:"request_id"`
	DeviceID  string `json:"device_id"`
}

// PushTest asks for a test notification to an install.
type PushTest struct {
	BaseMessage
	RequestID string `json:"request_id"`
	DeviceID  string `json:"device_id"`
}

// PushResolve asks what a notification id opens.
type PushResolve struct {
	BaseMessage
	RequestID string `json:"request_id"`
	NID       string `json:"nid"`
}

// PushResult answers push_register, push_unregister and push_test. Code
// is one of push_disabled, not_allowed, invalid_request,
// topic_not_allowed, environment_not_configured, too_many_devices,
// rate_limited, not_found, failed.
type PushResult struct {
	BaseMessage
	RequestID   string `json:"request_id"`
	OK          bool   `json:"ok"`
	Code        string `json:"code,omitempty"`
	Message     string `json:"message,omitempty"`
	DeviceID    string `json:"device_id,omitempty"`
	Environment string `json:"environment,omitempty"`
}

// PushResolved answers push_resolve. Found false: unknown, expired or
// another person's.
type PushResolved struct {
	BaseMessage
	RequestID string `json:"request_id"`
	Found     bool   `json:"found"`
	Kind      string `json:"kind,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
}

// parsePushFrame decodes the client -> gateway push frames; ok is false
// for any other type.
func parsePushFrame(t MessageType, data []byte) (interface{}, bool, error) {
	var msg interface{}
	switch t {
	case TypePushPresence:
		msg = &PushPresence{}
	case TypePushRegister:
		msg = &PushRegister{}
	case TypePushUnregister:
		msg = &PushUnregister{}
	case TypePushTest:
		msg = &PushTest{}
	case TypePushResolve:
		msg = &PushResolve{}
	default:
		return nil, false, nil
	}
	if err := json.Unmarshal(data, msg); err != nil {
		return nil, true, err
	}
	return msg, true, nil
}
