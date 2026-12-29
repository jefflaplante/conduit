package protocol

// CapabilityTurnWaitV1 (docs/rich-client.md "Waiting turns") is declared in
// client_hello by a client that shows why a turn waits, and advertised in
// gateway_info.supports. Nothing is sent to a connection without it.
const CapabilityTurnWaitV1 = "turn.wait.v1"

// TypeTurnWait tells a client what a turn is waiting for.
const TypeTurnWait MessageType = "turn_wait"

// TurnWait is one wait of a turn. The latest frame of a session counts; one
// with an empty reason ends the wait, and so does the turn's stream_end. It
// has no sequence number.
type TurnWait struct {
	BaseMessage
	SessionKey string `json:"session_key"`
	RequestID  string `json:"request_id,omitempty"`
	// Reason: model, own_chat, provider_busy or model_loading; "" = over.
	Reason string `json:"reason"`
	// Ahead is how many calls go first (reason model). Whose is never said.
	Ahead int `json:"ahead,omitempty"`
	// Long is set after half a minute: time to offer Stop.
	Long bool `json:"long,omitempty"`
	// Text is the same in words, for a reason the client does not know.
	Text string `json:"text,omitempty"`
}
