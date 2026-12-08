package protocol

import "conduit/internal/surface"

// Rich-client surface message types (gateway <-> canvas-capable clients).
const (
	TypeClientHello  MessageType = "client_hello"  // client -> gateway: identify and declare capabilities
	TypeSurfaceOp    MessageType = "surface_op"    // gateway -> client: one scene-graph mutation or a snapshot
	TypeSurfaceSync  MessageType = "surface_sync"  // client -> gateway: request a snapshot (attach, rev gap)
	TypeSurfaceEvent MessageType = "surface_event" // client -> gateway: the user activated an action node
	// client -> gateway: the user dismissed a home tile in the client
	TypeSurfaceDismiss MessageType = "surface_dismiss"
	// client -> gateway: the user ticked or unticked a checklist item on a home tile
	TypeSurfaceCheck MessageType = "surface_check"
	// client -> gateway: a script puts, patches, removes or clears a home tile
	TypeSurfaceWidget MessageType = "surface_widget"
	// gateway -> client: the receipt for a surface_widget
	TypeSurfaceResult MessageType = "surface_result"
)

// CapabilitySessionInfoV1 is declared by clients that want session_info:
// the model in use, context usage, switchable models and the slash
// commands, as data. It does not depend on the surface.
const CapabilitySessionInfoV1 = "session.info.v1"

// TypeSessionInfo is gateway -> client: the state of the client's session.
const TypeSessionInfo MessageType = "session_info"

// SessionState is the session_info frame: it tells a rich client what its
// session is running on. It is sent after client_hello and after every
// slash command. Between those, stream_end carries the per-turn numbers.
// (SessionInfo is the entry type of the older session list.)
type SessionState struct {
	BaseMessage
	// SessionKey is empty when the client has no session yet; the rest
	// then describes what a new session would start with.
	SessionKey     string `json:"session_key,omitempty"`
	Model          string `json:"model,omitempty"`
	ModelIsDefault bool   `json:"model_is_default,omitempty"`
	Provider       string `json:"provider,omitempty"`
	// ContextWindow is the model's window in tokens; ContextTokens is the
	// prompt size of the last turn (0 before the first turn or after a
	// reset).
	ContextWindow int     `json:"context_window,omitempty"`
	ContextTokens int     `json:"context_tokens,omitempty"`
	MessageCount  int     `json:"message_count,omitempty"`
	SessionCost   float64 `json:"session_cost,omitempty"`
	// Busy is true while a turn is running in the session.
	Busy bool `json:"busy,omitempty"`
	// StopOnDisconnect is true when the session's work is stopped once no
	// client has had it open for DisconnectGraceSeconds (session_switch
	// action "policy"). DisconnectStoppedAt is set, once, on the first
	// info sent after such a stop.
	StopOnDisconnect       bool   `json:"stop_on_disconnect,omitempty"`
	DisconnectGraceSeconds int    `json:"disconnect_grace_seconds,omitempty"`
	DisconnectStoppedAt    string `json:"disconnect_stopped_at,omitempty"`

	Models   []SessionModel   `json:"models,omitempty"`
	Commands []SessionCommand `json:"commands,omitempty"`
	// SubAgents are the sub-agents this session spawned: the running ones
	// and those that finished within the last hour, oldest first. The
	// field is always present for a session, so an empty list means none.
	SubAgents []SessionSubAgent `json:"subagents"`
}

// SessionSubAgent is one sub-agent of a session, for display.
type SessionSubAgent struct {
	SessionKey string `json:"session_key"`
	Label      string `json:"label,omitempty"`
	Task       string `json:"task,omitempty"` // a preview of what it was asked
	Model      string `json:"model,omitempty"`
	Status     string `json:"status"` // running, completed, failed, canceled
	StartedAt  string `json:"started_at,omitempty"`
	EndedAt    string `json:"ended_at,omitempty"`
}

// SessionModel is one model the user can switch to with "/model <alias>".
type SessionModel struct {
	Alias       string `json:"alias"`
	Model       string `json:"model,omitempty"` // empty = the provider default
	Provider    string `json:"provider,omitempty"`
	Current     bool   `json:"current,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
}

// SessionCommand is one slash command. The client runs it by sending the
// name (and arguments) as chat text.
type SessionCommand struct {
	Name        string `json:"name"`
	Args        string `json:"args,omitempty"`
	Description string `json:"description"`
	// Confirm marks commands that discard something; a client should ask
	// before sending one from a menu.
	Confirm bool `json:"confirm,omitempty"`
}

// CapabilitySurfaceV1 is declared by clients that render surface ops.
const CapabilitySurfaceV1 = "surface.v1"

// CapabilitySurfaceHomeV1 is declared by clients that keep a separate home
// screen: they receive surface ops whose scope is "home" (the gateway-wide,
// saved home tiles) alongside their session's ops. Only owner connections
// are sent the home screen.
const CapabilitySurfaceHomeV1 = "surface.home.v1"

// ClientHello is the first frame a rich client sends. Clients that never
// send it (the TUI) keep the plain chat protocol and receive no surface ops.
type ClientHello struct {
	BaseMessage
	Client       string   `json:"client"`                // e.g. "aegis-macos"
	Version      string   `json:"version,omitempty"`     // client build
	Capabilities []string `json:"capabilities"`          // e.g. ["surface.v1"]
	SessionKey   string   `json:"session_key,omitempty"` // session to attach to, if already known
	// Templates are layouts the client offers as optional shortcuts. The
	// agent can always describe its own layout instead.
	Templates []surface.Template `json:"templates,omitempty"`
	// Nodes are presentational node types this client can draw beyond the
	// gateway's built-in ones (surface/client_nodes.go). Only an owner
	// connection's list is used. Leaving it out withdraws what this client
	// name declared before.
	Nodes []surface.ClientNode `json:"nodes,omitempty"`
}

// SurfaceOp carries one surface.Op for a session. The op fields are inlined
// so the frame reads {"type":"surface_op","session_key":..,"op":"canvas.set","rev":3,...}.
type SurfaceOp struct {
	BaseMessage
	SessionKey string `json:"session_key"`
	// Scope is "home" for an op on the home screen, which has its own
	// revision sequence and no session; empty for a session's surface.
	Scope string `json:"scope,omitempty"`
	surface.Op
}

// SurfaceSync asks for the current surface of a session as a snapshot op.
type SurfaceSync struct {
	BaseMessage
	SessionKey string `json:"session_key,omitempty"`
	Scope      string `json:"scope,omitempty"` // "home" asks for the home screen
}

// SurfaceEvent reports that the user activated an "action" node. The
// gateway turns it into an ordinary user turn so approvals, the turn lock
// and the transcript all apply.
type SurfaceEvent struct {
	BaseMessage
	SessionKey string `json:"session_key,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	ActionID   string `json:"action_id"`
	WidgetID   string `json:"widget_id,omitempty"` // empty when the action is on the canvas
}

// SurfaceDismiss removes a home tile because the user closed it in the
// client. It is applied directly, without an agent turn: the tile and its
// refresh schedule are removed and every client showing the home screen is
// told. Only connections that are shown the home screen (owner tokens) may
// send it.
type SurfaceDismiss struct {
	BaseMessage
	Scope    string `json:"scope,omitempty"` // "home"; the only scope so far
	WidgetID string `json:"widget_id"`
}

// SurfaceCheck ticks or unticks one item of a checklist on a home tile.
// Like SurfaceDismiss it is applied directly, without an agent turn, and
// only connections that are shown the home screen may send it.
type SurfaceCheck struct {
	BaseMessage
	Scope    string `json:"scope,omitempty"` // "home"; the only scope so far
	WidgetID string `json:"widget_id"`
	ItemID   string `json:"item_id"`
	Done     bool   `json:"done"`
}

// SurfaceWidget carries one widget op for the home screen, sent by a script
// (`conduit widget put`) rather than by the Widget tool. It is applied
// directly, without an agent turn, and gets the same validation the tool's
// op gets. The op fields are inlined like SurfaceOp's, so the frame reads
// {"type":"surface_widget","scope":"home","op":"widget.put","widget":{...}}.
// Only connections that are shown the home screen (owner tokens) may send
// it; anything but the home scope is refused.
type SurfaceWidget struct {
	BaseMessage
	Scope string `json:"scope,omitempty"` // "home"; the only scope so far
	surface.Op
}

// SurfaceResult is the gateway's receipt for a SurfaceWidget: it repeats the
// request's id and says how the op went. Rev is the scope's new revision
// (0 when the op changed nothing). Delivered is how many clients were sent
// the op, the sender included; 0 means the change is stored and will appear
// when a client connects. Warnings are problems that did not stop the op:
// the tile changed but could not be saved, or its refresh job was not
// scheduled. A refused or invalid op is answered with an error_response
// instead.
type SurfaceResult struct {
	BaseMessage
	Rev       uint64   `json:"rev,omitempty"`
	Delivered int      `json:"delivered,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
}
