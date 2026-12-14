package models

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The one-pass text delta decode must give what the lenient decode gives,
// and must leave everything else to it.
func TestTextDeltaFastPathMatchesLenient(t *testing.T) {
	lenient := func(data []byte) (StreamEvent, error) {
		// The lenient path alone: a leading space defeats the prefix test.
		var e StreamEvent
		err := json.Unmarshal(append([]byte(" "), data...), &e)
		return e, err
	}
	cases := []struct {
		in   string
		fast bool
	}{
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`, true},
		{`{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":""}}`, true},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a\"b\né 😀"}}`, true},
		{`{"type":"content_block_delta","delta":{"text":"x","type":"text_delta"},"index":1}`, true},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\""}}`, false},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":null}}`, false},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":7}}`, false},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta"}}`, false},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x","extra":1}}`, false},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"},"usage":{"output_tokens":2}}`, false},
		{`{"type":"content_block_delta","index":"0","delta":{"type":"text_delta","text":"x"}}`, false},
		{`{"type":"content_block_delta","index":0,"delta":null}`, false},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"x"}}`, false},
		{`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`, false},
		{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}} trailing`, false},
	}
	for _, c := range cases {
		var probe StreamEvent
		if got := probe.decodeTextDelta([]byte(c.in)); got != c.fast {
			t.Errorf("fast path taken = %v, want %v: %s", got, c.fast, c.in)
		}
		var e StreamEvent
		err := json.Unmarshal([]byte(c.in), &e)
		want, wantErr := lenient([]byte(c.in))
		if (err != nil) != (wantErr != nil) {
			t.Errorf("error = %v, lenient error = %v: %s", err, wantErr, c.in)
			continue
		}
		if err == nil && !reflect.DeepEqual(e, want) {
			t.Errorf("decoded %+v (delta %+v), lenient %+v (delta %+v): %s", e, e.Delta, want, want.Delta, c.in)
		}
	}
}
