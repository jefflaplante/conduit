package protocol

import "encoding/json"

// Thread sync frames (docs/rich-client.md, "Threads"). A connection that
// declares CapabilityThreadsV1 in client_hello, and whose principal may
// chat (the owner, or an enabled household member), is sent a thread_op
// snapshot after the hello and every change to its principal's thread list
// after that; it may send thread_sync, thread_update, thread_history,
// thread_message_get, thread_archived and thread_settings. A connection
// that never declared it is sent none of them, so existing clients see the
// frames they always did.

// CapabilityThreadsV1 is declared by clients that keep the gateway's thread
// list.
const CapabilityThreadsV1 = "threads.v1"

// CapabilityThreadMemosV1 is advertised in gateway_info.supports next to
// threads.v1 when the gateway serves the memo frames (thread_memos,
// thread_memo_get, thread_memo_delete) to that connection; no hello
// declares it.
const CapabilityThreadMemosV1 = "threads.memos.v1"

const (
	// client -> gateway: ask for a snapshot (after a rev gap)
	TypeThreadSync MessageType = "thread_sync"
	// client -> gateway: change the list (create, rename, archive, ...)
	TypeThreadUpdate MessageType = "thread_update"
	// gateway -> client: a change to the list, or a snapshot
	TypeThreadOp MessageType = "thread_op"
	// gateway -> client: the outcome of a thread_update, to its sender
	TypeThreadAck MessageType = "thread_ack"
	// both: a page of a thread's transcript (request and answer)
	TypeThreadHistory MessageType = "thread_history"
	// both: one whole message (request and answer)
	TypeThreadMessageGet MessageType = "thread_message_get"
	// both: archived threads, paged or searched (request and answer)
	TypeThreadArchived MessageType = "thread_archived"
	// both: the principal's thread settings (get or set; answer and push)
	TypeThreadSettings MessageType = "thread_settings"
	// both: memos, paged or searched (request and answer)
	TypeThreadMemos MessageType = "thread_memos"
	// both: one memo whole (request and answer)
	TypeThreadMemoGet MessageType = "thread_memo_get"
	// both: delete one memo (request and answer)
	TypeThreadMemoDelete MessageType = "thread_memo_delete"
)

// Thread ops.
const (
	ThreadOpSnapshot = "snapshot"
	ThreadOpPut      = "thread.put"
	ThreadOpRemove   = "thread.remove"
	ThreadOpOrder    = "thread.order"
	ThreadOpBusy     = "thread.busy"
	// ThreadOpUnavailable replaces a snapshot the gateway could not build:
	// no rev; the client sends thread_sync again after RetryAfterMs.
	ThreadOpUnavailable = "unavailable"
)

// ThreadInfo is one thread as clients see it. Times are RFC 3339 UTC.
type ThreadInfo struct {
	ID               string `json:"id"`
	Main             bool   `json:"main,omitempty"`
	Title            string `json:"title"`
	TitleAuto        bool   `json:"title_auto"`
	SessionKey       string `json:"session_key"`
	Position         int    `json:"position"`
	Busy             bool   `json:"busy"`
	Keep             bool   `json:"keep"`
	StopOnDisconnect bool   `json:"stop_on_disconnect"`
	GraceSeconds     int    `json:"grace_seconds,omitempty"`
	Epoch            int64  `json:"epoch"`
	MessageCount     int    `json:"message_count"`
	// LastMessageID is the id of the last user or assistant message
	// stored in the thread's session (the id thread_history names as a
	// newest page's after_cursor, and stream_end as a turn's message_id),
	// read together with Epoch and MessageCount. Omitted when the session
	// has no such message.
	LastMessageID  string `json:"last_message_id,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	LastActivityAt string `json:"last_activity_at,omitempty"`
	// Archived threads only.
	ArchivedAt     string `json:"archived_at,omitempty"`
	ExpiresAt      string `json:"expires_at,omitempty"`
	RetentionState string `json:"retention_state,omitempty"`
}

// ThreadSnapshot is the thread_op "snapshot": the open list. Rev and
// Threads are always present (an empty list is []).
type ThreadSnapshot struct {
	BaseMessage
	Op      string       `json:"op"`
	Rev     int64        `json:"rev"`
	MaxOpen int          `json:"max_open"`
	Threads []ThreadInfo `json:"threads"`
}

// ThreadSync asks for a snapshot. Rev is the client's last revision
// (informational: the answer is always a full snapshot).
type ThreadSync struct {
	BaseMessage
	Rev int64 `json:"rev,omitempty"`
}

// ThreadSpec is a thread named in a thread_update.
type ThreadSpec struct {
	ID               string `json:"id"`
	Title            string `json:"title,omitempty"`
	TitleAuto        *bool  `json:"title_auto,omitempty"`
	SessionKey       string `json:"session_key,omitempty"`
	StopOnDisconnect *bool  `json:"stop_on_disconnect,omitempty"`
	GraceSeconds     int    `json:"grace_seconds,omitempty"`
}

// ThreadUpdate changes the list. Action is create, rename, archive,
// unarchive, keep, unkeep, reorder, policy or adopt.
type ThreadUpdate struct {
	BaseMessage
	RequestID string       `json:"request_id"`
	Action    string       `json:"action"`
	Thread    *ThreadSpec  `json:"thread,omitempty"`
	Threads   []ThreadSpec `json:"threads,omitempty"`
	Order     []string     `json:"order,omitempty"`
}

// ThreadOp is a change to the principal's list, or a snapshot of it.
type ThreadOp struct {
	BaseMessage
	Op string `json:"op"`
	// Rev is the list revision after the op. thread.busy carries none:
	// it is not part of the revision sequence.
	Rev     int64        `json:"rev,omitempty"`
	Thread  *ThreadInfo  `json:"thread,omitempty"`
	Threads []ThreadInfo `json:"threads,omitempty"`
	ID      string       `json:"id,omitempty"`
	Reason  string       `json:"reason,omitempty"`
	Order   []string     `json:"order,omitempty"`
	MaxOpen int          `json:"max_open,omitempty"`
	// thread.busy only. MessageCount and LastMessageID (as on ThreadInfo)
	// come from one read.
	Busy           *bool  `json:"busy,omitempty"`
	MessageCount   *int   `json:"message_count,omitempty"`
	LastMessageID  string `json:"last_message_id,omitempty"`
	LastActivityAt string `json:"last_activity_at,omitempty"`
	// unavailable only: when to send thread_sync again.
	RetryAfterMs int `json:"retry_after_ms,omitempty"`
	// RequestID is the thread_update that caused the op; By is the
	// client name (from client_hello) of the connection that caused it.
	// Both are omitted for ops with other causes.
	RequestID string `json:"request_id,omitempty"`
	By        string `json:"by,omitempty"`
}

// ThreadAdopted maps a client's local thread to the gateway's. MappedTo
// is set (to ID) when the entry named a thread the gateway already had,
// so no op was sent for it. Thread is the resulting thread.
type ThreadAdopted struct {
	LocalID  string      `json:"local_id"`
	ID       string      `json:"id"`
	MappedTo string      `json:"mapped_to,omitempty"`
	Thread   *ThreadInfo `json:"thread,omitempty"`
}

// ThreadRefused is an adopt entry the gateway did not take. For the local
// Main entry (local id "main") whose session this connection may use,
// Reason and RegisteredAs say what the gateway knows of that session.
type ThreadRefused struct {
	LocalID      string `json:"local_id"`
	Code         string `json:"code"`
	Message      string `json:"message,omitempty"`
	Reason       string `json:"reason,omitempty"`
	RegisteredAs string `json:"registered_as,omitempty"`
}

// ThreadAck answers a thread_update that was applied (or changed nothing).
// It follows the ops the update caused.
type ThreadAck struct {
	BaseMessage
	RequestID string          `json:"request_id"`
	Action    string          `json:"action"`
	Rev       int64           `json:"rev"`
	Changed   bool            `json:"changed"`
	ID        string          `json:"id,omitempty"`
	Adopted   []ThreadAdopted `json:"adopted,omitempty"`
	Refused   []ThreadRefused `json:"refused,omitempty"`
	// Thread is the resulting thread of an unarchive.
	Thread *ThreadInfo `json:"thread,omitempty"`
}

// ThreadHistoryRequest asks for a page of a thread's transcript. Before or
// After names an anchor message id; with neither the newest page comes.
// Epoch is the transcript epoch the client's anchor belongs to.
type ThreadHistoryRequest struct {
	BaseMessage
	RequestID string `json:"request_id"`
	ThreadID  string `json:"thread_id"`
	Before    string `json:"before,omitempty"`
	After     string `json:"after,omitempty"`
	Epoch     *int64 `json:"epoch,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
}

// ThreadMedia is an image attached to a message.
type ThreadMedia struct {
	ID string `json:"id"`
}

// ThreadMessage is one transcript message in history.
type ThreadMessage struct {
	ID        string        `json:"id"`
	Role      string        `json:"role"`
	Content   string        `json:"content"`
	Timestamp string        `json:"timestamp"`
	Kind      string        `json:"kind,omitempty"`
	Media     []ThreadMedia `json:"media,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
	Length    int           `json:"length,omitempty"`
	Offset    int           `json:"offset,omitempty"`
}

// ThreadHistory is a page of a transcript. Messages is never null.
type ThreadHistory struct {
	BaseMessage
	RequestID  string `json:"request_id"`
	ThreadID   string `json:"thread_id"`
	SessionKey string `json:"session_key"`
	Epoch      int64  `json:"epoch"`
	Reset      bool   `json:"reset"`
	HasMore    bool   `json:"has_more"`
	Archived   bool   `json:"archived"`
	// AfterCursor is the message id to send as "after" next to get what
	// is written from now on ("" for an empty thread).
	AfterCursor string          `json:"after_cursor"`
	Messages    []ThreadMessage `json:"messages"`
}

// ThreadMessageGet asks for (and answers with) one message, or the range
// of it from Offset (bytes) whose encoded size fits MaxBytes (default and
// at most 1 MiB). The answer's message has truncated true while more
// follows; read on from offset + the content's byte length.
type ThreadMessageGet struct {
	BaseMessage
	RequestID string         `json:"request_id"`
	ThreadID  string         `json:"thread_id"`
	MessageID string         `json:"message_id"`
	Offset    int            `json:"offset,omitempty"`
	MaxBytes  int            `json:"max_bytes,omitempty"`
	Message   *ThreadMessage `json:"message,omitempty"`
}

// ThreadArchivedRequest asks for a page of archived threads (Cursor from
// the previous answer's next) or searches them (Query).
type ThreadArchivedRequest struct {
	BaseMessage
	RequestID string `json:"request_id"`
	Cursor    string `json:"cursor,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Query     string `json:"query,omitempty"`
}

// ThreadArchivedEntry is an archived thread, with the match for a search.
type ThreadArchivedEntry struct {
	ThreadInfo
	Snippet   string `json:"snippet,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	// A thread with a memo row: its id, state (waiting, in_progress,
	// ready), coverage (none, partial, full) and why it is not ready.
	MemoID       string `json:"memo_id,omitempty"`
	MemoState    string `json:"memo_state,omitempty"`
	MemoReason   string `json:"memo_reason,omitempty"`
	MemoCoverage string `json:"memo_coverage,omitempty"`
	// DeleteAfter is the earliest time retention may delete the thread
	// (absent when it never will: kept, archived automatically, forever).
	DeleteAfter string `json:"delete_after,omitempty"`
	// Deletion is the deletion mode when it is not "on" (off, verbatim):
	// with off, DeleteAfter is what would happen if it were enabled now.
	Deletion string `json:"deletion,omitempty"`
}

// ThreadArchived answers thread_archived. Threads is never null.
type ThreadArchived struct {
	BaseMessage
	RequestID string                `json:"request_id"`
	Query     string                `json:"query,omitempty"`
	Threads   []ThreadArchivedEntry `json:"threads"`
	Next      string                `json:"next,omitempty"`
}

// ThreadSettingsRequest gets (RetentionDays nil) or sets the principal's
// archive retention.
type ThreadSettingsRequest struct {
	BaseMessage
	RequestID     string `json:"request_id"`
	RetentionDays *int   `json:"retention_days,omitempty"`
}

// ThreadSettings is the principal's thread settings. RetentionDays 0 is
// forever. Pruning is "memo_first": a due thread is deleted only after its
// memo is written.
type ThreadSettings struct {
	BaseMessage
	RequestID        string `json:"request_id,omitempty"`
	RetentionDays    int    `json:"retention_days"`
	Chosen           bool   `json:"chosen"`
	DefaultDays      int    `json:"default_days"`
	MaxDays          int    `json:"max_days,omitempty"`
	RetentionChoices []int  `json:"retention_choices"`
	Pruning          string `json:"pruning"`
	// Deletion is the owner's threads.deletion mode: off (nothing is ever
	// deleted), verbatim or on. Not settable from a client.
	Deletion string `json:"deletion"`
	// DeletionEnabledAt is when deletion was enabled (nothing is deleted
	// for 14 days after it); absent while it is off.
	DeletionEnabledAt string `json:"deletion_enabled_at,omitempty"`
	// SummariesEnabledAt is when deletion became on (a thread whose memo
	// is a summary waits 14 days after it); absent unless deletion is on.
	SummariesEnabledAt string `json:"summaries_enabled_at,omitempty"`
	// SummaryReviewDays is how long a summary memo is ready before its
	// thread may be deleted (threads.summary_review_days).
	SummaryReviewDays int `json:"summary_review_days"`
	// ClockAnomaly is set while the retention clock is suspended
	// ("clock_jump": until the owner runs `conduit thread retention
	// accept-clock`): nothing is deleted.
	ClockAnomaly string `json:"clock_anomaly,omitempty"`
	MaxOpen      int    `json:"max_open"`
	MaxKept      int    `json:"max_kept"`
}

// parseThreadFrame decodes the client -> gateway thread frames; ok is false
// for any other type.
func parseThreadFrame(t MessageType, data []byte) (interface{}, bool, error) {
	var msg interface{}
	switch t {
	case TypeThreadSync:
		msg = &ThreadSync{}
	case TypeThreadUpdate:
		msg = &ThreadUpdate{}
	case TypeThreadHistory:
		msg = &ThreadHistoryRequest{}
	case TypeThreadMessageGet:
		msg = &ThreadMessageGet{}
	case TypeThreadArchived:
		msg = &ThreadArchivedRequest{}
	case TypeThreadSettings:
		msg = &ThreadSettingsRequest{}
	case TypeThreadMemos:
		msg = &ThreadMemosRequest{}
	case TypeThreadMemoGet:
		msg = &ThreadMemoGet{}
	case TypeThreadMemoDelete:
		msg = &ThreadMemoDelete{}
	default:
		return nil, false, nil
	}
	if err := json.Unmarshal(data, msg); err != nil {
		return nil, true, err
	}
	return msg, true, nil
}

// ThreadMemoInfo is a memo as clients see it. Summary is whole in
// thread_memo_get; the list carries Snippet instead.
type ThreadMemoInfo struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id"`
	Title    string `json:"title"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
	// Kind is "verbatim" (the conversation's own messages) or "summary"
	// (written by a model from all of them); clients label a summary as
	// such. Coverage is none, partial or full; a ready memo is full.
	Kind       string `json:"kind,omitempty"`
	Coverage   string `json:"coverage"`
	ChunksRead int    `json:"chunks_read"`
	CharsRead  int    `json:"chars_read"`
	TotalChars int    `json:"total_chars"`
	Summary    string `json:"summary,omitempty"`
	Snippet    string `json:"snippet,omitempty"`
	// MediaIDs (thread_memo_get only) are the images the thread's messages
	// referenced, kept while the memo exists; only those the reader may
	// fetch are listed.
	MediaIDs        []string `json:"media_ids,omitempty"`
	MessageCount    int      `json:"message_count"`
	Model           string   `json:"model,omitempty"`
	ThreadCreatedAt string   `json:"thread_created_at,omitempty"`
	ArchivedAt      string   `json:"archived_at,omitempty"`
	DeletedAt       string   `json:"deleted_at,omitempty"`
	NextAttemptAt   string   `json:"next_attempt_at,omitempty"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

// ThreadMemosRequest asks for a page of memos (Cursor) or searches them.
type ThreadMemosRequest struct {
	BaseMessage
	RequestID string `json:"request_id"`
	Cursor    string `json:"cursor,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Query     string `json:"query,omitempty"`
}

// ThreadMemos answers thread_memos. Memos is never null.
type ThreadMemos struct {
	BaseMessage
	RequestID string           `json:"request_id"`
	Query     string           `json:"query,omitempty"`
	Memos     []ThreadMemoInfo `json:"memos"`
	Next      string           `json:"next,omitempty"`
}

// ThreadMemoGet asks for (and answers with) one memo.
type ThreadMemoGet struct {
	BaseMessage
	RequestID string          `json:"request_id"`
	MemoID    string          `json:"memo_id"`
	Memo      *ThreadMemoInfo `json:"memo,omitempty"`
}

// ThreadMemoDelete deletes one memo; the answer has Deleted true.
type ThreadMemoDelete struct {
	BaseMessage
	RequestID string `json:"request_id"`
	MemoID    string `json:"memo_id"`
	Deleted   bool   `json:"deleted,omitempty"`
}
