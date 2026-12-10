package protocol

import (
	"encoding/json"
	"testing"
)

func TestParseSharedFrames(t *testing.T) {
	cases := map[string]interface{}{
		`{"type":"shared_list","request_id":"r1","kind":"list"}`:                &SharedList{},
		`{"type":"shared_get","request_id":"r2","item_id":"sh_1"}`:              &SharedGet{},
		`{"type":"shared_delete","request_id":"r3","item_id":"sh_1"}`:           &SharedDelete{},
		`{"type":"relay_mute","request_id":"r4","sender":"m_ana","muted":true}`: &RelayMute{},
	}
	for raw, want := range cases {
		got, err := ParseMessage([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		switch g := got.(type) {
		case *SharedList:
			if _, ok := want.(*SharedList); !ok || g.RequestID != "r1" || g.Kind != "list" {
				t.Fatalf("%s: %+v", raw, g)
			}
		case *SharedGet:
			if _, ok := want.(*SharedGet); !ok || g.ItemID != "sh_1" {
				t.Fatalf("%s: %+v", raw, g)
			}
		case *SharedDelete:
			if _, ok := want.(*SharedDelete); !ok || g.RequestID != "r3" {
				t.Fatalf("%s: %+v", raw, g)
			}
		case *RelayMute:
			if _, ok := want.(*RelayMute); !ok || g.Sender != "m_ana" || !g.Muted {
				t.Fatalf("%s: %+v", raw, g)
			}
		default:
			t.Fatalf("%s parsed as %T", raw, got)
		}
	}
	if _, err := ParseMessage([]byte(`{"type":"shared_get","item_id":7}`)); err == nil {
		t.Fatal("bad frame accepted")
	}
	// Unknown types still parse as the base message.
	if got, err := ParseMessage([]byte(`{"type":"something_else"}`)); err != nil {
		t.Fatal(err)
	} else if _, ok := got.(*BaseMessage); !ok {
		t.Fatalf("unknown type parsed as %T", got)
	}
	raw, _ := json.Marshal(SharedItems{BaseMessage: BaseMessage{Type: TypeSharedItems}, Items: []json.RawMessage{}})
	if string(raw) == "" || !json.Valid(raw) {
		t.Fatal("encode")
	}
}
