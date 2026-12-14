//go:build manual

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// fakeAnthropic is a stand-in for the Anthropic Messages API. The gateway's
// real Anthropic provider talks to it over HTTP, so request building, SSE
// parsing, retries and usage accounting all run as they do in production.
//
// A turn's shape comes from a directive in the user's message:
//
//	bench{deltas=200 bytes=24 delay=2ms tools=3}
//
// deltas/bytes/delay shape the final streamed reply; tools is the number of
// tool rounds (one Read call each) the "model" asks for before it replies.
type fakeAnthropic struct {
	srv *httptest.Server

	streamCalls atomic.Int64
	plainCalls  atomic.Int64
	reqBytes    atomic.Int64
}

type directive struct {
	deltas int
	bytes  int
	delay  time.Duration
	tools  int
}

var directiveRE = regexp.MustCompile(`bench\{([^}]*)\}`)

func parseDirective(s string) (directive, bool) {
	m := directiveRE.FindStringSubmatch(s)
	if m == nil {
		return directive{}, false
	}
	d := directive{deltas: 100, bytes: 24}
	for _, kv := range strings.Fields(m[1]) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "deltas":
			d.deltas, _ = strconv.Atoi(v)
		case "bytes":
			d.bytes, _ = strconv.Atoi(v)
		case "tools":
			d.tools, _ = strconv.Atoi(v)
		case "delay":
			d.delay, _ = time.ParseDuration(v)
		}
	}
	return d, true
}

func newFakeAnthropic() *fakeAnthropic {
	f := &fakeAnthropic{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", f.handle)
	f.srv = httptest.NewServer(mux)
	return f
}

func (f *fakeAnthropic) URL() string { return f.srv.URL }
func (f *fakeAnthropic) Close()      { f.srv.Close() }

type fakeRequest struct {
	Stream   bool `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

func (f *fakeAnthropic) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.reqBytes.Add(int64(len(body)))
	var req fakeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Walk back from the newest message: tool results since the user's
	// directive tell which round of the turn this is.
	d := directive{deltas: 1, bytes: 8}
	done := 0
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if bytes.Contains(m.Content, []byte(`"tool_result"`)) {
			done++
			continue
		}
		if m.Role != "user" {
			continue
		}
		if got, ok := parseDirective(string(m.Content)); ok {
			d = got
		}
		break
	}

	if !req.Stream {
		// The gateway's tool loop asks for every round after the first
		// without streaming, so this path carries tool rounds and the
		// final reply of a tool turn.
		f.plainCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		const head = `{"id":"msg_bench","type":"message","role":"assistant","model":"claude-sonnet-4-6",`
		if done < d.tools {
			fmt.Fprintf(w, head+`"content":[{"type":"tool_use","id":"toolu_bench_%d_%d","name":"Read","input":{"path":"notes/bench.md"}}],`+
				`"stop_reason":"tool_use","usage":{"input_tokens":1200,"output_tokens":40}}`, time.Now().UnixNano(), done)
			return
		}
		text := strings.Repeat(strings.Repeat("x", max(d.bytes-1, 1))+" ", d.deltas)
		fmt.Fprintf(w, head+`"content":[{"type":"text","text":%q}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":1200,"output_tokens":%d}}`, text, len(text)/4+1)
		return
	}
	f.streamCalls.Add(1)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	fl, _ := w.(http.Flusher)
	event := func(name, data string) {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
	}
	flush := func() {
		if fl != nil {
			fl.Flush()
		}
	}

	event("message_start", `{"type":"message_start","message":{"id":"msg_bench","type":"message","role":"assistant",`+
		`"model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":1200,"output_tokens":1}}}`)

	if done < d.tools {
		id := fmt.Sprintf("toolu_bench_%d_%d", time.Now().UnixNano(), done)
		event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"`+id+`","name":"Read","input":{}}}`)
		event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"notes/bench.md\"}"}}`)
		event("content_block_stop", `{"type":"content_block_stop","index":0}`)
		event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}`)
		event("message_stop", `{"type":"message_stop"}`)
		flush()
		return
	}

	event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	flush()
	pad := strings.Repeat("x", 4096)
	for i := 0; i < d.deltas; i++ {
		if d.delay > 0 {
			time.Sleep(d.delay)
		}
		// Each delta carries the time it left the "model", so a client can
		// measure how long the gateway took to relay it.
		text := "~" + strconv.FormatInt(time.Now().UnixNano(), 10) + "~"
		if n := d.bytes - len(text) - 1; n > 0 {
			if n > len(pad) {
				n = len(pad)
			}
			text += pad[:n]
		}
		text += " "
		event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+text+`"}}`)
		if d.delay > 0 || i%16 == 15 {
			flush()
		}
	}
	event("content_block_stop", `{"type":"content_block_stop","index":0}`)
	event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":%d}}`, d.deltas*d.bytes/4+1))
	event("message_stop", `{"type":"message_stop"}`)
	flush()
}
