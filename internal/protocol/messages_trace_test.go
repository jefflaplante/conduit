package protocol

import (
	"encoding/json"
	"testing"
	"time"
)

// The wire contract of trace_id and t_ms (docs/rich-client.md "Trace id and
// frame times"): additive, both left out when empty, so a stream frame
// without them is byte for byte what it was before they existed.

func traceBase(t MessageType, id string) BaseMessage {
	return BaseMessage{Type: t, ID: id, Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func TestStreamFrames_GoldenWithoutTraceFields(t *testing.T) {
	cases := []struct {
		name string
		msg  interface{}
		want string
	}{
		{"stream_start", &StreamStart{BaseMessage: traceBase(TypeStreamStart, "ss_1"), SessionKey: "tui_alpha", RequestID: "r1", UserMessageID: "m-1"},
			`{"type":"stream_start","id":"ss_1","timestamp":"2026-01-02T03:04:05Z","session_key":"tui_alpha","request_id":"r1","user_message_id":"m-1"}`},
		{"stream_delta", &StreamDelta{BaseMessage: traceBase(TypeStreamDelta, "sd_1"), SessionKey: "tui_alpha", RequestID: "r1", Delta: "Acme "},
			`{"type":"stream_delta","id":"sd_1","timestamp":"2026-01-02T03:04:05Z","session_key":"tui_alpha","request_id":"r1","delta":"Acme "}`},
		{"stream_end", &StreamEnd{BaseMessage: traceBase(TypeStreamEnd, "se_1"), SessionKey: "tui_alpha", RequestID: "r1", Content: "Acme quotes", MessageID: "m-2"},
			`{"type":"stream_end","id":"se_1","timestamp":"2026-01-02T03:04:05Z","session_key":"tui_alpha","request_id":"r1","content":"Acme quotes","message_id":"m-2"}`},
	}
	for _, c := range cases {
		got, err := json.Marshal(c.msg)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if string(got) != c.want {
			t.Errorf("%s without trace fields:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func TestStreamFrames_GoldenWithTraceFields(t *testing.T) {
	const trace = "0123456789abcdef0123456789abcdef"
	cases := []struct {
		name string
		msg  interface{}
		want string
	}{
		{"stream_start", &StreamStart{BaseMessage: traceBase(TypeStreamStart, "ss_1"), SessionKey: "tui_alpha", RequestID: "r1", UserMessageID: "m-1", TraceID: trace, TMs: 4200},
			`{"type":"stream_start","id":"ss_1","timestamp":"2026-01-02T03:04:05Z","session_key":"tui_alpha","request_id":"r1","user_message_id":"m-1","trace_id":"0123456789abcdef0123456789abcdef","t_ms":4200}`},
		{"stream_delta", &StreamDelta{BaseMessage: traceBase(TypeStreamDelta, "sd_1"), SessionKey: "tui_alpha", RequestID: "r1", Delta: "Acme ", Seq: 2, TMs: 4310},
			`{"type":"stream_delta","id":"sd_1","timestamp":"2026-01-02T03:04:05Z","session_key":"tui_alpha","request_id":"r1","delta":"Acme ","seq":2,"t_ms":4310}`},
		{"stream_end", &StreamEnd{BaseMessage: traceBase(TypeStreamEnd, "se_1"), SessionKey: "tui_alpha", RequestID: "r1", Content: "Acme quotes", MessageID: "m-2", TMs: 5000},
			`{"type":"stream_end","id":"se_1","timestamp":"2026-01-02T03:04:05Z","session_key":"tui_alpha","request_id":"r1","content":"Acme quotes","message_id":"m-2","t_ms":5000}`},
	}
	for _, c := range cases {
		got, err := json.Marshal(c.msg)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if string(got) != c.want {
			t.Errorf("%s with trace fields:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// A reader built before the fields existed ignores them; one built after
// reads frames that lack them as zero values.
func TestStreamFrames_ReadWithAndWithoutTraceFields(t *testing.T) {
	type oldStreamStart struct {
		BaseMessage
		SessionKey string `json:"session_key"`
		RequestID  string `json:"request_id"`
	}
	with := `{"type":"stream_start","id":"ss_1","session_key":"tui_alpha","request_id":"r1","trace_id":"0123456789abcdef0123456789abcdef","t_ms":4200}`
	var old oldStreamStart
	if err := json.Unmarshal([]byte(with), &old); err != nil || old.RequestID != "r1" || old.SessionKey != "tui_alpha" {
		t.Fatalf("an older reader could not read the frame: %+v, %v", old, err)
	}
	parsed, err := ParseMessage([]byte(with))
	if err != nil {
		t.Fatal(err)
	}
	ss, ok := parsed.(*StreamStart)
	if !ok || ss.TraceID != "0123456789abcdef0123456789abcdef" || ss.TMs != 4200 {
		t.Fatalf("parsed = %#v", parsed)
	}
	parsed, err = ParseMessage([]byte(`{"type":"stream_delta","id":"sd_1","session_key":"tui_alpha","delta":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if sd, ok := parsed.(*StreamDelta); !ok || sd.TMs != 0 {
		t.Fatalf("a delta without t_ms = %#v", parsed)
	}
}

func TestBaseMessage_FrameType(t *testing.T) {
	var m interface{} = &StreamDelta{BaseMessage: BaseMessage{Type: TypeStreamDelta}}
	ft, ok := m.(interface{ FrameType() MessageType })
	if !ok || ft.FrameType() != TypeStreamDelta {
		t.Fatalf("a message does not report its frame type: %v", ok)
	}
}
