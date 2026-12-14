package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/logging"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/tools"

	"github.com/gorilla/websocket"
)

// Performance metrics and per-turn tracing as the gateway wires them
// (docs/performance.md): frame accounting, the trace id and frame times on
// the wire, the same id in the logs and the call log, label hygiene of the
// whole /prometheus answer, and who may read it.

func tmsOf(m map[string]interface{}) int64 {
	f, _ := m["t_ms"].(float64)
	return int64(f)
}

// The stream frames of a turn carry t_ms, stream_start carries the trace
// id, tool events carry neither; a mirror gets the very same values.
func TestTrace_StreamFramesCarryTraceIDAndFrameTimes(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "client-one", true)
	b := liveClient(t, gw, "b", "u-b", "client-two", true)
	a.Watch(sess.Key)
	b.Watch(sess.Key)

	const trace = "0123456789abcdef0123456789abcdef"
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1", userText: "compare Acme quotes"}
	ctx := logging.WithTraceID(ai.WithCurrentUserMessageID(context.Background(), "m-1"), trace)
	before := monitoring.MonoMs()
	cb := s.Begin(ctx)
	cb("Acme ", false)
	s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "WebSearch", EventType: "start"})
	time.Sleep(3 * time.Millisecond)
	cb("quotes", true)
	s.Finish(ctx, &TurnResult{Content: "Acme quotes", Raw: "Acme quotes", ReplyMessageID: "m-2"})
	after := monitoring.MonoMs()

	af, bf := turnFrames(t, a), turnFrames(t, b)
	if len(af) != 5 || len(bf) != 5 {
		t.Fatalf("starter %d frames, mirror %d frames", len(af), len(bf))
	}
	last := int64(0)
	for i, f := range af {
		typ := f["type"].(string)
		tms := tmsOf(f)
		switch typ {
		case "tool_event":
			if _, has := f["t_ms"]; has {
				t.Fatalf("a tool_event carries t_ms: %v", f)
			}
			continue
		case "stream_start", "stream_delta", "stream_end":
			if tms < before || tms > after {
				t.Fatalf("%s t_ms = %d, want within [%d, %d]", typ, tms, before, after)
			}
			if tms < last {
				t.Fatalf("frame %d (%s): t_ms went back from %d to %d", i, typ, last, tms)
			}
			last = tms
		}
		if got := f["trace_id"]; (typ == "stream_start") != (got == trace) {
			t.Fatalf("%s trace_id = %v", typ, got)
		}
		// Mirrors: decided once per frame, so the same on every connection.
		if tmsOf(bf[i]) != tms || bf[i]["trace_id"] != f["trace_id"] {
			t.Fatalf("mirror frame %d differs: starter %v, mirror %v", i, f, bf[i])
		}
	}
	if tmsOf(af[4]) <= tmsOf(af[0]) {
		t.Fatalf("stream_end t_ms %d is not after stream_start %d", tmsOf(af[4]), tmsOf(af[0]))
	}
}

// A turn whose context has no trace id sends no trace_id field at all.
func TestTrace_NoTraceIDNoField(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "client-one", false)
	a.Watch(sess.Key)
	runSinkTurn(t, gw, a, sess.Key, nil)
	for _, f := range turnFrames(t, a) {
		if _, has := f["trace_id"]; has {
			t.Fatalf("frame carries trace_id without a trace: %v", f)
		}
	}
}

// A connection that opens the session mid-turn is caught up with frames
// that keep the time they were first sent (the merged delta: of its last
// part), so differences against the live frames that follow still hold.
func TestTrace_CatchUpKeepsFrameTimes(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "client-one", true)
	b := liveClient(t, gw, "b", "u-b", "client-two", true)
	a.Watch(sess.Key)

	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1", userText: "hello"}
	ctx := logging.WithTraceID(ai.WithCurrentUserMessageID(context.Background(), "m-1"), "feedfacefeedfacefeedfacefeedface")
	cb := s.Begin(ctx)
	cb("one ", false)
	time.Sleep(3 * time.Millisecond)
	cb("two ", false)
	sentBy := monitoring.MonoMs()
	time.Sleep(3 * time.Millisecond)
	b.Watch(sess.Key)
	gw.liveJoin(b, sess.Key)
	cb("three", true)
	s.Finish(ctx, &TurnResult{Content: "one two three", Raw: "one two three"})

	af, bf := turnFrames(t, a), turnFrames(t, b)
	if len(bf) != 4 || bf[0]["type"] != "stream_start" || bf[1]["catchup"] != true || bf[1]["delta"] != "one two " {
		t.Fatalf("joiner frames = %v", bf)
	}
	if bf[0]["trace_id"] != "feedfacefeedfacefeedfacefeedface" || tmsOf(bf[0]) != tmsOf(af[0]) {
		t.Fatalf("caught-up stream_start = %v, starter's = %v", bf[0], af[0])
	}
	// The merged catch-up delta is as new as "two ", the starter's 2nd delta.
	if tmsOf(bf[1]) != tmsOf(af[2]) || tmsOf(bf[1]) > sentBy {
		t.Fatalf("caught-up delta t_ms = %d, want %d (sent by %d)", tmsOf(bf[1]), tmsOf(af[2]), sentBy)
	}
	if tmsOf(bf[2]) < tmsOf(bf[1]) || tmsOf(bf[3]) < tmsOf(bf[2]) {
		t.Fatalf("joiner t_ms not in order: %v", bf)
	}
}

func counterValue(v *monitoring.CounterVec, frameType string) uint64 {
	return v.At(monitoring.FrameTypeIndex(frameType)).Value()
}

// The send path counts frames and bytes by type, samples the buffer's
// depth, counts a dropped delta and a slow client's close once.
func TestPerf_SendPathAccounting(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	p := monitoring.Perf()
	c := &Client{ID: "c1", Role: "client", Send: make(chan []byte, 2), CloseFrame: make(chan []byte, 1)}

	sentBefore, bytesBefore := counterValue(p.WSFramesSent, "stream_delta"), counterValue(p.WSFrameSentBytes, "stream_delta")
	depthBefore := p.WSSendBufferDepth.Snapshot().Count
	droppedBefore, closesBefore := p.WSDroppedDeltas.Value(), p.WSSlowClientCloses.Value()

	delta := &protocol.StreamDelta{BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamDelta, ID: "sd"}, Delta: "x"}
	gw.sendToClient(c, delta)
	gw.sendToClient(c, delta)
	size := uint64(len(<-c.Send))
	c.Send <- []byte("{}") // full again
	if got := counterValue(p.WSFramesSent, "stream_delta") - sentBefore; got < 2 {
		t.Fatalf("stream_delta frames sent = %d, want at least 2", got)
	}
	if got := counterValue(p.WSFrameSentBytes, "stream_delta") - bytesBefore; got != 2*size {
		t.Fatalf("stream_delta bytes sent = %d, want %d", got, 2*size)
	}

	gw.sendToClient(c, delta) // dropped: the buffer is full
	if got := p.WSDroppedDeltas.Value() - droppedBefore; got < 1 {
		t.Fatalf("dropped deltas = %d, want at least 1", got)
	}
	if got := counterValue(p.WSFramesSent, "stream_delta") - sentBefore; got != 2 {
		t.Fatalf("a dropped delta was counted as sent (%d)", got)
	}
	if got := p.WSSlowClientCloses.Value() - closesBefore; got != 0 {
		t.Fatalf("a dropped delta closed the connection (%d)", got)
	}
	end := &protocol.StreamEnd{BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamEnd, ID: "se"}}
	gw.sendToClient(c, end)
	gw.sendToClient(c, end) // once per client
	if got := p.WSSlowClientCloses.Value() - closesBefore; got != 1 {
		t.Fatalf("slow client closes = %d, want 1", got)
	}
	if got := p.WSSendBufferDepth.Snapshot().Count - depthBefore; got < 5 {
		t.Fatalf("buffer depth samples = %d, want at least 5 (one per enqueue attempt)", got)
	}
}

// A frame type is read from the frame and matched against the allow-list:
// free text never becomes a label.
func TestPerf_FrameTypeFromAllowList(t *testing.T) {
	other := monitoring.FrameTypeIndex(monitoring.FrameTypeOther)
	cases := map[string]interface{}{
		"stream_delta": &protocol.StreamDelta{BaseMessage: protocol.BaseMessage{Type: protocol.TypeStreamDelta}},
		"thread_op":    &protocol.ThreadSnapshot{BaseMessage: protocol.BaseMessage{Type: protocol.TypeThreadOp}},
		"system":       map[string]string{"type": "system", "content": "x"},
		"gateway_info": map[string]interface{}{"type": "gateway_info"},
	}
	for want, msg := range cases {
		if got := monitoring.FrameTypes[frameTypeIndex(msg)]; got != want {
			t.Errorf("frame type of %T = %q, want %q", msg, got, want)
		}
	}
	for _, msg := range []interface{}{
		nil, "text", 42,
		&protocol.BaseMessage{Type: "tui_alpha_session"},
		map[string]string{"type": "owner@example.com"},
		map[string]interface{}{"type": 7},
	} {
		if got := frameTypeIndex(msg); got != other {
			t.Errorf("frame type of %#v = %q, want other", msg, monitoring.FrameTypes[got])
		}
	}

	p := monitoring.Perf()
	before := counterValue(p.WSFramesReceived, monitoring.FrameTypeOther)
	parsed, err := protocol.ParseMessage([]byte(`{"type":"tui_alpha_session","id":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	countFrameReceived(parsed, 10)
	countFrameReceived(nil, 3) // unreadable
	if got := counterValue(p.WSFramesReceived, monitoring.FrameTypeOther) - before; got != 2 {
		t.Fatalf("frames received as other = %d, want 2", got)
	}
}

// Every message type the protocol declares is on the metrics allow-list,
// so a new frame is counted under its own name and not as "other".
func TestPerf_FrameTypeAllowListCoversProtocol(t *testing.T) {
	fset := token.NewFileSet()
	dir := filepath.Join("..", "protocol")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	found := 0
	{
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				vs, ok := n.(*ast.ValueSpec)
				if !ok {
					return true
				}
				if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "MessageType" {
					return true
				}
				for _, v := range vs.Values {
					lit, ok := v.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					name, _ := strconv.Unquote(lit.Value)
					found++
					if monitoring.FrameTypeLabel.Index(name) < 0 {
						t.Errorf("protocol message type %q is not in monitoring.FrameTypes", name)
					}
				}
				return true
			})
		}
	}
	if found < 40 {
		t.Fatalf("found only %d protocol message types: the scan is broken", found)
	}
}

// The streamed reply is observed once, under how the turn ended.
func TestPerf_TurnObservedByOutcome(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "client-one", false)
	a.Watch(sess.Key)
	p := monitoring.Perf()
	count := func(v *monitoring.HistogramVec, o int) uint64 { return v.At(o).Snapshot().Count }
	okBefore, firstBefore := count(p.WSTurnDeltas, monitoring.OutcomeOK), count(p.WSTurnFirstDelta, monitoring.OutcomeOK)
	sumBefore := p.WSTurnDeltas.At(monitoring.OutcomeOK).Snapshot().Sum
	errBefore, cancelBefore := count(p.WSTurnDuration, monitoring.OutcomeError), count(p.WSTurnDuration, monitoring.OutcomeCancelled)

	runSinkTurn(t, gw, a, sess.Key, nil) // two deltas
	if got := count(p.WSTurnDeltas, monitoring.OutcomeOK) - okBefore; got != 1 {
		t.Fatalf("ok turns observed = %d, want 1", got)
	}
	if got := p.WSTurnDeltas.At(monitoring.OutcomeOK).Snapshot().Sum - sumBefore; got != 2 {
		t.Fatalf("deltas observed = %v, want 2", got)
	}
	if got := count(p.WSTurnFirstDelta, monitoring.OutcomeOK) - firstBefore; got != 1 {
		t.Fatalf("first-delta observations = %d, want 1", got)
	}

	for _, res := range []*TurnResult{{Err: context.DeadlineExceeded}, {Cancelled: true, Err: context.Canceled}} {
		s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r2"}
		s.Begin(context.Background())
		s.Finish(context.Background(), res)
		s.Finish(context.Background(), res) // a second Finish records nothing
	}
	if got := count(p.WSTurnDuration, monitoring.OutcomeError) - errBefore; got != 1 {
		t.Fatalf("error turns observed = %d, want 1", got)
	}
	if got := count(p.WSTurnDuration, monitoring.OutcomeCancelled) - cancelBefore; got != 1 {
		t.Fatalf("cancelled turns observed = %d, want 1", got)
	}

	// Dropped while queued: never began, not a streamed reply.
	total := func() uint64 {
		return count(p.WSTurnDuration, 0) + count(p.WSTurnDuration, 1) + count(p.WSTurnDuration, 2)
	}
	beforeDropped := total()
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r3"}
	s.Finish(context.Background(), &TurnResult{Dropped: true})
	if total() != beforeDropped {
		t.Fatal("a turn that never began was observed")
	}
	drainAll(t, a)
}

// traceLogBuffer is a log sink several goroutines write to.
type traceLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *traceLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *traceLogBuffer) lines(t *testing.T) []map[string]interface{} {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]interface{}
	sc := bufio.NewScanner(bytes.NewReader(s.b.Bytes()))
	for sc.Scan() {
		var m map[string]interface{}
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

// One turn, end to end: the trace id the client is sent on stream_start is
// the one on the turn's log lines (runner, router, provider calls, tool
// round, WebSocket sink) and on its call-log records, and a second turn
// gets another.
func TestTrace_OneIDAcrossWireLogsAndCallLog(t *testing.T) {
	gw, store, _, reg := newSteerTestGateway(t)
	close(reg.gate) // the Probe tool answers at once

	logs := &traceLogBuffer{}
	logger := logging.NewWithWriter("info", "json", logs)
	prev := logging.Default()
	logging.SetDefault(logger)
	t.Cleanup(func() { logging.SetDefault(prev) })
	gw.logger = logger
	gw.turns().logger = logger

	callLogPath := filepath.Join(t.TempDir(), "llm-calls.jsonl")
	gw.ai.SetCallLog(ai.NewCallLog(ai.CallLogOptions{Path: callLogPath}))

	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a := liveClient(t, gw, "a", "u-a", "client-one", true)

	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "deploy"})
	first := turnFrames(t, a)
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r2", Text: "again"})
	second := turnFrames(t, a)

	traceOf := func(frames []map[string]interface{}) string {
		t.Helper()
		if len(frames) == 0 || frames[0]["type"] != "stream_start" {
			t.Fatalf("turn frames = %v", frames)
		}
		id, _ := frames[0]["trace_id"].(string)
		if len(id) != 32 {
			t.Fatalf("stream_start trace_id = %q, want 32 hex digits", id)
		}
		if tmsOf(frames[0]) <= 0 || tmsOf(frames[len(frames)-1]) < tmsOf(frames[0]) {
			t.Fatalf("frame times: %v", frames)
		}
		return id
	}
	trace1, trace2 := traceOf(first), traceOf(second)
	if trace1 == trace2 {
		t.Fatal("two turns share a trace id")
	}

	seen := map[string]int{}
	for _, l := range logs.lines(t) {
		if l["trace_id"] == trace1 {
			seen[l["msg"].(string)]++
		}
	}
	for msg, want := range map[string]int{
		"turn started":       1, // runner: the message became a turn
		"router route":       1, // router
		"provider call":      2, // one before the tool call, one after
		"tool round":         1, // tool loop
		"ws stream finished": 1, // WebSocket sink
		"turn finished":      1,
	} {
		if seen[msg] != want {
			t.Errorf("log lines %q with the turn's trace id = %d, want %d (all: %v)", msg, seen[msg], want, seen)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := gw.ai.CloseCallLog(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(callLogPath)
	if err != nil {
		t.Fatal(err)
	}
	byTrace := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec ai.CallRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("call log line %q: %v", line, err)
		}
		if rec.TurnID == "" {
			t.Errorf("call record lost its turn_id: %s", line)
		}
		byTrace[rec.TraceID]++
	}
	if byTrace[trace1] != 2 || byTrace[trace2] < 1 || byTrace[""] != 0 {
		t.Fatalf("call log records by trace id = %v, want 2 for %s", byTrace, trace1)
	}
}

// perfAllowed is the label table of the gateway's whole /prometheus
// answer: the performance metrics as registered, and the two older series
// that carry a label.
func perfAllowed(metric, key string) ([]string, bool) {
	switch {
	case metric == "conduit_status" && key == "status":
		return []string{"healthy", "degraded", "error"}, true
	case metric == "conduit_config_updates_total" && key == "outcome":
		out := make([]string, 0, len(monitoring.ConfigUpdateOutcomes))
		for _, o := range monitoring.ConfigUpdateOutcomes {
			out = append(out, string(o))
		}
		return out, true
	}
	for _, d := range monitoring.Perf().Registry().Descs() {
		if d.Label == nil || d.Label.Key != key {
			continue
		}
		name := d.Name
		if d.Type == "histogram" {
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				if metric == name+suffix {
					return d.Label.Values, true
				}
			}
			continue
		}
		if metric == name {
			return d.Label.Values, true
		}
	}
	return nil, false
}

func getDiagnostics(t *testing.T, h http.Handler, path string, md map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if md != nil {
		req = req.WithContext(context.WithValue(req.Context(), middleware.AuthContextKey, &middleware.AuthInfo{ClientName: "c", Metadata: md}))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Label hygiene over the real endpoint, after real traffic with session
// keys, client names and a made-up frame type in it: every label key and
// value on /prometheus is from a declared fixed set, and none of that text
// is anywhere in the answer.
func TestPerf_PrometheusLabelHygiene(t *testing.T) {
	gw := createTestGateway(t)
	gw.ws = NewWebSocketService(gw.logger, websocket.Upgrader{}, 16)
	sess, _ := gw.sessions.GetOrCreateSession("u-private", "tui_private-session")
	a := liveClient(t, gw, "a", "u-private", "private-client-name", true)
	a.Watch(sess.Key)
	runSinkTurn(t, gw, a, sess.Key, nil)
	gw.sendToClient(a, map[string]string{"type": "private-frame-type"})
	countFrameReceived(&protocol.BaseMessage{Type: "another-private-type"}, 12)
	drainAll(t, a)

	rec := getDiagnostics(t, http.HandlerFunc(gw.handlePrometheusMetrics), "/prometheus", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, problem := range monitoring.LintExposition(body, perfAllowed) {
		t.Error(problem)
	}
	for _, private := range []string{"u-private", "tui_private-session", sess.Key, "private-client-name", "private-frame-type", "another-private-type"} {
		if strings.Contains(body, private) {
			t.Errorf("/prometheus contains %q", private)
		}
	}
	for _, want := range []string{
		"# TYPE conduit_ws_turn_first_delta_seconds histogram",
		`conduit_ws_turn_duration_seconds_bucket{outcome="ok",le="+Inf"} `,
		`conduit_ws_frames_sent_total{type="stream_delta"} `,
		`conduit_ws_frames_sent_total{type="other"} `,
		"conduit_ws_send_buffer_depth_count ",
		"conduit_ws_dropped_deltas_total ",
		"conduit_websocket_connections ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/prometheus lacks %q", want)
		}
	}
}

// /metrics and /prometheus, performance series included, are refused to a
// member token and served to owner and automation tokens.
func TestPerf_DiagnosticsRefuseMemberTokens(t *testing.T) {
	gw := createTestGateway(t)
	for path, h := range map[string]http.Handler{
		"/prometheus": gw.refuseMemberTokens(http.HandlerFunc(gw.handlePrometheusMetrics)),
		"/metrics":    gw.refuseMemberTokens(http.HandlerFunc(gw.handleMetrics)),
	} {
		member := getDiagnostics(t, h, path, map[string]string{"role": "member", "principal": "m_ana"})
		if member.Code != http.StatusForbidden {
			t.Errorf("%s with a member token: status %d, want 403", path, member.Code)
		}
		if strings.Contains(member.Body.String(), "conduit_") || strings.Contains(member.Body.String(), "performance") {
			t.Errorf("%s gave a member token metrics: %s", path, member.Body.String())
		}
		for _, role := range []string{"owner", "automation"} {
			ok := getDiagnostics(t, h, path, map[string]string{"role": role})
			if ok.Code != http.StatusOK {
				t.Errorf("%s with an %s token: status %d", path, role, ok.Code)
			}
			marker := "conduit_ws_send_buffer_depth_bucket"
			if path == "/metrics" {
				marker = `"performance":`
			}
			if !strings.Contains(ok.Body.String(), marker) {
				t.Errorf("%s with an %s token lacks %q", path, role, marker)
			}
		}
	}
}

// The JSON /metrics carries the compact form.
func TestPerf_MetricsJSONCompactForm(t *testing.T) {
	gw := createTestGateway(t)
	monitoring.Perf().WSDroppedDeltas.Inc()
	monitoring.Perf().ThreadHistoryQuery.At(monitoring.OutcomeOK).ObserveDuration(4 * time.Millisecond)
	rec := getDiagnostics(t, http.HandlerFunc(gw.handleMetrics), "/metrics", nil)
	var got struct {
		Performance struct {
			Dropped uint64 `json:"ws_dropped_deltas_total"`
			History map[string]struct {
				Count uint64  `json:"count"`
				P95   float64 `json:"p95"`
			} `json:"thread_history_query_seconds"`
		} `json:"performance"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, rec.Body.String())
	}
	if got.Performance.Dropped < 1 || got.Performance.History["ok"].Count < 1 || got.Performance.History["ok"].P95 <= 0 {
		t.Fatalf("performance = %+v", got.Performance)
	}
}

// The thread paths record at their call sites: the snapshot a hello gets,
// and a history page's query time, rows and bytes.
func TestPerf_ThreadSnapshotAndHistoryObserved(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	p := monitoring.Perf()
	snapBefore := p.ThreadSnapshotBuild.At(monitoring.OutcomeOK).Snapshot().Count
	sizeBefore := p.ThreadSnapshotThreads.Snapshot().Count
	c := threadClient(t, gw, "a", "client-one") // hello: one snapshot
	if got := p.ThreadSnapshotBuild.At(monitoring.OutcomeOK).Snapshot().Count - snapBefore; got < 1 {
		t.Fatalf("snapshot builds observed = %d", got)
	}
	if got := p.ThreadSnapshotThreads.Snapshot().Count - sizeBefore; got < 1 {
		t.Fatalf("snapshot sizes observed = %d", got)
	}

	update(gw, c, "c", "create", &protocol.ThreadSpec{ID: "t-p", Title: "P"})
	drainAll(t, c)
	th, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-p")
	for _, text := range []string{"one", "two", "three"} {
		if _, err := store.AddMessage(th.SessionKey, "user", text, nil); err != nil {
			t.Fatal(err)
		}
	}
	queries := p.ThreadHistoryQuery.At(monitoring.OutcomeOK).Snapshot()
	rows, bytesSent := p.ThreadHistoryRows.Snapshot(), p.ThreadHistoryBytes.Snapshot()
	gw.handleThreadHistory(c, &protocol.ThreadHistoryRequest{RequestID: "h1", ThreadID: "t-p"})
	frame := <-c.Send
	if got := p.ThreadHistoryQuery.At(monitoring.OutcomeOK).Snapshot().Count - queries.Count; got < 1 {
		t.Fatalf("history queries observed = %d, want at least 1", got)
	}
	if got := p.ThreadHistoryRows.Snapshot().Sum - rows.Sum; got != 3 {
		t.Fatalf("history rows observed = %v, want 3", got)
	}
	if got := p.ThreadHistoryBytes.Snapshot().Sum - bytesSent.Sum; got != float64(len(frame)) {
		t.Fatalf("history bytes observed = %v, want %d", got, len(frame))
	}
}

// A media GET is timed and its bytes counted; a miss counts as an error
// and adds no bytes.
func TestPerf_MediaGetObserved(t *testing.T) {
	g, _ := newMediaGateway(t)
	srv := mediaServer(t, g)
	data := mediaTestPNG(t, 12, 8)
	_, out := upload(t, srv, data, "chart.png")
	id, _ := out["id"].(string)

	p := monitoring.Perf()
	okBefore := p.MediaGetDuration.At(monitoring.OutcomeOK).Snapshot().Count
	errBefore := p.MediaGetDuration.At(monitoring.OutcomeError).Snapshot().Count
	bytesBefore := p.MediaGetBytes.Value()
	for _, path := range []string{"/api/media/" + id, "/api/media/" + strings.Repeat("0", len(id))} {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if got := p.MediaGetDuration.At(monitoring.OutcomeOK).Snapshot().Count - okBefore; got < 1 {
		t.Fatalf("media GETs ok = %d, want at least 1", got)
	}
	if got := p.MediaGetDuration.At(monitoring.OutcomeError).Snapshot().Count - errBefore; got < 1 {
		t.Fatalf("media GETs error = %d, want at least 1", got)
	}
	if got := p.MediaGetBytes.Value() - bytesBefore; got != uint64(len(data)) {
		t.Fatalf("media bytes = %d, want %d", got, len(data))
	}
}
