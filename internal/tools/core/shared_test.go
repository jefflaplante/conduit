package core

import (
	"context"
	"testing"

	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Without a household (or without the turn's switch) both tools refuse
// before reaching any service; writes are classified shared.write and
// relay.send.
func TestHouseholdToolsRefuseAndClassify(t *testing.T) {
	shared := NewSharedTool(&types.ToolServices{})
	relay := NewRelayTool(&types.ToolServices{})
	ana, _ := principal.Member("m_ana")
	for _, ctx := range []context.Context{
		context.Background(),
		principal.With(context.Background(), principal.Owner),
		principal.WithSharing(principal.With(context.Background(), ana), true),
	} {
		if res, _ := shared.Execute(ctx, map[string]interface{}{"action": "list"}); res.Success {
			t.Fatal("Shared ran without a household")
		}
		if res, _ := relay.Execute(ctx, map[string]interface{}{"action": "inbox"}); res.Success {
			t.Fatal("Relay ran without a household")
		}
	}
	for action, want := range map[string]string{"create": "shared.write", "delete": "shared.write", "check_item": "shared.write", "list": "", "search": ""} {
		acts := shared.ClassifyActions(context.Background(), map[string]interface{}{"action": action, "id": "sh_1"})
		if (want == "") != (len(acts) == 0) || (want != "" && acts[0].Class != want) {
			t.Errorf("Shared %s classified %v", action, acts)
		}
	}
	if acts := shared.ClassifyActions(context.Background(), map[string]interface{}{"action": "update", "kind": "published"}); len(acts) != 1 || acts[0].Target != "published" {
		t.Errorf("published update classified %v", acts)
	}
	if acts := relay.ClassifyActions(context.Background(), map[string]interface{}{"action": "send", "to": "owner"}); len(acts) != 1 || acts[0].Class != "relay.send" || acts[0].Target != "owner" {
		t.Errorf("relay send classified %v", acts)
	}
	if acts := relay.ClassifyActions(context.Background(), map[string]interface{}{"action": "inbox"}); len(acts) != 0 {
		t.Errorf("relay inbox classified %v", acts)
	}
	if st := shared.SelfTest(context.Background(), nil); st.Status != types.SelfTestStatusDegraded {
		t.Errorf("SelfTest without a household: %s", st.Status)
	}
}
