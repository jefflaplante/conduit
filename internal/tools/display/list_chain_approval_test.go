package display

import (
	"context"
	"errors"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// fakeChainGate is a chain gate over a map: content hashes as they are
// now, and the hashes the owner approved.
type fakeChainGate struct {
	content  map[string]string // name -> current hash; absent = no file
	approved map[string]string
}

func (g *fakeChainGate) CheckTapChain(name string) surface.TapChainVerdict {
	sum, ok := g.content[name]
	if !ok {
		return surface.TapChainVerdict{Reason: "it cannot be loaded (no such chain)"}
	}
	v := surface.TapChainVerdict{SHA256: sum, Description: "Files the message",
		Steps: []string{"mark: Write content=\"filed {{ref}}\" path=\"list-tap-{{item_id}}.txt\""}}
	switch got, has := g.approved[name]; {
	case !has:
		v.Reason, v.NeedsApproval = "the owner has not approved it", true
	case got != sum:
		v.Reason, v.NeedsApproval = "its file has changed since the owner approved it", true
	}
	return v
}

func (g *fakeChainGate) ApproveTapChain(name, sum string) error {
	if g.content[name] != sum {
		return errors.New("changed")
	}
	g.approved[name] = sum
	return nil
}

func chainTile(id, chain string) map[string]interface{} {
	return map[string]interface{}{
		"action": "put", "id": id, "title": "Inbox", "slot": "home",
		"root": map[string]interface{}{"type": "list", "id": "rows",
			"actions": []interface{}{map[string]interface{}{"id": "file", "label": "File", "effect": "remove", "chain": chain}},
			"items":   []interface{}{map[string]interface{}{"id": "t1", "title": "Acme Billing", "ref": "msg-0001"}}},
	}
}

func chainTools(t *testing.T) (types.Tool, *surface.Hub, *captureApprover, *fakeChainGate) {
	t.Helper()
	widget, hub, ap := shareTools(t)
	gate := &fakeChainGate{content: map[string]string{"file-mail": strings.Repeat("a", 64)}, approved: map[string]string{}}
	hub.SetTapChains(gate)
	return widget, hub, ap, gate
}

// A home put that names an unapproved chain asks the owner, in their own
// live turn only; the prompt is the gateway's reading of the chain; the
// tile is written when they say yes, and the approval is stored.
func TestHomePutAsksToApproveChain(t *testing.T) {
	widget, hub, ap, gate := chainTools(t)
	live := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "websocket"}), principal.Owner)

	// Turns with nobody to ask: refused with the reason, no prompt.
	for name, ctx := range map[string]context.Context{
		"cron":           principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner),
		"heartbeat":      principal.With(approval.WithNonInteractive(sessionCtx(), "heartbeat"), principal.Owner),
		"wake":           types.WithWakeSource(live, "subagent_result"),
		"restart resume": principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: types.WakeSourceRestartResume}), principal.Owner),
	} {
		res, _ := widget.Execute(ctx, chainTile("inbox", "file-mail"))
		if res.Success || !strings.Contains(res.Error+res.Content, "has not approved") {
			t.Errorf("%s: %+v", name, res)
		}
	}
	if _, ok := hub.HomeWidget("inbox"); ok || ap.calls != 0 {
		t.Fatalf("a turn nobody can answer wrote the tile or prompted (%d)", ap.calls)
	}

	// A chain with no file is refused, never prompted for.
	if res, _ := widget.Execute(live, chainTile("inbox", "purge-all")); res.Success || ap.calls != 0 {
		t.Fatalf("a chain that does not load: %+v, prompts %d", res, ap.calls)
	}

	res, _ := widget.Execute(live, chainTile("inbox", "file-mail"))
	if ap.calls != 1 || ap.action.Kind != "list.chain.approve" {
		t.Fatalf("approval = %d %+v (result %+v)", ap.calls, ap.action, res)
	}
	if _, ok := hub.HomeWidget("inbox"); ok || len(gate.approved) != 0 {
		t.Fatal("written or approved before the owner answered")
	}
	if !strings.Contains(res.Content, "NOT RUN YET") {
		t.Fatalf("result = %+v", res)
	}
	prompt := ap.action.Title
	for _, f := range ap.action.Fields {
		prompt += "\n" + f.Name + ": " + f.Value
	}
	for _, want := range []string{"Let a swipe on a list row run chain file-mail", "Home tile: inbox", "1. mark: Write", "list-tap-{{item_id}}.txt",
		"Content hash of file-mail: aaaaaaaaaaaa", "with no further prompt", "conduit chain revoke"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	t.Logf("prompt:\n%s", prompt)

	if out := ap.approve(t); !strings.Contains(out, "approved chain file-mail") {
		t.Fatalf("approve: %s", out)
	}
	if _, ok := hub.HomeWidget("inbox"); !ok || gate.approved["file-mail"] == "" {
		t.Fatal("not written or not recorded after approval")
	}

	// Approved: any turn that may write the home screen puts it without a
	// prompt, a scheduled refresh included.
	cron := principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner)
	if res, _ := widget.Execute(cron, chainTile("inbox", "file-mail")); !res.Success || ap.calls != 1 {
		t.Fatalf("approved chain from cron: %+v, prompts %d", res, ap.calls)
	}

	// The file changes: cron is refused with the reason, a live turn asks
	// again.
	gate.content["file-mail"] = strings.Repeat("b", 64)
	if res, _ := widget.Execute(cron, chainTile("inbox", "file-mail")); res.Success || !strings.Contains(res.Error+res.Content, "changed since the owner approved") {
		t.Fatalf("edited chain from cron: %+v", res)
	}
	if res, _ := widget.Execute(live, chainTile("inbox2", "file-mail")); ap.calls != 2 || !strings.Contains(res.Content, "NOT RUN YET") {
		t.Fatalf("edited chain, live: %+v, prompts %d", res, ap.calls)
	}

	// It changes again while the prompt is pending: saying yes stores
	// nothing and writes nothing.
	gate.content["file-mail"] = strings.Repeat("c", 64)
	if out := ap.approve(t); !strings.Contains(out, "changed since the owner was asked") {
		t.Fatalf("approve after a change: %s", out)
	}
	if _, ok := hub.HomeWidget("inbox2"); ok || gate.approved["file-mail"] != strings.Repeat("a", 64) {
		t.Fatalf("a stale approval took effect: %v", gate.approved)
	}

	// A member is never asked and never writes the owner's home.
	member, _ := principal.Member("m_rex")
	mctx := principal.WithHome(principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member), true)
	if res, _ := widget.Execute(mctx, chainTile("mine", "file-mail")); res.Success || ap.calls != 2 {
		t.Fatalf("member: %+v, prompts %d", res, ap.calls)
	}
}

// The owner is asked only for a put their yes would save: a tile that
// fails any other check is refused first, with no prompt, and the same
// tile fixed then asks.
func TestHomePutChecksTheTileBeforeAskingToApproveChain(t *testing.T) {
	widget, hub, ap, gate := chainTools(t)
	live := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "websocket"}), principal.Owner)

	bad := chainTile("inbox", "file-mail")
	bad["root"] = map[string]interface{}{"type": "stack", "title": 7, "children": []interface{}{bad["root"]}}
	lost := chainTile("inbox", "file-mail")
	lost["page"] = "no such page"
	for name, args := range map[string]map[string]interface{}{"scene": bad, "page": lost} {
		res, _ := widget.Execute(live, args)
		if res.Success || ap.calls != 0 {
			t.Fatalf("%s: an invalid tile prompted (%d) or was saved: %+v", name, ap.calls, res)
		}
		if !strings.Contains(res.Error+res.Content, "was not asked") {
			t.Errorf("%s: the refusal does not say nobody was asked: %+v", name, res)
		}
	}
	if _, ok := hub.HomeWidget("inbox"); ok || len(gate.approved) != 0 {
		t.Fatal("the check wrote the tile or approved a chain")
	}

	// Fixed, it asks, and the yes saves it.
	if res, _ := widget.Execute(live, chainTile("inbox", "file-mail")); ap.calls != 1 {
		t.Fatalf("valid tile: prompts %d, %+v", ap.calls, res)
	}
	if _, ok := hub.HomeWidget("inbox"); ok {
		t.Fatal("the check stored the tile before the owner answered")
	}
	ap.approve(t)
	if _, ok := hub.HomeWidget("inbox"); !ok {
		t.Fatal("not saved after approval")
	}
}
