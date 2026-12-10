package core

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

type oneMemberStores struct {
	brain types.BrainService
	asked []string
}

func (s *oneMemberStores) For(p principal.Principal) types.MemberView {
	s.asked = append(s.asked, p.ID)
	return types.MemberView{Brain: s.brain}
}

// A member's Brain call goes to the member's store, never the owner's, and
// the whole-database actions are refused.
func TestBrainTool_MemberUsesOwnStore(t *testing.T) {
	owner, member := &fakeBrainService{}, &fakeBrainService{}
	stores := &oneMemberStores{brain: member}
	tool := NewBrainTool(&types.ToolServices{Brain: owner, Members: stores})
	ana, _ := principal.Member("m_ana")
	ctx := principal.With(context.Background(), ana)

	res, _ := tool.Execute(ctx, map[string]interface{}{"action": "store", "key": "k", "value": "v", "tier": "longterm"})
	if !res.Success || len(member.singleStores) != 1 || len(owner.singleStores) != 0 {
		t.Fatalf("store went to the wrong Brain: %+v owner=%d member=%d", res, len(owner.singleStores), len(member.singleStores))
	}
	for _, a := range []string{"consolidate", "rem_cycle", "bogus"} {
		if res, _ := tool.Execute(ctx, map[string]interface{}{"action": a}); res.Success || !strings.Contains(res.Error, "not available") {
			t.Fatalf("%s for a member: %+v", a, res)
		}
	}
	// No member stores: refused, never the owner's Brain.
	bare := NewBrainTool(&types.ToolServices{Brain: owner})
	if res, _ := bare.Execute(ctx, map[string]interface{}{"action": "store", "key": "k", "value": "v"}); res.Success || len(owner.singleStores) != 0 {
		t.Fatalf("member without stores reached the owner's Brain: %+v", res)
	}
	// The owner path is unchanged and never asks the member stores.
	asked := len(stores.asked)
	if res, _ := tool.Execute(principal.With(context.Background(), principal.Owner), map[string]interface{}{"action": "store", "key": "k", "value": "v"}); !res.Success || len(owner.singleStores) != 1 {
		t.Fatalf("owner store: %+v", res)
	}
	if len(stores.asked) != asked {
		t.Fatal("owner call consulted the member stores")
	}
	params := tool.MemberParameters()["properties"].(map[string]interface{})
	for _, k := range []string{"phases", "dry_run", "force_groom", "auto_promote"} {
		if _, ok := params[k]; ok {
			t.Errorf("member parameters keep %s", k)
		}
	}
}

// Notes is member-only: the owner and the system are refused before any
// store is touched.
func TestNotesTool_OwnerRefused(t *testing.T) {
	stores := &oneMemberStores{}
	tool := NewNotesTool(&types.ToolServices{Members: stores})
	for _, ctx := range []context.Context{principal.With(context.Background(), principal.Owner), context.Background()} {
		if res, _ := tool.Execute(ctx, map[string]interface{}{"action": "list"}); res.Success {
			t.Fatal("owner/system used Notes")
		}
	}
	if len(stores.asked) != 0 {
		t.Fatalf("stores asked for %v", stores.asked)
	}
	ana, _ := principal.Member("m_ana")
	if res, _ := tool.Execute(principal.With(context.Background(), ana), map[string]interface{}{"action": "list"}); res.Success {
		t.Fatal("a member with no notes store succeeded")
	}
}

// Review L6: without member stores the Notes self-test is degraded (the
// tool refuses every call), with them ok.
func TestNotesTool_SelfTest(t *testing.T) {
	if r := NewNotesTool(&types.ToolServices{}).SelfTest(context.Background(), nil); r.Status != types.SelfTestStatusDegraded {
		t.Fatalf("no stores: %+v", r)
	}
	if r := NewNotesTool(&types.ToolServices{Members: &oneMemberStores{}}).SelfTest(context.Background(), nil); r.Status != types.SelfTestStatusOK {
		t.Fatalf("with stores: %+v", r)
	}
}
