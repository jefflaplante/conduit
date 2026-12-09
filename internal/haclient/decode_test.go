package haclient

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReadFrameStreamsAndTolerates(t *testing.T) {
	var got []rawState
	var dropped int
	target := func(id int) func(*json.Decoder) error {
		if id == 5 {
			return listOf(&got, &dropped)
		}
		return nil
	}
	f, err := readFrame(strings.NewReader(`{"id":5,"type":"result","success":true,"result":[{"entity_id":"switch.a","state":"on"},{"entity_id":3},{"entity_id":"switch.b","state":"off","attributes":{"x":[1,{"y":null}]}}],"extra":{"a":1}}`), target)
	if err != nil || !f.Success || f.ID != 5 || len(got) != 2 || got[1].EntityID != "switch.b" || dropped != 1 {
		t.Fatalf("frame %+v err %v got %+v", f, err, got)
	}
	got = nil
	// result before id: buffered, decoded at the end.
	f, err = readFrame(strings.NewReader(`{"type":"result","result":[{"entity_id":"switch.c","state":"on"}],"success":true,"id":5}`), target)
	if err != nil || len(got) != 1 || got[0].EntityID != "switch.c" {
		t.Fatalf("late result: %+v %v %+v", f, err, got)
	}
	// Wrong field types are ignored, not fatal.
	f, err = readFrame(strings.NewReader(`{"id":"x","type":7,"success":"yes","error":{"code":"timeout"}}`), target)
	if err != nil || f.Error == nil || f.Error.Code != "timeout" {
		t.Fatalf("tolerance: %+v %v", f, err)
	}
	for _, bad := range []string{`[]`, `{"id":5,"result":[{]}`, `{"id":5,"result":{}}`, ``} {
		if _, err := readFrame(strings.NewReader(bad), target); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
