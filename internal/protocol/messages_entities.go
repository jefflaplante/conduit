package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"unicode/utf8"

	"conduit/internal/entities"
)

// Home entity frames (docs/rich-client.md, "Home devices"). A client that
// declares CapabilityEntities in client_hello is sent entity_state and may
// send entity_command; only owner connections are either.
const (
	// gateway -> client: entity states, a snapshot of what the client is
	// shown or a delta to merge by id
	TypeEntityState MessageType = "entity_state"
	// client -> gateway: a tap on an entity node's control
	TypeEntityCommand MessageType = "entity_command"
	// gateway -> client: the answer to one entity_command
	TypeEntityResult MessageType = "entity_result"
)

// CapabilityEntities is declared by clients that draw entity nodes from
// entity_state and send entity_command.
const CapabilityEntities = "entities"

// EntityActions are the actions an entity_command may carry.
var EntityActions = []string{
	entities.ActionTurnOn, entities.ActionTurnOff, entities.ActionToggle, entities.ActionSet,
	entities.ActionOpen, entities.ActionClose, entities.ActionStop, entities.ActionLock,
	entities.ActionUnlock, entities.ActionArm, entities.ActionDisarm, entities.ActionRun,
}

// EntityState carries entity states to a client. With Snapshot the list
// is everything the client is shown (it drops what is not in it);
// otherwise it is a delta to merge by id. Entities is never null on the
// wire, so an empty snapshot clears the client's store.
type EntityState struct {
	BaseMessage
	Snapshot bool              `json:"snapshot,omitempty"`
	Entities []entities.Entity `json:"entities"`
}

// EntityCommand is one tap on an entity control. Value is kept raw until
// Validate has bounded it. Code (an alarm code) and ConfirmToken are
// entities.Secret: however the frame is printed, logged or encoded they
// show as a placeholder, and only Reveal reads them.
type EntityCommand struct {
	BaseMessage
	RequestID    string          `json:"request_id"`
	Entity       string          `json:"entity"`
	Action       string          `json:"action"`
	Value        json.RawMessage `json:"value,omitempty"`
	ConfirmToken entities.Secret `json:"confirm_token"`
	Code         entities.Secret `json:"code"`
}

// EntityResult answers one entity_command. RequestID and Entity are echoed
// (always present, "" when the frame's own was unusable); Code, Error,
// Needs, Prompt and ConfirmToken follow the contract. NoAnswer (contract
// v1.6) marks a command that got no answer in time, so the device may
// still act; it is only ever sent with OK false and Code "unavailable",
// and omitted otherwise so older clients see the frames they always did.
type EntityResult struct {
	BaseMessage
	RequestID    string `json:"request_id"`
	Entity       string `json:"entity"`
	OK           bool   `json:"ok"`
	Code         string `json:"code,omitempty"`
	Error        string `json:"error,omitempty"`
	Needs        string `json:"needs,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
	ConfirmToken string `json:"confirm_token,omitempty"`
	NoAnswer     bool   `json:"no_answer,omitempty"`
}

// Bounds on an entity_command.
const (
	MaxEntityRequestID   = 64
	MaxEntityValueBytes  = 1024
	MaxEntityValueKeys   = 8
	maxEntityValueString = 64
	MaxEntityTokenBytes  = 128
	MaxEntityCodeBytes   = 64
)

// String describes the frame without its code or confirmation token.
func (m *EntityCommand) String() string {
	if m == nil {
		return "entity_command <nil>"
	}
	return fmt.Sprintf("entity_command request_id=%q entity=%q action=%q value_bytes=%d confirmed=%t code=%t",
		m.RequestID, m.Entity, m.Action, len(m.Value), !m.ConfirmToken.IsZero(), !m.Code.IsZero())
}

// LogValue is what slog records for the frame: never the code or token.
func (m *EntityCommand) LogValue() slog.Value {
	if m == nil {
		return slog.StringValue("<nil>")
	}
	return slog.GroupValue(
		slog.String("request_id", m.RequestID), slog.String("entity", m.Entity),
		slog.String("action", m.Action), slog.Int("value_bytes", len(m.Value)),
		slog.Bool("confirmed", !m.ConfirmToken.IsZero()), slog.Bool("code", !m.Code.IsZero()))
}

// ValidEntityRequestID reports whether id is a usable request id: 1 to 64
// characters of A-Z, a-z, 0-9, _ . : and -.
func ValidEntityRequestID(id string) bool {
	if id == "" || len(id) > MaxEntityRequestID {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

// Validate checks the frame's shape and returns its decoded value (nil when
// absent, null or {}). The value must be a JSON object of at most
// MaxEntityValueKeys members, each a finite number, a bool or a short
// string; nothing nests. Whether the action and value suit the entity is
// the commander's check, not this one.
func (m *EntityCommand) Validate() (map[string]any, error) {
	if !ValidEntityRequestID(m.RequestID) {
		return nil, errors.New("request_id must be 1-64 characters of letters, digits, _ . : -")
	}
	if !entities.ValidID(m.Entity) {
		return nil, errors.New("entity is not a valid entity id")
	}
	known := false
	for _, a := range EntityActions {
		known = known || a == m.Action
	}
	if !known {
		return nil, errors.New("unknown action")
	}
	if m.ConfirmToken.Len() > MaxEntityTokenBytes || !utf8.ValidString(m.ConfirmToken.Reveal()) {
		return nil, errors.New("confirm_token is too long")
	}
	if m.Code.Len() > MaxEntityCodeBytes || !utf8.ValidString(m.Code.Reveal()) {
		return nil, errors.New("code is too long")
	}
	return decodeEntityValue(m.Value)
}

func decodeEntityValue(raw json.RawMessage) (map[string]any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if len(raw) > MaxEntityValueBytes {
		return nil, fmt.Errorf("value is over %d bytes", MaxEntityValueBytes)
	}
	if raw[0] != '{' {
		return nil, errors.New("value must be a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, errors.New("value must be a JSON object")
	}
	if len(obj) > MaxEntityValueKeys {
		return nil, fmt.Errorf("value has more than %d members", MaxEntityValueKeys)
	}
	if len(obj) == 0 {
		return nil, nil
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		if k == "" || len(k) > 40 {
			return nil, errors.New("value has an unusable member name")
		}
		var x any
		if err := json.Unmarshal(v, &x); err != nil {
			return nil, errors.New("value member is not valid JSON")
		}
		switch t := x.(type) {
		case float64:
			if math.IsNaN(t) || math.IsInf(t, 0) {
				return nil, fmt.Errorf("value.%s is not a finite number", k)
			}
		case bool:
		case string:
			if len(t) > maxEntityValueString {
				return nil, fmt.Errorf("value.%s is too long", k)
			}
		default:
			return nil, fmt.Errorf("value.%s must be a number, a bool or a short string", k)
		}
		out[k] = x
	}
	return out, nil
}
