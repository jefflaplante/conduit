package protocol

import (
	"encoding/json"
	"time"
)

// MessageType defines the type of protocol message
type MessageType string

const (
	// Incoming message types (from channels to gateway)
	TypeIncomingMessage MessageType = "incoming_message"
	TypeChannelStatus   MessageType = "channel_status"

	// Outgoing message types (from gateway to channels)
	TypeOutgoingMessage MessageType = "outgoing_message"
	TypeChannelCommand  MessageType = "channel_command"

	// WebSocket API message types (gateway <-> clients)
	TypeAgentRequest  MessageType = "agent_request"
	TypeAgentResponse MessageType = "agent_response"
	TypeHealthCheck   MessageType = "health_check"
	TypeSessionList   MessageType = "session_list"

	// TUI/SSH chat message types (gateway <-> TUI/SSH clients)
	TypeChatMessage     MessageType = "chat_message"     // client -> gateway: user sends chat
	TypeCommandMessage  MessageType = "command_message"  // client -> gateway: user sends slash command
	TypeStreamStart     MessageType = "stream_start"     // gateway -> client: AI response stream begins
	TypeStreamDelta     MessageType = "stream_delta"     // gateway -> client: text chunk during streaming
	TypeStreamEnd       MessageType = "stream_end"       // gateway -> client: stream complete
	TypeToolEvent       MessageType = "tool_event"       // gateway -> client: tool execution lifecycle
	TypeSessionSwitch   MessageType = "session_switch"   // bidirectional: create/switch/list sessions
	TypeCommandResponse MessageType = "command_response" // gateway -> client: response to slash command
	TypeErrorResponse   MessageType = "error_response"   // gateway -> client: error notification
	TypeGatewayInfo     MessageType = "gateway_info"     // gateway -> client: server metadata on connect
)

// BaseMessage contains common fields for all protocol messages
type BaseMessage struct {
	Type      MessageType `json:"type"`
	ID        string      `json:"id"`
	Timestamp time.Time   `json:"timestamp"`
}

// FrameType returns the message's wire type. Every message struct embeds
// BaseMessage, so each has it.
func (b BaseMessage) FrameType() MessageType { return b.Type }

// Attachment represents a media attachment (image, document, etc.) carried in-memory.
// Data is excluded from JSON serialization and is never persisted to the database.
type Attachment struct {
	Type      string `json:"type"`               // "image", "document", "audio"
	MediaType string `json:"media_type"`         // MIME type: "image/jpeg", "image/png", etc.
	Data      []byte `json:"-"`                  // Raw bytes, excluded from JSON
	Filename  string `json:"filename,omitempty"` // Optional original filename
}

// IncomingMessage represents a message received from a channel
type IncomingMessage struct {
	BaseMessage
	ChannelID   string            `json:"channel_id"`
	SessionKey  string            `json:"session_key"`
	UserID      string            `json:"user_id"`
	Text        string            `json:"text"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Attachments []Attachment      `json:"attachments,omitempty"`
	// Principal is the principal ID the channel adapter resolved from its
	// own identity check (a Telegram pairing), never from message content.
	// It is not part of any wire form. "" means the adapter has no
	// principal model; the gateway treats that as the owner, as before.
	Principal string `json:"-"`
}

// OutgoingMessage represents a message to be sent through a channel
type OutgoingMessage struct {
	BaseMessage
	ChannelID  string            `json:"channel_id"`
	SessionKey string            `json:"session_key"`
	UserID     string            `json:"user_id"`
	Text       string            `json:"text"`
	MediaPath  string            `json:"media_path,omitempty"`
	MediaType  string            `json:"media_type,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// ChannelStatus represents status information from a channel adapter
type ChannelStatus struct {
	BaseMessage
	ChannelID string                 `json:"channel_id"`
	Status    string                 `json:"status"` // "online", "offline", "error"
	Details   map[string]interface{} `json:"details,omitempty"`
}

// ChannelCommand represents a command sent to a channel adapter
type ChannelCommand struct {
	BaseMessage
	ChannelID string                 `json:"channel_id"`
	Command   string                 `json:"command"`
	Args      map[string]interface{} `json:"args,omitempty"`
}

// AgentRequest represents a request to process a message with AI
type AgentRequest struct {
	BaseMessage
	SessionKey string            `json:"session_key"`
	Message    string            `json:"message"`
	Model      string            `json:"model,omitempty"`
	Tools      []string          `json:"tools,omitempty"`
	Context    map[string]string `json:"context,omitempty"`
}

// AgentResponse represents the AI's response
type AgentResponse struct {
	BaseMessage
	SessionKey string            `json:"session_key"`
	RequestID  string            `json:"request_id"`
	Response   string            `json:"response"`
	ToolCalls  []ToolCall        `json:"tool_calls,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// ToolCall represents a tool function call
type ToolCall struct {
	ID     string                 `json:"id"`
	Name   string                 `json:"name"`
	Args   map[string]interface{} `json:"args"`
	Result string                 `json:"result,omitempty"`
	Error  string                 `json:"error,omitempty"`
}

// HealthCheck represents a health check request/response
type HealthCheck struct {
	BaseMessage
	Status   string                 `json:"status"`
	Services map[string]interface{} `json:"services,omitempty"`
}

// SessionList represents a list of active sessions
type SessionList struct {
	BaseMessage
	Sessions []SessionInfo `json:"sessions"`
}

// SessionInfo contains information about an active session
type SessionInfo struct {
	Key          string            `json:"key"`
	UserID       string            `json:"user_id"`
	ChannelID    string            `json:"channel_id"`
	CreatedAt    time.Time         `json:"created_at,omitempty"`
	LastMessage  time.Time         `json:"last_message"`
	MessageCount int               `json:"message_count"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// ChatMessage represents a chat message from a TUI/SSH client
type ChatMessage struct {
	BaseMessage
	SessionKey string `json:"session_key"`
	UserID     string `json:"user_id,omitempty"`
	RequestID  string `json:"request_id,omitempty"` // For correlating stream responses
	Text       string `json:"text"`
	// Attachments are ids of images uploaded with POST /api/media, to go
	// with this message (rich clients).
	Attachments []string `json:"attachments,omitempty"`
	// Mode is ChatModeNormal or, on a threads.live.v1 connection,
	// ChatModeInterrupt: stop the session's turn first.
	Mode string `json:"mode,omitempty"`
}

// CommandMessage represents a slash command from a TUI/SSH client
type CommandMessage struct {
	BaseMessage
	SessionKey string `json:"session_key"`
	Command    string `json:"command"`
	Args       string `json:"args,omitempty"`
}

// StreamStart signals the beginning of a streaming AI response
type StreamStart struct {
	BaseMessage
	SessionKey string `json:"session_key"`
	RequestID  string `json:"request_id"`
	// UserMessageID is the stored row of the turn's user message.
	UserMessageID string `json:"user_message_id,omitempty"`
	// threads.live.v1 (messages_threads_live.go); omitted when empty.
	Seq     int    `json:"seq,omitempty"`
	Mirror  bool   `json:"mirror,omitempty"`
	By      string `json:"by,omitempty"`
	Catchup bool   `json:"catchup,omitempty"`
	// Truncated (catch-up): the start of the turn is missing.
	Truncated bool `json:"truncated,omitempty"`
	// UserMessage (mirrors): the user message the turn answers.
	UserMessage *ThreadMessage `json:"user_message,omitempty"`
	// TraceID names the turn in the gateway's logs and call log: random,
	// opaque, the same on every connection the turn is sent to. Omitted
	// when the turn has none.
	TraceID string `json:"trace_id,omitempty"`
	// TMs is the gateway's monotonic clock when the frame was sent, in
	// milliseconds since the gateway process started (docs/rich-client.md
	// "Trace id and frame times"). Only differences between two values of
	// one gateway run mean anything. Omitted when zero.
	TMs int64 `json:"t_ms,omitempty"`
}

// StreamDelta delivers a text chunk during streaming
type StreamDelta struct {
	BaseMessage
	SessionKey string `json:"session_key"`
	RequestID  string `json:"request_id"`
	Delta      string `json:"delta"`
	// threads.live.v1 (messages_threads_live.go); omitted when empty.
	Seq     int    `json:"seq,omitempty"`
	Mirror  bool   `json:"mirror,omitempty"`
	By      string `json:"by,omitempty"`
	Catchup bool   `json:"catchup,omitempty"`
	// TMs: see StreamStart.TMs.
	TMs int64 `json:"t_ms,omitempty"`
}

// StreamEnd signals the completion of a streaming response
type StreamEnd struct {
	BaseMessage
	SessionKey       string `json:"session_key"`
	RequestID        string `json:"request_id"`
	Content          string `json:"content"`                     // final complete content
	PromptTokens     int    `json:"prompt_tokens,omitempty"`     // tokens used for prompt/context
	CompletionTokens int    `json:"completion_tokens,omitempty"` // tokens used for completion
	TotalTokens      int    `json:"total_tokens,omitempty"`      // total tokens used
	Model            string `json:"model,omitempty"`             // model that generated the response
	ContextWindow    int    `json:"context_window,omitempty"`    // model's context window size in tokens
	// ContextTokens is how much of the window the conversation occupies:
	// the full prompt of the turn's last round trip, cached part included.
	// PromptTokens is not that: it is the turn's sum of uncached input, so
	// with prompt caching it stays small however long the conversation is.
	ContextTokens int     `json:"context_tokens,omitempty"`
	RequestCost   float64 `json:"request_cost,omitempty"` // cost of this request in USD
	SessionCost   float64 `json:"session_cost,omitempty"` // cumulative session cost in USD
	// AwaitingUser says whether the reply ends by waiting on the user (an
	// answer or a decision), as the model itself marked it
	// (AwaitingUserMarker). Present only when the model was asked to mark
	// its replies, which is when a rich client is showing the session;
	// absent means the gateway does not know.
	AwaitingUser *bool `json:"awaiting_user,omitempty"`
	// MessageID is the stored row of the reply ("" when none was stored).
	MessageID string `json:"message_id,omitempty"`
	// threads.live.v1 (messages_threads_live.go); omitted when empty.
	Seq     int    `json:"seq,omitempty"`
	Mirror  bool   `json:"mirror,omitempty"`
	By      string `json:"by,omitempty"`
	Catchup bool   `json:"catchup,omitempty"`
	// Cancelled (live connections): the turn was stopped; By says who.
	Cancelled bool `json:"cancelled,omitempty"`
	// TMs: see StreamStart.TMs.
	TMs int64 `json:"t_ms,omitempty"`
}

// ToolEvent represents a tool execution lifecycle event
type ToolEvent struct {
	BaseMessage
	SessionKey string        `json:"session_key"`
	RequestID  string        `json:"request_id"`
	ToolName   string        `json:"tool_name"`
	EventType  string        `json:"event_type"` // "start", "complete", "error"
	Args       string        `json:"args,omitempty"`
	Result     string        `json:"result,omitempty"`
	Error      string        `json:"error,omitempty"`
	Duration   time.Duration `json:"duration,omitempty"`
	// threads.live.v1 (messages_threads_live.go); omitted when empty.
	Seq     int    `json:"seq,omitempty"`
	Mirror  bool   `json:"mirror,omitempty"`
	By      string `json:"by,omitempty"`
	Catchup bool   `json:"catchup,omitempty"`
	// Truncated (catch-up copies only): args or result were cut to 2 KiB
	// each; the stored history has the whole result.
	Truncated bool `json:"truncated,omitempty"`
}

// SessionSwitch represents a session management request/response
type SessionSwitch struct {
	BaseMessage
	SessionKey string        `json:"session_key,omitempty"`
	UserID     string        `json:"user_id,omitempty"`
	Action     string        `json:"action"`               // "create", "switch", "list", "history", "watch", "policy"
	RequestID  string        `json:"request_id,omitempty"` // For correlating responses with specific tabs
	Model      string        `json:"model,omitempty"`
	CreatedAt  time.Time     `json:"created_at,omitempty"`
	Sessions   []SessionInfo `json:"sessions,omitempty"`
	History    MessageList   `json:"history,omitempty"`
	// Action "policy": what happens to the session's work when no client
	// has it open any more. StopOnDisconnect nil leaves the setting as it
	// is; GraceSeconds 0 means the default.
	StopOnDisconnect *bool `json:"stop_on_disconnect,omitempty"`
	GraceSeconds     int   `json:"grace_seconds,omitempty"`
}

// MessageInfo is a lightweight message representation for session history
type MessageInfo struct {
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
}

// CommandResponse delivers the result of a slash command
type CommandResponse struct {
	BaseMessage
	SessionKey string `json:"session_key"`
	// RequestID ties a notice to the chat request it is about ("queued",
	// "steered"; conduit-5uw3). Empty for slash-command responses.
	RequestID string `json:"request_id,omitempty"`
	Command   string `json:"command"`
	Response  string `json:"response"`
	Model     string `json:"model,omitempty"`
	// MessageID ("steered"): the stored row of the folded message.
	MessageID string `json:"message_id,omitempty"`
	// ApprovalCode ("approval" on live connections): the code to answer.
	ApprovalCode string `json:"approval_code,omitempty"`
	// ApprovalExpiresAt (an approval prompt on live connections): when the
	// prompt stops taking an answer, RFC 3339 UTC. The response text says
	// the same in words fixed when it was written.
	ApprovalExpiresAt string `json:"approval_expires_at,omitempty"`
	// Truncated (a prompt in a catch-up): its text was cut to 4 KiB.
	Truncated bool `json:"truncated,omitempty"`
	// threads.live.v1 (messages_threads_live.go); omitted when empty.
	Seq     int    `json:"seq,omitempty"`
	Mirror  bool   `json:"mirror,omitempty"`
	By      string `json:"by,omitempty"`
	Catchup bool   `json:"catchup,omitempty"`
}

// ErrorResponse delivers an error notification to the client
type ErrorResponse struct {
	BaseMessage
	SessionKey string `json:"session_key,omitempty"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	// RequestID echoes the request id of the frame refused, for frames
	// that carry one (surface_view_show). Omitted when empty, so every
	// other error frame is unchanged.
	RequestID string `json:"request_id,omitempty"`
	// WidgetID names the home tile a read_only refusal is about. Omitted
	// when empty, so every other error frame is unchanged.
	WidgetID string `json:"widget_id,omitempty"`
	// ThreadID names the thread a chat_message was refused for (code
	// archived, threads.v1 connections). Omitted when empty.
	ThreadID string `json:"thread_id,omitempty"`
	// threads.live.v1 (messages_threads_live.go); omitted when empty.
	Seq     int    `json:"seq,omitempty"`
	Mirror  bool   `json:"mirror,omitempty"`
	By      string `json:"by,omitempty"`
	Catchup bool   `json:"catchup,omitempty"`
}

// GatewayInfo delivers server metadata to the client on connect, and again
// to a member's connections when what they may use changes (and to an
// owner's shared.v1 connections when the household appears or goes).
type GatewayInfo struct {
	BaseMessage
	AssistantName string            `json:"assistant_name"`
	Version       string            `json:"version,omitempty"`
	GitCommit     string            `json:"git_commit,omitempty"`
	UptimeSeconds int64             `json:"uptime_seconds,omitempty"`
	ModelAliases  map[string]string `json:"model_aliases,omitempty"`
	ToolCount     int               `json:"tool_count,omitempty"`
	SkillCount    int               `json:"skill_count,omitempty"`
	// GatewayID names this gateway install: the same at every address and
	// for every token, and for no other install. A client that keeps
	// records per person keeps them by it. Absent when the gateway has no
	// token secret.
	GatewayID string `json:"gateway_id,omitempty"`
	// LAN is how to reach this gateway on the local network
	// (messages_lan.go). Owner and member connections only; absent when
	// the gateway has no token secret or lan.enabled is false.
	LAN *LANInfo `json:"lan,omitempty"`
	// Principal says who this connection acts for (multi-user design 5.9).
	// Sent to every connection once the install has members, always to a
	// member's; absent otherwise, which means the owner.
	Principal *PrincipalInfo `json:"principal,omitempty"`
	// Features lists what a member's connection may use; sent to members
	// only. A false or missing feature is not available.
	Features *GatewayFeatures `json:"features,omitempty"`
	// Plugins names the plugins whose data endpoints a member's connection
	// may use (POST /api/plugins/<name>/ingest, query and call), so a
	// client offers only those. Sent to members only, empty for one who
	// has none; the owner's connection may use them all and is sent no
	// list.
	Plugins []string `json:"plugins,omitzero"`
	// Supports names the optional protocols the gateway honours for this
	// connection's principal ("threads.v1" and "threads.memos.v1"), so a client knows
	// before its hello whether to wait for them. Omitted when empty.
	Supports []string `json:"supports,omitempty"`
}

// PrincipalInfo is gateway_info.principal.
type PrincipalInfo struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // owner, member or system
	DisplayName string `json:"display_name,omitempty"`
}

// GatewayFeatures is gateway_info.features: the owner-side features a
// member's client must hide when false.
type GatewayFeatures struct {
	HomeScreen  bool `json:"home_screen"`
	Entities    bool `json:"entities"`
	Voice       bool `json:"voice"`
	MediaUpload bool `json:"media_upload"`
	SharedSpace bool `json:"shared_space"`
	Relay       bool `json:"relay"`
	// HomePages and SavedViews: the member may declare
	// surface.home.pages.v1 and surface.views.v1, for pages and views of
	// their own.
	HomePages  bool `json:"home_pages"`
	SavedViews bool `json:"saved_views"`
}

// ParseMessage parses a JSON message into the appropriate struct
func ParseMessage(data []byte) (interface{}, error) {
	var base BaseMessage
	if err := json.Unmarshal(data, &base); err != nil {
		return nil, err
	}

	switch base.Type {
	case TypeIncomingMessage:
		var msg IncomingMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeOutgoingMessage:
		var msg OutgoingMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeChannelStatus:
		var msg ChannelStatus
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeChannelCommand:
		var msg ChannelCommand
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeAgentRequest:
		var msg AgentRequest
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeAgentResponse:
		var msg AgentResponse
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeHealthCheck:
		var msg HealthCheck
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSessionList:
		var msg SessionList
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeChatMessage:
		var msg ChatMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeCommandMessage:
		var msg CommandMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeStreamStart:
		var msg StreamStart
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeStreamDelta:
		var msg StreamDelta
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeStreamEnd:
		var msg StreamEnd
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeTurnWait:
		var msg TurnWait
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeToolEvent:
		var msg ToolEvent
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSessionSwitch:
		var msg SessionSwitch
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeCommandResponse:
		var msg CommandResponse
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeErrorResponse:
		var msg ErrorResponse
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeGatewayInfo:
		var msg GatewayInfo
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeClientHello:
		var msg ClientHello
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceOp:
		var msg SurfaceOp
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceSync:
		var msg SurfaceSync
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceEvent:
		var msg SurfaceEvent
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceDismiss:
		var msg SurfaceDismiss
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceCheck:
		var msg SurfaceCheck
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceItemAction:
		var msg SurfaceItemAction
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceItemUndo:
		var msg SurfaceItemUndo
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceCompose:
		var msg SurfaceCompose
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceSheetOpen:
		var msg SurfaceSheetOpen
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceSheetClose:
		var msg SurfaceSheetClose
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceBoardAction:
		var msg SurfaceBoardAction
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceRefresh:
		var msg SurfaceRefresh
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceSlider:
		var msg SurfaceSlider
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfacePlace:
		var msg SurfacePlace
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceReset:
		var msg SurfaceReset
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeToolPolicySet:
		var msg ToolPolicySet
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeSurfaceViewShow:
		var msg SurfaceViewShow
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeClientResult:
		var msg ClientResult
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	case TypeEntityCommand:
		var msg EntityCommand
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, err
		}
		return &msg, nil

	default:
		// Household frames (messages_shared.go, multi-user phase 3).
		if msg, ok, err := parseSharedFrame(base.Type, data); ok {
			return msg, err
		}
		// Thread sync frames (messages_threads.go).
		if msg, ok, err := parseThreadFrame(base.Type, data); ok {
			return msg, err
		}
		// House view frames (messages_house.go).
		if msg, ok, err := parseHouseFrame(base.Type, data); ok {
			return msg, err
		}
		// Focus timer frames (messages_focus.go).
		if msg, ok, err := parseFocusFrame(base.Type, data); ok {
			return msg, err
		}
		// Push notification frames (messages_push.go).
		if msg, ok, err := parsePushFrame(base.Type, data); ok {
			return msg, err
		}
		return &base, nil
	}
}
