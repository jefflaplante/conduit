package protocol

import (
	"encoding/json"
	"testing"
)

func TestParseThreadFrames(t *testing.T) {
	cases := map[string]interface{}{
		`{"type":"thread_sync","rev":4}`: &ThreadSync{},
		`{"type":"thread_update","request_id":"r1","action":"create","thread":{"id":"t-a","title":"Thread 2","title_auto":true}}`: &ThreadUpdate{},
		`{"type":"thread_history","request_id":"h1","thread_id":"t-a","before":"m1","epoch":0}`:                                   &ThreadHistoryRequest{},
		`{"type":"thread_message_get","request_id":"g1","thread_id":"t-a","message_id":"m1"}`:                                     &ThreadMessageGet{},
		`{"type":"thread_archived","request_id":"a1","query":"alpha"}`:                                                            &ThreadArchivedRequest{},
		`{"type":"thread_settings","request_id":"s1","retention_days":30}`:                                                        &ThreadSettingsRequest{},
	}
	for raw, want := range cases {
		got, err := ParseMessage([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if gotT, wantT := typeName(got), typeName(want); gotT != wantT {
			t.Errorf("%s parsed as %s, want %s", raw, gotT, wantT)
		}
	}
	got, _ := ParseMessage([]byte(`{"type":"thread_history","request_id":"h","thread_id":"t-a","epoch":0}`))
	if h := got.(*ThreadHistoryRequest); h.Epoch == nil || *h.Epoch != 0 {
		t.Error("an explicit epoch 0 is not kept")
	}
	got, _ = ParseMessage([]byte(`{"type":"thread_settings","request_id":"s"}`))
	if s := got.(*ThreadSettingsRequest); s.RetentionDays != nil {
		t.Error("a get carries a value")
	}
}

func typeName(v interface{}) string {
	switch v.(type) {
	case *ThreadSync:
		return "sync"
	case *ThreadUpdate:
		return "update"
	case *ThreadHistoryRequest:
		return "history"
	case *ThreadMessageGet:
		return "get"
	case *ThreadArchivedRequest:
		return "archived"
	case *ThreadSettingsRequest:
		return "settings"
	}
	return "other"
}

// A busy op carries no rev; a snapshot always carries its threads.
func TestThreadOpEncoding(t *testing.T) {
	busy := true
	b, _ := json.Marshal(&ThreadOp{BaseMessage: BaseMessage{Type: TypeThreadOp}, Op: ThreadOpBusy, ID: "t-a", Busy: &busy})
	var m map[string]interface{}
	_ = json.Unmarshal(b, &m)
	if _, ok := m["rev"]; ok {
		t.Errorf("busy op carries rev: %s", b)
	}
	if m["busy"] != true {
		t.Errorf("busy: %s", b)
	}
}
