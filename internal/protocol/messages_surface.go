package protocol

import (
	"time"

	"conduit/internal/surface"
)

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
	// client -> gateway: the user moved a home tile to another home page
	TypeSurfacePlace MessageType = "surface_place"
	// gateway -> client: the saved views, after client_hello and when the list changes
	TypeSurfaceViews MessageType = "surface_views"
	// client -> gateway: show a saved canvas view on a session's canvas
	TypeSurfaceViewShow MessageType = "surface_view_show"
	// gateway -> client: a surface_view_show was applied
	TypeSurfaceViewShown MessageType = "surface_view_shown"
	// gateway -> client: an action's direct MQTT publish went out (no turn)
	TypeSurfaceAck MessageType = "surface_ack"
	// gateway -> client: run one of the tools the client declared
	TypeClientCall MessageType = "client_call"
	// client -> gateway: the outcome of a client_call
	TypeClientResult MessageType = "client_result"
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
	// Run is the work of the turn in progress, absent when none runs or it
	// has not used a tool yet. While it moves, the session's info is sent
	// again about once a second.
	Run *RunState `json:"run,omitempty"`
}

// RunState is what a turn of several steps has done and has left.
type RunState struct {
	StartedAt string    `json:"started_at"`
	Tasks     []RunTask `json:"tasks,omitempty"`
	// Round counts rounds of tool calls. MaxRounds is where the run is
	// stopped; it moves up while work gets finished.
	Round     int `json:"round,omitempty"`
	MaxRounds int `json:"max_rounds,omitempty"`
	// Current is the tool call running now.
	Current string `json:"current,omitempty"`
	// Steps are the last tool calls, oldest first, of StepCount in all.
	Steps     []RunStep `json:"steps,omitempty"`
	StepCount int       `json:"step_count,omitempty"`
	Files     []string  `json:"files,omitempty"` // files changed
	// Check is the last test or build command, CheckOK how it ended.
	Check   string `json:"check,omitempty"`
	CheckOK bool   `json:"check_ok,omitempty"`
	// Stopped is the limit that ended the run.
	Stopped string `json:"stopped,omitempty"`
}

// RunTask is one item of the agent's task list.
type RunTask struct {
	Text   string `json:"text"`
	Status string `json:"status"` // pending, doing, done, blocked, dropped
	Note   string `json:"note,omitempty"`
}

// RunStep is one finished tool call.
type RunStep struct {
	Tool    string `json:"tool"`
	Summary string `json:"summary,omitempty"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	At      string `json:"at,omitempty"`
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
	// Run is the sub-agent's work, kept after it ended.
	Run *RunState `json:"run,omitempty"`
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

// CapabilitySurfaceHomePagesV1 is declared, beside surface.home.v1, by
// clients that show the home screen as pages: their home snapshot carries
// the page list, each home widget names its page, and they receive the
// home.pages op. Other home clients get the frames they got before pages
// existed (surface/home_forms.go).
const CapabilitySurfaceHomePagesV1 = "surface.home.pages.v1"

// CapabilitySurfaceViewsV1 is declared by clients that list the saved
// views: they are sent surface_views after client_hello and whenever the
// list changes, and may send surface_view_show. Owner connections only.
// Other clients are sent nothing new.
const CapabilitySurfaceViewsV1 = "surface.views.v1"

// CapabilitySurfaceHealthV1 is declared by clients that draw the health
// scene additions (surface/health_nodes.go): `rings`, `spans`, a chart of
// kind "range" and a chart's `reference` line. Any connection that draws
// surface ops may declare it. A client that does not is sent those nodes
// as gauges, key and value pairs and line charts
// (surface/health_legacy.go).
const CapabilitySurfaceHealthV1 = "surface.health.v1"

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
	// Tools are things the agent can do through this client (notify the
	// user, speak, ...), see surface/client_tools.go. Only an owner
	// connection's list is used; leaving it out withdraws what this client
	// name declared before.
	Tools []surface.ClientTool `json:"tools,omitempty"`
}

// ClientCall asks a client to run one of the tools it declared. The client
// answers with a ClientResult carrying the same CallID.
type ClientCall struct {
	BaseMessage
	CallID string                 `json:"call_id"`
	Tool   string                 `json:"tool"`
	Args   map[string]interface{} `json:"args,omitempty"`
	// QueuedAt is set on a call that waited for the client to connect:
	// when the agent made it. The client should show it as late, and its
	// answer is not waited for.
	QueuedAt *time.Time `json:"queued_at,omitempty"`
}

// ClientResult is a client's answer to a ClientCall.
type ClientResult struct {
	BaseMessage
	CallID string `json:"call_id"`
	OK     bool   `json:"ok"`
	Text   string `json:"text,omitempty"`  // what was done, for the agent
	Error  string `json:"error,omitempty"` // why not, when OK is false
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
	// Form is the values of the action's `form`, by field name, for a
	// button of a plugin's tile that declares one (surface/action_form.go).
	Form map[string]string `json:"form,omitempty"`
}

// SurfaceAck tells the client that the action it activated was handled
// without a turn: its fixed MQTT publish was sent. A failure is an
// error_response instead. Clients that do not know the frame ignore it.
type SurfaceAck struct {
	BaseMessage
	SessionKey string `json:"session_key,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	ActionID   string `json:"action_id"`
	WidgetID   string `json:"widget_id,omitempty"`
	OK         bool   `json:"ok"`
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

// SurfacePlace moves a home tile to another home page because the user
// did so in the client. Like SurfaceDismiss it is applied directly,
// without an agent turn, and only connections that are shown the home
// screen may send it. Page is a page id; the tile goes to the end of that
// page. A built-in tile that has no home widget gets a placement-only
// entry.
//
// From a client that declared surface.layout.v1 it may also say where the
// tile landed on the page (messages_surface_layout.go): OrderIDs are the
// page's tile ids in the order the client shows them after the drag, and
// Column the column of a columns page it was dropped in (1-4). Both are
// recorded as the user's own placement; from other clients they are
// ignored.
type SurfacePlace struct {
	BaseMessage
	Scope    string   `json:"scope,omitempty"` // "home"; the only scope so far
	WidgetID string   `json:"widget_id"`
	Page     string   `json:"page"`
	OrderIDs []string `json:"order_ids,omitempty"`
	Column   int      `json:"column,omitempty"`
}

// SurfaceViews lists the saved views (surface/views.go) for a client that
// declared surface.views.v1: every kind, by name. Views is never null.
type SurfaceViews struct {
	BaseMessage
	Views []surface.ViewSummary `json:"views"`
}

// SurfaceViewShow asks the gateway to set a session's canvas from a saved
// canvas view, with its latest saved data. It never starts an agent turn.
// SessionKey is required: an empty key is refused (no_session), never
// taken as the connection's active session, because the client may be
// showing several sessions. RequestID, when present, is echoed on the
// reply: surface_view_shown on success, error_response otherwise. Owner
// connections with surface.views.v1 only.
type SurfaceViewShow struct {
	BaseMessage
	RequestID  string `json:"request_id,omitempty"`
	Name       string `json:"name"`
	SessionKey string `json:"session_key,omitempty"`
}

// SurfaceViewShown answers a surface_view_show that was applied. It is sent
// after the canvas.set for that session was queued to the requester, so a
// client that sees it already has the canvas.
type SurfaceViewShown struct {
	BaseMessage
	RequestID  string `json:"request_id,omitempty"`
	Name       string `json:"name"`
	SessionKey string `json:"session_key"`
}
