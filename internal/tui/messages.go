package tui

import (
	"time"

	"conduit/internal/protocol"
)

// BubbleTea message types produced by the WebSocket read pump

// ConnectedMsg signals successful WebSocket connection
type ConnectedMsg struct{}

// DisconnectedMsg signals WebSocket disconnection
type DisconnectedMsg struct {
	Err error
}

// ReconnectingMsg signals a reconnection attempt
type ReconnectingMsg struct {
	Attempt int
}

// StreamStartMsg signals the beginning of a streaming AI response
type StreamStartMsg struct {
	SessionKey string
	RequestID  string
}

// StreamDeltaMsg delivers a text chunk during streaming
type StreamDeltaMsg struct {
	SessionKey string
	RequestID  string
	Delta      string
}

// StreamEndMsg signals completion of a streaming response
type StreamEndMsg struct {
	SessionKey       string
	RequestID        string
	Content          string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	// ContextTokens is how much of the window the conversation occupies
	// after the turn (the last round trip's full prompt, cached part
	// included). The context bar is drawn from it. PromptTokens is the
	// turn's sum of uncached input, which under prompt caching stays small
	// however long the conversation is.
	ContextTokens int
	Model         string
	ContextWindow int // model's context window size in tokens
	RequestCost   float64
	SessionCost   float64
}

// ToolEventMsg wraps a tool execution lifecycle event
type ToolEventMsg struct {
	protocol.ToolEvent
}

// QueuedNoticeCommand is the CommandResponse command the gateway uses to say
// a chat message is queued behind the session's running turn
// (conduit-31jg.66). The TUI shows the notice and marks the tab "queued"
// until the turn's StreamStart arrives; older TUIs show it as a plain
// system line.
const QueuedNoticeCommand = "queued"

// SteeredNoticeCommand ends a chat request whose message the gateway folded
// into the session's running turn (conduit-5uw3): that turn's reply answers
// it, and the request gets no StreamStart/StreamEnd of its own.
const SteeredNoticeCommand = "steered"

// TurnWaitMsg says what a turn is waiting for ("" = the wait is over).
type TurnWaitMsg struct {
	SessionKey string
	RequestID  string
	Text       string
}

// CommandResponseMsg delivers the result of a slash command
type CommandResponseMsg struct {
	SessionKey string
	RequestID  string
	Command    string
	Response   string
	Model      string
}

// SessionListMsg delivers the list of available sessions
type SessionListMsg struct {
	Sessions []protocol.SessionInfo
}

// SessionCreatedMsg signals that a new session was created
type SessionCreatedMsg struct {
	Key       string
	RequestID string // For correlating with the tab that made the request
	CreatedAt time.Time
}

// SessionSwitchedMsg signals that the session was switched, with history
type SessionSwitchedMsg struct {
	Key       string
	History   []protocol.MessageInfo
	Model     string
	CreatedAt time.Time
}

// GatewayInfoMsg delivers server metadata (e.g. agent name) from the gateway
type GatewayInfoMsg struct {
	AssistantName string
	Version       string
	GitCommit     string
	UptimeSeconds int64
	ModelAliases  map[string]string
	ToolCount     int
	SkillCount    int
	// Member is true when the connection is a household member's.
	Member bool
}

// ThinkingTickMsg drives the KITT scanner animation in the chat view.
type ThinkingTickMsg struct{}

// ErrorMsg signals an error from the gateway
type ErrorMsg struct {
	SessionKey string
	RequestID  string
	Code       string
	Message    string
}

// ShellResultMsg delivers the result of a shell escape command (! prefix)
type ShellResultMsg struct {
	SessionKey string
	Output     string
	Err        error
}
