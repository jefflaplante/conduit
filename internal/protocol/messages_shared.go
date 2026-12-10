package protocol

import "encoding/json"

// Household frames (docs/rich-client.md, "Household space and Relay";
// multi-user phase 3). A client that declares CapabilitySharedV1 in
// client_hello, on a connection whose principal may share (the owner of
// a household with members, a member with sharing on), is sent
// shared_items once after the hello, shared_changed when an item it can
// see changes, and relay_notice when someone relays it a message; it may
// send shared_list, shared_get, shared_delete and relay_mute. Every other
// connection is sent none of them, so existing clients see the frames
// they always did.

// CapabilitySharedV1 is declared by clients that show the household space
// and relay notices.
const CapabilitySharedV1 = "shared.v1"

const (
	// client -> gateway: list the items the connection can see
	TypeSharedList MessageType = "shared_list"
	// client -> gateway: one item, with a list's entries
	TypeSharedGet MessageType = "shared_get"
	// client -> gateway: delete an item (its author; the owner: any it can see)
	TypeSharedDelete MessageType = "shared_delete"
	// client -> gateway: mute or unmute relays from someone
	TypeRelayMute MessageType = "relay_mute"
	// gateway -> client: items (answer to shared_list, or unsolicited after
	// the hello with an empty request_id)
	TypeSharedItems MessageType = "shared_items"
	// gateway -> client: one item (answer to shared_get)
	TypeSharedItem MessageType = "shared_item"
	// gateway -> client: the outcome of shared_delete or relay_mute, or an
	// error for shared_list/shared_get
	TypeSharedResult MessageType = "shared_result"
	// gateway -> client: an item the connection can see (or could see
	// before) changed; fetch it again or drop it
	TypeSharedChanged MessageType = "shared_changed"
	// gateway -> client: a relayed message for this connection's person
	TypeRelayNotice MessageType = "relay_notice"
)

// SharedList asks for the visible items (kind "", "note" or "list").
type SharedList struct {
	BaseMessage
	RequestID string `json:"request_id"`
	Kind      string `json:"kind,omitempty"`
}

// SharedGet asks for one item.
type SharedGet struct {
	BaseMessage
	RequestID string `json:"request_id"`
	ItemID    string `json:"item_id"`
}

// SharedDelete deletes one item.
type SharedDelete struct {
	BaseMessage
	RequestID string `json:"request_id"`
	ItemID    string `json:"item_id"`
}

// RelayMute mutes (muted true) or unmutes relays from Sender (a person id
// from a relay_notice's from or an item's author).
type RelayMute struct {
	BaseMessage
	RequestID string `json:"request_id"`
	Sender    string `json:"sender"`
	Muted     bool   `json:"muted"`
}

// SharedItems carries items as the connection's person sees them. Items
// is never null on the wire.
type SharedItems struct {
	BaseMessage
	RequestID string            `json:"request_id"`
	Items     []json.RawMessage `json:"items"`
}

// SharedItem carries one item.
type SharedItem struct {
	BaseMessage
	RequestID string          `json:"request_id"`
	Item      json.RawMessage `json:"item"`
}

// SharedResult is the outcome of a request. Code is set when OK is false:
// not_found, not_allowed, invalid_request, unavailable.
type SharedResult struct {
	BaseMessage
	RequestID string `json:"request_id"`
	OK        bool   `json:"ok"`
	Code      string `json:"code,omitempty"`
	Message   string `json:"message,omitempty"`
}

// SharedChanged says item ItemID changed: Change is created, updated or
// deleted. It carries no content.
type SharedChanged struct {
	BaseMessage
	ItemID string `json:"item_id"`
	Change string `json:"change"`
}

// RelayNotice is a relayed message. Text is exactly what the sender
// confirmed; From is the sender's id ("member" when the household hides
// member names from this person), FromName their name.
type RelayNotice struct {
	BaseMessage
	From     string `json:"from"`
	FromName string `json:"from_name"`
	Agent    string `json:"agent"`
	Text     string `json:"text"`
	At       string `json:"at"`
}

// parseSharedFrame decodes the client -> gateway household frames; ok is
// false for any other type.
func parseSharedFrame(t MessageType, data []byte) (interface{}, bool, error) {
	var msg interface{}
	switch t {
	case TypeSharedList:
		msg = &SharedList{}
	case TypeSharedGet:
		msg = &SharedGet{}
	case TypeSharedDelete:
		msg = &SharedDelete{}
	case TypeRelayMute:
		msg = &RelayMute{}
	default:
		return nil, false, nil
	}
	if err := json.Unmarshal(data, msg); err != nil {
		return nil, true, err
	}
	return msg, true, nil
}
