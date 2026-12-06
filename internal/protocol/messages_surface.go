package protocol

import "conduit/internal/surface"

// Rich-client surface message types (gateway <-> canvas-capable clients).
const (
	TypeClientHello  MessageType = "client_hello"  // client -> gateway: identify and declare capabilities
	TypeSurfaceOp    MessageType = "surface_op"    // gateway -> client: one scene-graph mutation or a snapshot
	TypeSurfaceSync  MessageType = "surface_sync"  // client -> gateway: request a snapshot (attach, rev gap)
	TypeSurfaceEvent MessageType = "surface_event" // client -> gateway: the user activated an action node
)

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
