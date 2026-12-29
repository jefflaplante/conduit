package monitoring

import (
	"context"
	"errors"
	"time"
)

// The gateway's performance metrics (docs/performance.md says which one
// answers which question). They live in one process-wide set, Perf(),
// because the places that record them (the WebSocket send path, the AI
// router, the tool loop) share no object to hang them on, and because a
// recording is a few atomic adds whether or not anything ever reads them.
//
// Label rules, enforced by how the families are built and checked by
// TestPerfLabelHygiene: every label is one of the fixed sets below. No
// session key, principal, user, thread, client name, topic, entity id,
// model name or error text is ever a label value; a WebSocket frame type
// outside FrameTypes counts as "other".

// Outcome label values, as indexes into OutcomeLabel.
const (
	OutcomeOK = iota
	OutcomeError
	OutcomeCancelled
)

// OutcomeLabel is how a timed operation ended.
var OutcomeLabel = LabelSet{Key: "outcome", Values: []string{"ok", "error", "cancelled"}}

// OutcomeOf maps an operation's error to an outcome index: nil is ok, a
// cancelled context is cancelled, anything else is error.
func OutcomeOf(err error) int {
	switch {
	case err == nil:
		return OutcomeOK
	case errors.Is(err, context.Canceled):
		return OutcomeCancelled
	}
	return OutcomeError
}

// Entity push frame kinds, as indexes into EntityFrameKindLabel.
const (
	EntityFrameSnapshot = iota
	EntityFrameDelta
)

// EntityFrameKindLabel is whether an entity_state frame was a snapshot or
// a delta.
var EntityFrameKindLabel = LabelSet{Key: "kind", Values: []string{"snapshot", "delta"}}

// Plugin ingest outcomes, as indexes into IngestOutcomeLabel.
const (
	IngestOK = iota
	IngestInvalid
	IngestNotAllowed
	IngestTooLarge
	IngestRateLimited
	IngestPluginFailed
	IngestDraining
)

// IngestOutcomeLabel is how a POST /api/plugins/<name>/ingest, .../query or
// .../call/<tool> ended.
var IngestOutcomeLabel = LabelSet{Key: "result", Values: []string{
	"ok", "invalid", "not_allowed", "too_large", "rate_limited", "plugin_failed", "draining"}}

// Outcomes of a read one plugin makes of another, as indexes into
// PeerOutcomeLabel.
const (
	PeerOK = iota
	PeerCached
	PeerNotAllowed
	PeerNotFound
	PeerTimeout
	PeerTooLarge
	PeerFailed
)

// PeerOutcomeLabel is how the gateway's read of one plugin's shared tool
// for another plugin's need ended; "cached" is an answer given again.
var PeerOutcomeLabel = LabelSet{Key: "peer_result", Values: []string{
	"ok", "cached", "not_allowed", "not_found", "timeout", "too_large", "failed"}}

// Who waited for a provider slot, as indexes into QueueClassLabel.
const (
	QueueLive = iota
	QueueBackground
)

// QueueClassLabel is whether a person waited for the call or nobody did.
var QueueClassLabel = LabelSet{Key: "class", Values: []string{"live", "background"}}

// Causes of a camera snapshot request's end, as indexes into
// CameraSnapshotCauseLabel.
const (
	CameraSnapshotOK = iota
	CameraSnapshotRateLimited
	CameraSnapshotTimeout
	CameraSnapshotAuth
	CameraSnapshotOffline
	CameraSnapshotServerError
	CameraSnapshotBadPicture
	CameraSnapshotOther
)

// CameraSnapshotCauseLabel is how one snapshot request to the camera
// system ended: a picture, or why there was none.
var CameraSnapshotCauseLabel = LabelSet{Key: "cause", Values: []string{
	"ok", "rate_limited", "timeout", "auth", "offline", "server_error", "bad_picture", "other"}}

// FrameTypeOther is the frame type every unlisted type is counted under.
const FrameTypeOther = "other"

// FrameTypes is the allow-list of WebSocket frame types a frame counter
// may be labelled with: the protocol's message types (a test in
// internal/gateway keeps it in step with internal/protocol), "system" for
// the plain notices the gateway sends, and "other".
var FrameTypes = []string{
	"agent_request", "agent_response", "approval_resolved",
	"channel_command", "channel_status", "chat_message", "client_call",
	"client_hello", "client_result", "command_message", "command_response",
	"camera_event", "entity_command", "entity_result", "entity_state", "error_response",
	"gateway_info", "health_check", "incoming_message", "outgoing_message",
	"house_changed", "house_entities", "house_entities_list", "house_get", "house_place", "house_result", "house_state", "house_unplace",
	"focus_activity_token", "focus_get", "focus_result", "focus_state", "focus_update",
	"push_presence", "push_register", "push_resolve", "push_resolved",
	"push_result", "push_test", "push_unregister",
	"relay_mute", "relay_mutes", "relay_notice", "session_info",
	"session_list", "session_switch", "shared_changed", "shared_delete",
	"shared_get", "shared_item", "shared_items", "shared_list",
	"shared_result", "stream_delta", "stream_end", "stream_start",
	"surface_ack", "surface_check", "surface_dismiss", "surface_event",
	"surface_item_action", "surface_item_result", "surface_item_undo", "surface_compose", "surface_board_action",
	"surface_op", "surface_place", "surface_refresh", "surface_reset", "surface_refreshed", "surface_sheet", "surface_sheet_close",
	"surface_sheet_open", "surface_slider", "surface_sync", "surface_view_show",
	"surface_view_shown", "surface_views", "system", "thread_ack",
	"thread_archived", "thread_history", "thread_memo_delete",
	"thread_memo_get", "thread_memos", "thread_message",
	"thread_message_get", "thread_op", "thread_settings", "thread_sync",
	"thread_update", "tool_event", "tool_policy", "tool_policy_set", "turn_wait",
	FrameTypeOther,
}

// FrameTypeLabel is the frame type label of the WebSocket frame counters.
var FrameTypeLabel = LabelSet{Key: "type", Values: FrameTypes}

var (
	frameTypeIndex = func() map[string]int {
		m := make(map[string]int, len(FrameTypes))
		for i, t := range FrameTypes {
			m[t] = i
		}
		return m
	}()
	frameTypeOtherIndex = frameTypeIndex[FrameTypeOther]
)

// FrameTypeIndex returns the index of a frame type in FrameTypeLabel;
// anything not on the allow-list is "other".
func FrameTypeIndex(frameType string) int {
	if i, ok := frameTypeIndex[frameType]; ok {
		return i
	}
	return frameTypeOtherIndex
}

// PerfMetrics is the set of performance metrics. Fields are recorded
// through directly: monitoring.Perf().WSDroppedDeltas.Inc().
type PerfMetrics struct {
	registry *Registry

	// WebSocket frames (gateway: queueFrame, the read loop).
	WSFramesSent         *CounterVec // by type
	WSFrameSentBytes     *CounterVec // by type
	WSFramesReceived     *CounterVec // by type
	WSFrameReceivedBytes *CounterVec // by type
	WSSendBufferDepth    *Histogram  // frames waiting in a connection's buffer, sampled at each enqueue
	WSDroppedDeltas      *Counter    // stream deltas dropped for a full buffer
	WSSlowClientCloses   *Counter    // connections closed for a full buffer
	WSHandshake          *HistogramVec

	// One streamed reply on the WebSocket sink, by how the turn ended.
	WSTurnDeltas     *HistogramVec
	WSTurnFirstDelta *HistogramVec
	WSTurnDuration   *HistogramVec

	// Provider calls (ai.Router.meterCall) and tools (tools.ExecutionEngine).
	ProviderCallDuration *HistogramVec
	ProviderTTFT         *HistogramVec
	QueueWait            *HistogramVec // calls on a provider with a limit, by class
	QueueAbandoned       *CounterVec   // by class
	ToolRoundDuration    *HistogramVec
	ToolCallDuration     *HistogramVec

	// Live-turn mirror (threads.live.v1).
	LiveMirrorRecipients   *Histogram // mirror connections per turn frame
	LiveMirrorFrames       *Counter
	LiveCatchups           *Counter
	LiveCatchupBufferBytes *Histogram // a turn's largest catch-up buffer
	LiveCatchupTruncations *Counter   // turns whose buffer had to drop frames

	// Thread sync.
	ThreadSnapshotBuild   *HistogramVec
	ThreadSnapshotThreads *Histogram
	ThreadHistoryQuery    *HistogramVec
	ThreadHistoryRows     *Histogram
	ThreadHistoryBytes    *Histogram

	// entity_state pusher.
	EntityPushTick           *Histogram
	EntityPushFrames         *CounterVec // by kind
	EntityPushBytes          *CounterVec // by kind
	EntityPushSkippedClients *Counter

	// HTTP media and cameras.
	MediaGetDuration       *HistogramVec
	MediaGetBytes          *Counter
	CameraSnapshotDuration *HistogramVec
	// CameraSnapshots counts snapshot requests to the camera system.
	CameraSnapshots *CounterVec // by cause

	// Plugin ingest (gateway/plugin_ingest.go).
	PluginIngest      *CounterVec // by result
	PluginIngestBytes *Counter
	// Plugin query (gateway/plugin_query.go).
	PluginQuery *CounterVec // by result
	// PluginPeer counts reads of one plugin for another.
	PluginPeer *CounterVec // by result
}

// Registry returns the registry the set is registered in.
func (p *PerfMetrics) Registry() *Registry { return p.registry }

// Bucket sets (docs/performance.md lists them by metric). A quantile read
// from a histogram is only as fine as the bucket it falls in, so each set
// is dense where its metric's values are; durations are exposed in seconds.
var (
	// ioBuckets: database reads, HTTP handlers, handshakes. Most are under
	// a millisecond on a quiet gateway, so they start at 100 µs.
	ioBuckets = DurationBuckets(100*time.Microsecond, 250*time.Microsecond, 500*time.Microsecond,
		time.Millisecond, 2500*time.Microsecond, 5*time.Millisecond, 10*time.Millisecond,
		25*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond, 250*time.Millisecond,
		500*time.Millisecond, time.Second, 2500*time.Millisecond, 5*time.Second, 10*time.Second)
	// latencyBuckets: waits that are a millisecond against a local model or
	// a cached tool and many seconds against a remote one: the first delta,
	// time to first token, a tool call, a tool round.
	latencyBuckets = DurationBuckets(100*time.Microsecond, 250*time.Microsecond, 500*time.Microsecond,
		time.Millisecond, 2500*time.Microsecond, 5*time.Millisecond, 10*time.Millisecond,
		25*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond, 250*time.Millisecond,
		500*time.Millisecond, time.Second, 2*time.Second, 5*time.Second, 10*time.Second,
		20*time.Second, 30*time.Second, time.Minute, 2*time.Minute, 5*time.Minute)
	// turnBuckets: whole provider calls and whole turns, seconds to minutes.
	turnBuckets = DurationBuckets(250*time.Millisecond, 500*time.Millisecond, time.Second,
		2*time.Second, 3*time.Second, 5*time.Second, 7500*time.Millisecond, 10*time.Second,
		15*time.Second, 20*time.Second, 30*time.Second, 45*time.Second, time.Minute,
		90*time.Second, 2*time.Minute, 3*time.Minute, 5*time.Minute, 10*time.Minute)
	// tickBuckets: the entity pusher's tick.
	tickBuckets = DurationBuckets(50*time.Microsecond, 100*time.Microsecond, 250*time.Microsecond,
		500*time.Microsecond, time.Millisecond, 2500*time.Microsecond, 5*time.Millisecond,
		10*time.Millisecond, 25*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond,
		250*time.Millisecond, 500*time.Millisecond, time.Second, 2500*time.Millisecond)
	// Counts have a bound for each of the small values, so 0, 1, 2 and 3
	// are told apart exactly.
	// A connection's send buffer holds 256 frames: a full one lands in +Inf.
	// Sampled for every frame sent, so the set is kept short.
	sendDepthBuckets = CountBuckets(0, 1, 2, 3, 4, 8, 16, 32, 64, 128, 192, 255)
	deltaBuckets     = CountBuckets(0, 1, 2, 3, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000)
	fanoutBuckets    = CountBuckets(0, 1, 2, 3, 4, 5, 6, 8, 12, 16, 32)
	rowBuckets       = CountBuckets(0, 1, 2, 3, 4, 5, 10, 15, 20, 25, 50, 75, 100, 150, 200, 300, 500)
	byteBuckets      = CountBuckets(256, 1<<10, 4<<10, 16<<10, 64<<10, 128<<10, 256<<10, 512<<10,
		1<<20, 2<<20, 4<<20)
)

// NewPerfMetrics builds a fresh set in its own registry (tests; the gateway
// uses Perf()).
func NewPerfMetrics() *PerfMetrics {
	r := NewRegistry()
	return &PerfMetrics{
		registry: r,

		WSFramesSent:         r.NewCounterVec("conduit_ws_frames_sent_total", "WebSocket frames queued to clients, by frame type", FrameTypeLabel),
		WSFrameSentBytes:     r.NewCounterVec("conduit_ws_frame_sent_bytes_total", "Encoded bytes of WebSocket frames queued to clients, by frame type", FrameTypeLabel),
		WSFramesReceived:     r.NewCounterVec("conduit_ws_frames_received_total", "WebSocket frames read from clients, by frame type", FrameTypeLabel),
		WSFrameReceivedBytes: r.NewCounterVec("conduit_ws_frame_received_bytes_total", "Bytes of WebSocket frames read from clients, by frame type", FrameTypeLabel),
		WSSendBufferDepth:    r.NewHistogram("conduit_ws_send_buffer_depth", "Frames waiting in a connection's send buffer, sampled at each enqueue (a full buffer is above the last bucket)", sendDepthBuckets),
		WSDroppedDeltas:      r.NewCounter("conduit_ws_dropped_deltas_total", "Stream deltas dropped because a connection's send buffer was full"),
		WSSlowClientCloses:   r.NewCounter("conduit_ws_slow_client_closes_total", "Connections closed because the client was not reading"),
		WSHandshake:          r.NewHistogramVec("conduit_ws_handshake_duration_seconds", "WebSocket connect: authentication, upgrade and the first gateway_info, by outcome", ioBuckets, OutcomeLabel),

		WSTurnDeltas:     r.NewHistogramVec("conduit_ws_turn_deltas", "Stream deltas sent in one streamed reply, by how the turn ended", deltaBuckets, OutcomeLabel),
		WSTurnFirstDelta: r.NewHistogramVec("conduit_ws_turn_first_delta_seconds", "Time from stream_start to the first stream delta, by how the turn ended", latencyBuckets, OutcomeLabel),
		WSTurnDuration:   r.NewHistogramVec("conduit_ws_turn_duration_seconds", "Time from stream_start to the end of the turn, by how the turn ended", turnBuckets, OutcomeLabel),

		ProviderCallDuration: r.NewHistogramVec("conduit_provider_call_duration_seconds", "One model provider call, by outcome", turnBuckets, OutcomeLabel),
		ProviderTTFT:         r.NewHistogramVec("conduit_provider_ttft_seconds", "Time to the first text of a streaming provider call, by outcome", latencyBuckets, OutcomeLabel),
		QueueWait:            r.NewHistogramVec("conduit_provider_queue_wait_seconds", "Waiting for a slot of a provider with a concurrency limit (0 when one was free), by class", latencyBuckets, QueueClassLabel),
		QueueAbandoned:       r.NewCounterVec("conduit_provider_queue_abandoned_total", "Waits for a provider slot that ended without one (stopped or out of time), by class", QueueClassLabel),
		ToolRoundDuration:    r.NewHistogramVec("conduit_tool_round_duration_seconds", "Running the tool calls of one round of the tool loop, by outcome", latencyBuckets, OutcomeLabel),
		ToolCallDuration:     r.NewHistogramVec("conduit_tool_call_duration_seconds", "One tool call, by outcome", latencyBuckets, OutcomeLabel),

		LiveMirrorRecipients:   r.NewHistogram("conduit_live_mirror_recipients", "Mirror connections one frame of a live turn was sent to", fanoutBuckets),
		LiveMirrorFrames:       r.NewCounter("conduit_live_mirror_frames_total", "Frames of live turns sent to mirror connections"),
		LiveCatchups:           r.NewCounter("conduit_live_catchups_total", "Catch-ups sent to connections that opened a session mid-turn"),
		LiveCatchupBufferBytes: r.NewHistogram("conduit_live_catchup_buffer_bytes", "Largest size a live turn's catch-up buffer reached", byteBuckets),
		LiveCatchupTruncations: r.NewCounter("conduit_live_catchup_truncations_total", "Live turns whose catch-up buffer dropped frames"),

		ThreadSnapshotBuild:   r.NewHistogramVec("conduit_thread_snapshot_build_seconds", "Building one thread list snapshot, by outcome", ioBuckets, OutcomeLabel),
		ThreadSnapshotThreads: r.NewHistogram("conduit_thread_snapshot_threads", "Threads in a thread list snapshot", rowBuckets),
		ThreadHistoryQuery:    r.NewHistogramVec("conduit_thread_history_query_seconds", "Reading one page of thread history, by outcome", ioBuckets, OutcomeLabel),
		ThreadHistoryRows:     r.NewHistogram("conduit_thread_history_rows", "Messages in a thread history page", rowBuckets),
		ThreadHistoryBytes:    r.NewHistogram("conduit_thread_history_bytes", "Encoded size of a thread history page", byteBuckets),

		EntityPushTick:           r.NewHistogram("conduit_entity_push_tick_seconds", "One tick of the entity_state pusher over every client", tickBuckets),
		EntityPushFrames:         r.NewCounterVec("conduit_entity_push_frames_total", "entity_state frames queued, by kind", EntityFrameKindLabel),
		EntityPushBytes:          r.NewCounterVec("conduit_entity_push_bytes_total", "Encoded bytes of entity_state frames queued, by kind", EntityFrameKindLabel),
		EntityPushSkippedClients: r.NewCounter("conduit_entity_push_skipped_clients_total", "Clients a pusher tick skipped because their send buffer was over half full"),

		MediaGetDuration:       r.NewHistogramVec("conduit_media_get_duration_seconds", "Serving GET /api/media/<id>, by outcome", ioBuckets, OutcomeLabel),
		MediaGetBytes:          r.NewCounter("conduit_media_get_bytes_total", "Image bytes served by GET /api/media/<id>"),
		CameraSnapshotDuration: r.NewHistogramVec("conduit_camera_snapshot_duration_seconds", "Fetching one camera snapshot, by outcome", ioBuckets, OutcomeLabel),
		CameraSnapshots:        r.NewCounterVec("conduit_camera_snapshots_total", "Snapshot requests to the camera system, by how they ended", CameraSnapshotCauseLabel),

		PluginIngest:      r.NewCounterVec("conduit_plugin_ingest_total", "Bodies posted to POST /api/plugins/<name>/ingest and /call/<tool>, by result", IngestOutcomeLabel),
		PluginIngestBytes: r.NewCounter("conduit_plugin_ingest_bytes_total", "Bytes of accepted bodies handed to a plugin's ingest and device tools"),
		PluginQuery:       r.NewCounterVec("conduit_plugin_query_total", "Questions posted to POST /api/plugins/<name>/query, by result", IngestOutcomeLabel),
		PluginPeer:        r.NewCounterVec("conduit_plugin_peer_total", "Reads of a plugin's shared tool for another plugin, by result", PeerOutcomeLabel),
	}
}

var perf = NewPerfMetrics()

// Perf returns the process-wide performance metrics.
func Perf() *PerfMetrics { return perf }

// processStart is the origin of the gateway's monotonic clock: the moment
// this package was initialised.
var processStart = time.Now()

// MonoMs is the gateway's monotonic clock: milliseconds since the process
// started, never 0 (the first millisecond reads 1) and never going back
// when the wall clock is set. It is what stream frames carry as t_ms; it
// means nothing across a restart.
func MonoMs() int64 {
	if ms := time.Since(processStart).Milliseconds(); ms > 0 {
		return ms
	}
	return 1
}
