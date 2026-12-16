package protocol

import "encoding/json"

// Sheets: a row of a plugin's home tile opens another view of the same
// plugin over the home screen (surface/list_sheet.go,
// gateway/plugin_sheets.go).

const (
	// client -> gateway: the user opened a row that has a `sheet`
	TypeSurfaceSheetOpen MessageType = "surface_sheet_open"
	// gateway -> client: the answer to a surface_sheet_open
	TypeSurfaceSheet MessageType = "surface_sheet"
	// client -> gateway: the user closed a sheet
	TypeSurfaceSheetClose MessageType = "surface_sheet_close"
)

// CapabilitySurfaceSheetV1 is declared, with surface.list.v2, by clients
// that open sheets: they may send surface_sheet_open and
// surface_sheet_close, are sent home ops for the sheets they hold open
// (widget ids plugin.<plugin>.<view>.<key>, which are never tiles), and
// draw the `edit` icon, an item's `input_text` and an action's `confirm`.
// Owner connections that are shown the home screen only.
const CapabilitySurfaceSheetV1 = "surface.sheet.v1"

// SurfaceSheetOpen says the user opened the row ItemID of the list NodeID
// on WidgetID: one of a plugin's tiles, or a sheet this connection holds
// open. The row's own `sheet` says what is drawn; the frame carries no
// view and no arguments. Always answered with a SurfaceSheet.
//
// A client that declared surface.rich.v1 opens the sheet of a button (an
// action node with `sheet`) by giving ActionID, the button's action_id,
// with no NodeID or ItemID.
type SurfaceSheetOpen struct {
	BaseMessage
	Scope     string `json:"scope,omitempty"` // "home"
	WidgetID  string `json:"widget_id"`
	NodeID    string `json:"node_id"`
	ItemID    string `json:"item_id"`
	ActionID  string `json:"action_id,omitempty"`
	RequestID string `json:"request_id"`
}

// SurfaceSheetClose says the user closed the sheet SheetID. Not answered.
type SurfaceSheetClose struct {
	BaseMessage
	SheetID string `json:"sheet_id"`
}

// SurfaceSheet answers a surface_sheet_open. With OK, Widget is the sheet
// as it stands (its id is SheetID) and ItemStates the overlay of its
// rows; later changes arrive as home ops for that widget id until the
// client closes the sheet or disconnects.
type SurfaceSheet struct {
	BaseMessage
	RequestID string `json:"request_id"`
	OK        bool   `json:"ok"`
	SheetID   string `json:"sheet_id,omitempty"`
	// Widget and ItemStates are encoded as in a home widget.put.
	Widget     json.RawMessage `json:"widget,omitempty"`
	ItemStates json.RawMessage `json:"item_states,omitempty"`
	// Code when OK is false: forbidden, invalid_request, unknown_item,
	// no_sheet, busy, rate_limited, draining, unavailable.
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// ItemCodeNoSheet: the row opens no sheet.
const ItemCodeNoSheet = "no_sheet"
