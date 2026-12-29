// Package push decides which of a person's devices get an Apple push
// notification for an event, and sends it through internal/push/apns.
// Nothing here imports the gateway: it gets a device store, a presence
// answer and senders, and is tested alone. See docs/push.md.
//
// Privacy invariant: a payload is built from a Kind and random or keyed
// opaque ids only. No text from a turn, a tool call, a member, a thread
// title or the config can reach Apple: the words people see come from
// the app bundle (loc-key), and the app fetches what a tap opens from the
// gateway after it connects (push_resolve). The focus timer's Live Activity
// (focus.go) carries the phase, its times and "2 of 4", and no text.
package push

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Kind is an event that can become a notification.
type Kind string

const (
	KindApproval     Kind = "approval"      // an approval prompt waits
	KindApprovalDone Kind = "approval_done" // it ended; replaces the prompt
	KindQuestion     Kind = "question"      // a reply that waits on the user
	KindReply        Kind = "reply"         // a reply finished
	KindNotify       Kind = "notify"        // the agent called the notify device tool
	KindRelay        Kind = "relay"         // a household member relayed a message
	KindReminder     Kind = "reminder"      // a reminder the person set is due
	KindTest         Kind = "test"          // conduit push test, the app's test button

	// The focus timer (focus.go), in the audit only: these are Live
	// Activity and background pushes, with no switch of their own.
	KindFocusStart  Kind = "focus_start"
	KindFocusUpdate Kind = "focus_update"
	KindFocusEnd    Kind = "focus_end"
	KindFocusDone   Kind = "focus_done" // time is up, with an alert
	KindFocusWake   Kind = "focus_wake" // lets the app cancel its alarm
)

// SwitchKinds are the kinds the config and a device's switches turn on
// and off (approval_done follows approval; test is always sent).
var SwitchKinds = []Kind{KindApproval, KindQuestion, KindReply, KindNotify, KindRelay, KindReminder}

// ValidSwitchKind reports whether s names a switchable kind.
func ValidSwitchKind(s string) bool {
	for _, k := range SwitchKinds {
		if string(k) == s {
			return true
		}
	}
	return false
}

// switchOf is the kind whose switch governs k.
func switchOf(k Kind) Kind {
	if k == KindApprovalDone {
		return KindApproval
	}
	return k
}

// Interruption levels (aps.interruption-level).
const (
	LevelPassive       = "passive"
	LevelActive        = "active"
	LevelTimeSensitive = "time-sensitive"
)

// category is the app's UNNotificationCategory identifier for a kind.
func category(k Kind) string {
	switch k {
	case KindApproval:
		return "APPROVAL"
	case KindQuestion, KindReply:
		return "REPLY"
	case KindNotify:
		return "NOTIFY"
	case KindRelay:
		return "RELAY"
	case KindReminder:
		return "REMINDER"
	}
	return "INFO"
}

// locKey is the stem of the app's Localizable.strings keys for k:
// <stem>_TITLE and <stem>_BODY.
func locKey(k Kind) string { return "PUSH_" + strings.ToUpper(string(k)) }

// payload is the whole APNs body. Every value is a constant, the kind, a
// level, or an opaque id made here.
type payload struct {
	APS aps    `json:"aps"`
	C   custom `json:"c"`
}

type aps struct {
	Alert             alert  `json:"alert"`
	Sound             string `json:"sound,omitempty"`
	Category          string `json:"category"`
	ThreadID          string `json:"thread-id,omitempty"`
	InterruptionLevel string `json:"interruption-level"`
}

type alert struct {
	TitleLocKey string `json:"title-loc-key"`
	LocKey      string `json:"loc-key"`
}

type custom struct {
	V int    `json:"v"`
	K Kind   `json:"k"`
	N string `json:"n,omitempty"` // notification id, resolved by push_resolve
}

// BuildPayload encodes the payload for kind k at level, grouped under
// threadID (an opaque collapse id) and resolvable by nid. It accepts no
// free text by design.
func BuildPayload(k Kind, level, threadID, nid string) []byte {
	p := payload{
		APS: aps{
			Alert:             alert{TitleLocKey: locKey(k) + "_TITLE", LocKey: locKey(k) + "_BODY"},
			Category:          category(k),
			ThreadID:          threadID,
			InterruptionLevel: level,
		},
		C: custom{V: 1, K: k, N: nid},
	}
	if level != LevelPassive {
		p.APS.Sound = "default"
	}
	b, _ := json.Marshal(p)
	return b
}

// newNID is a random notification id (64 bits, hex).
func newNID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// collapseID is the opaque per-conversation id Apple sees as
// apns-collapse-id and aps.thread-id: HMAC(key, principal|group|ref) cut to
// 32 hex. Session keys can embed chat ids, so they never go out as such.
func collapseID(key []byte, principal, group, ref string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(principal + "\x00" + group + "\x00" + ref))
	return hex.EncodeToString(m.Sum(nil))[:32]
}
