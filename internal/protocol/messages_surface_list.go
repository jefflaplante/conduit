package protocol

import "regexp"

// Row actions on a home tile's list (surface/list_items.go,
// gateway/list_actions.go).

const (
	// client -> gateway: the user ran an action on a row of a list
	TypeSurfaceItemAction MessageType = "surface_item_action"
	// gateway -> client: the answer to a surface_item_action or _undo
	TypeSurfaceItemResult MessageType = "surface_item_result"
	// client -> gateway: take back an action that has not started
	TypeSurfaceItemUndo MessageType = "surface_item_undo"
)

// CapabilitySurfaceListV1 is declared by clients that run row actions on
// lists: their home snapshot and home widget.put carry item_states, they
// receive the item.state home op, and they may send surface_item_action
// and surface_item_undo. Owner connections that are shown the home screen
// only; every other connection's frames are refused.
const CapabilitySurfaceListV1 = "surface.list.v1"

// SurfaceItemAction says the user ran Action on the row ItemID of the list
// NodeID on the home tile WidgetID. OpID is a UUID the client mints for
// this one gesture and sends again, unchanged, if it reconnects before the
// answer: the gateway answers a known op id with "duplicate" and changes
// nothing. Always answered with a SurfaceItemResult.
type SurfaceItemAction struct {
	BaseMessage
	Scope    string `json:"scope,omitempty"` // "home"; the only scope so far
	WidgetID string `json:"widget_id"`
	NodeID   string `json:"node_id"`
	ItemID   string `json:"item_id"`
	Action   string `json:"action"`
	OpID     string `json:"op_id"`
	// Option is the index of the choice the user picked, for an action
	// that declares `options` (and only for one).
	Option *int `json:"option,omitempty"`
}

// SurfaceItemUndo takes back the action OpID while it is still waiting
// (its undo window has not run out). Answered with a SurfaceItemResult:
// state "cancelled", or the code too_late.
type SurfaceItemUndo struct {
	BaseMessage
	OpID string `json:"op_id"`
}

// Result states and codes of a SurfaceItemResult.
const (
	ItemResultQueued    = "queued"
	ItemResultDone      = "done"
	ItemResultDuplicate = "duplicate"
	ItemResultCancelled = "cancelled"

	ItemCodeInvalid     = "invalid_request"
	ItemCodeForbidden   = "forbidden"
	ItemCodeBusy        = "busy"
	ItemCodeRateLimited = "rate_limited"
	ItemCodeDraining    = "draining"
	ItemCodeTooLate     = "too_late"
	ItemCodeUnknownOp   = "unknown_op"
	ItemCodeUnavailable = "unavailable"
	// ItemCodeNotAllowed: the owner's config or tool policy does not let
	// this action run from a tap (a publish that would need approval, a
	// chain not in surface.list.tap_chains).
	ItemCodeNotAllowed = "not_allowed"
	// ItemCodeNeedsApproval: the action's chain is not approved for taps as
	// it now stands (the approval was revoked, or the chain's file changed
	// since). The owner can cure it: approve the chain again.
	ItemCodeNeedsApproval = "needs_approval"
)

// SurfaceItemResult answers a surface_item_action or surface_item_undo.
// OK false means nothing was queued (or nothing was taken back) and Code
// says why; the client puts the row back as it was.
type SurfaceItemResult struct {
	BaseMessage
	OpID string `json:"op_id"`
	OK   bool   `json:"ok"`
	// State: queued (accepted, waiting), done, duplicate (the op id was
	// already known; EntryState is how that entry stands) or cancelled.
	State string `json:"state,omitempty"`
	// EntryState, with duplicate: queued, claimed, done, failed, cancelled.
	EntryState string `json:"entry_state,omitempty"`
	// UndoMS, with queued: how long, from now, the action can still be
	// taken back with surface_item_undo. 0: it cannot.
	UndoMS int64 `json:"undo_ms,omitempty"`
	// Code when OK is false: invalid_request, forbidden, unknown_item,
	// unknown_action, not_offered, bad_option, busy, rate_limited, draining,
	// too_late, unknown_op, unavailable.
	Code string `json:"code,omitempty"`
}

var opIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidOpID reports whether s is a UUID in the usual 8-4-4-4-12 form.
func ValidOpID(s string) bool { return opIDPattern.MatchString(s) }
