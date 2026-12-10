package protocol

import (
	"bytes"
	"encoding/json"
)

// Thread sync Phase 3 (docs/rich-client.md "Live mirror, steering,
// interrupt"): the live mirror of a principal's turns across its
// connections, cross-device steering, interrupt and approval fan-out.
// Everything is negotiated with CapabilityThreadsLiveV1; the fields added
// to existing frames are omitted when empty, so a connection that did not
// negotiate it receives byte-identical frames.

// CapabilityThreadsLiveV1 is declared in client_hello next to threads.v1
// and advertised in gateway_info.supports under the same gate.
const CapabilityThreadsLiveV1 = "threads.live.v1"

// Frame types added by threads.live.v1.
const (
	// TypeThreadLiveMessage tells a live connection about a user message
	// another device folded into a running turn (steering).
	TypeThreadLiveMessage MessageType = "thread_message"
	// TypeApprovalResolved tells a live connection that an approval prompt
	// it was shown has been answered (or expired), and by whom.
	TypeApprovalResolved MessageType = "approval_resolved"
)

// Chat modes (ChatMessage.Mode).
const (
	ChatModeNormal    = ""
	ChatModeInterrupt = "interrupt"
)

// Command names of command_response frames added by threads.live.v1.
const (
	// CommandDropped answers a live connection whose queued message a
	// stop or an interrupt dropped before it ran.
	CommandDropped = "dropped"
)

// ThreadLiveMessage is a user message folded into a running turn by
// another connection of the same principal.
type ThreadLiveMessage struct {
	BaseMessage
	SessionKey    string        `json:"session_key"`
	RequestID     string        `json:"request_id,omitempty"`
	IntoRequestID string        `json:"into_request_id,omitempty"`
	Steered       bool          `json:"steered"`
	By            string        `json:"by,omitempty"`
	Message       ThreadMessage `json:"message"`
	// Seq and Catchup: the folded message is a frame of the running turn
	// (its sequence; replayed in a late joiner's catch-up).
	Seq     int  `json:"seq,omitempty"`
	Catchup bool `json:"catchup,omitempty"`
}

// ApprovalResolved says an approval prompt was answered or expired.
type ApprovalResolved struct {
	BaseMessage
	SessionKey   string `json:"session_key"`
	ApprovalCode string `json:"approval_code"`
	Decision     string `json:"decision"` // approved, denied, expired
	By           string `json:"by,omitempty"`
	// Reason: why it was denied without a human "no" (turn_stopped,
	// too_many_bad_replies); omitted otherwise.
	Reason string `json:"reason,omitempty"`
	// Resolving (only true, only in the answer to a second reply): the
	// approved action is still being carried out; the final
	// approval_resolved follows when it ends.
	Resolving bool `json:"resolving,omitempty"`
}

// Approval decisions in ApprovalResolved.
const (
	ApprovalApproved = "approved"
	ApprovalDenied   = "denied"
	ApprovalExpired  = "expired"
)

// MessageList is session_switch's history. As a request field it also
// takes false ("history": false on switch/watch: answer without history),
// which decodes to an empty, non-nil list; HistoryOff reports it. Only
// false does: true, null and an empty list decode to nil (unchanged).
type MessageList []MessageInfo

// UnmarshalJSON accepts a list of messages, null, true or false.
func (l *MessageList) UnmarshalJSON(b []byte) error {
	switch t := bytes.TrimSpace(b); {
	case bytes.Equal(t, []byte("false")):
		*l = MessageList{}
		return nil
	case bytes.Equal(t, []byte("true")), bytes.Equal(t, []byte("null")):
		*l = nil
		return nil
	}
	var list []MessageInfo
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		*l = nil // "[]" is not false: history as usual
		return nil
	}
	*l = list
	return nil
}

// HistoryOff reports whether a session_switch request asked to be
// answered without history ("history": false).
func (s *SessionSwitch) HistoryOff() bool { return s.History != nil && len(s.History) == 0 }
