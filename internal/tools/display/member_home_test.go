package display

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// captureApprover records the approval asked for and lets a test approve
// it as the owner would.
type captureApprover struct {
	action approval.Action
	exec   approval.ExecuteFunc
	calls  int
}

func (c *captureApprover) Request(_ context.Context, a approval.Action, e approval.ExecuteFunc) (*approval.Ticket, error) {
	c.calls++
	c.action, c.exec = a, e
	return &approval.Ticket{ID: "apr_share", Code: "ABC234", Fingerprint: a.Fingerprint, ExpiresAt: time.Now().Add(time.Minute)}, nil
}

func (c *captureApprover) approve(t *testing.T) string {
	t.Helper()
	if c.exec == nil {
		t.Fatal("no approval was requested")
	}
	out, err := c.exec(context.Background(), approval.Ticket{Fingerprint: c.action.Fingerprint})
	if err != nil {
		// A refused run (the tile changed) reaches the approver as an
		// error.
		return out + " ERROR: " + err.Error()
	}
	return out
}

func shareTools(t *testing.T) (types.Tool, *surface.Hub, *captureApprover) {
	t.Helper()
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	ap := &captureApprover{}
	return NewWidgetTool(&types.ToolServices{Surface: hub, Approvals: ap}), hub, ap
}

// ownerLive is the owner's live turn in a household with members (the
// owner's sharing switch on).
func ownerLive() context.Context {
	live := approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "websocket"})
	return principal.WithSharing(principal.With(live, principal.Owner), true)
}

func putTile(t *testing.T, widget types.Tool, id string) {
	t.Helper()
	put := map[string]interface{}{
		"action": "put", "id": id, "title": "Tile " + id, "slot": "home", "refresh_every": "1h", "refresh_instructions": "update",
		"root": map[string]interface{}{"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "entity", "entity": "light.hall"},
		}},
	}
	if res, _ := widget.Execute(ownerLive(), put); !res.Success {
		t.Fatalf("put: %+v", res)
	}
}

// Phase 4 review M2: sharing a tile goes through the owner's approval,
// only from a live owner turn; the prompt names the tile, its devices, its
// schedule and who sees it; nothing is shared until approved; the
// approval is bound to that tile as it was.
func TestWidgetShareNeedsApproval(t *testing.T) {
	widget, hub, ap := shareTools(t)
	putTile(t, widget, "house")
	putTile(t, widget, "garden")
	share := map[string]interface{}{"action": "share", "id": "house", "shared": true}
	member, _ := principal.Member("m_rex")
	wake := types.WithWakeSource(ownerLive(), "subagent_result")
	resume := principal.WithSharing(principal.With(approval.WithInteractiveOrigin(sessionCtx(),
		approval.Origin{Source: types.WakeSourceRestartResume}), principal.Owner), true)
	for name, ctx := range map[string]context.Context{
		"cron (tile refresh) as owner": principal.WithSharing(principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner), true),
		"heartbeat as owner":           principal.WithSharing(principal.With(approval.WithNonInteractive(sessionCtx(), "heartbeat"), principal.Owner), true),
		"wake":                         wake,
		"restart resume":               resume,
		"live member":                  principal.WithHome(principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member), true),
		"owner without members":        principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), principal.Owner),
	} {
		if res, _ := widget.Execute(ctx, share); res.Success {
			t.Errorf("%s: share accepted: %+v", name, res)
		}
	}
	if ap.calls != 0 || len(hub.SharedHomeTiles()) != 0 {
		t.Fatalf("a refused share asked for approval (%d) or took effect", ap.calls)
	}

	res, _ := widget.Execute(ownerLive(), share)
	if len(hub.SharedHomeTiles()) != 0 {
		t.Fatal("shared before approval")
	}
	if ap.calls != 1 || ap.action.Kind != "home.share" {
		t.Fatalf("approval = %d %+v", ap.calls, ap.action)
	}
	prompt := ap.action.Title
	for _, f := range ap.action.Fields {
		prompt += " | " + f.Name + ": " + f.Value
	}
	for _, want := range []string{"house", "Tile house", "light.hall", "every 1h", "visible to members", "every household member whose home is on"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q: %s", want, prompt)
		}
	}
	if !strings.Contains(res.Content, "refresh schedule") || !strings.Contains(res.Content, "light.hall") {
		t.Fatalf("result warnings: %+v", res)
	}
	// Approving it shares that tile and no other.
	ap.approve(t)
	if ids := hub.SharedHomeTiles(); strings.Join(ids, ",") != "house" {
		t.Fatalf("shared = %v", ids)
	}

	// A tile changed after the request is not shared on approval.
	if res, _ := widget.Execute(ownerLive(), map[string]interface{}{"action": "share", "id": "garden", "shared": true}); res.Success && len(hub.SharedHomeTiles()) != 1 {
		t.Fatalf("garden shared early: %+v", res)
	}
	putTile(t, widget, "garden") // unchanged scene, same state: still shareable
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "garden", Title: "Changed",
		Root: surface.Node{"type": "divider"}}}); err != nil {
		t.Fatal(err)
	}
	if out := ap.approve(t); strings.Contains(out, "now shared") || !strings.Contains(out, "changed since it was approved") {
		t.Fatalf("a changed tile was shared: %s", out)
	}
	if strings.Join(hub.SharedHomeTiles(), ",") != "house" {
		t.Fatalf("shared = %v", hub.SharedHomeTiles())
	}

	// Unsharing needs a live owner turn but no approval.
	calls := ap.calls
	if res, _ := widget.Execute(principal.WithSharing(principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner), true),
		map[string]interface{}{"action": "share", "id": "house", "shared": false}); res.Success {
		t.Fatal("cron unshared")
	}
	if res, _ := widget.Execute(ownerLive(), map[string]interface{}{"action": "share", "id": "house", "shared": false}); !res.Success || ap.calls != calls {
		t.Fatalf("unshare: %+v (approvals %d)", res, ap.calls)
	}
	if len(hub.SharedHomeTiles()) != 0 {
		t.Fatal("still shared")
	}
	// The owner's listing marks a shared tile.
	ap.exec = nil
	widget.Execute(ownerLive(), share)
	ap.approve(t)
	res, _ = widget.Execute(ownerLive(), map[string]interface{}{"action": "list"})
	if !strings.Contains(res.Content, `"shared_with_members":true`) {
		t.Fatalf("owner list does not mark the shared tile: %s", res.Content)
	}
}

// Phase 4 review Low(5): without members the owner's Widget description
// and parameters are those of phase 3; the household variant adds share.
func TestWidgetHouseholdVariant(t *testing.T) {
	widget, _, _ := shareTools(t)
	w := widget.(*WidgetTool)
	if strings.Contains(w.Description(), "share") {
		t.Fatal("base description mentions share")
	}
	raw, _ := json.Marshal(w.Parameters())
	if strings.Contains(string(raw), `"share"`) || strings.Contains(string(raw), `"shared"`) {
		t.Fatalf("base parameters carry share: %s", raw)
	}
	if !strings.HasPrefix(w.HouseholdDescription(), w.Description()) || !strings.Contains(w.HouseholdDescription(), "`share`") {
		t.Fatal("household description")
	}
	hraw, _ := json.Marshal(w.HouseholdParameters())
	if !strings.Contains(string(hraw), `"share"`) || !strings.Contains(string(hraw), `"shared"`) {
		t.Fatalf("household parameters: %s", hraw)
	}
	// The base parameters are not changed by building the variant.
	raw2, _ := json.Marshal(w.Parameters())
	if string(raw) != string(raw2) {
		t.Fatal("household variant changed the base parameters")
	}
	checkGolden(t, "widget_owner_golden.json", string(goldenJSON(t, w.Description(), w.Parameters())))
	checkGolden(t, "widget_household_golden.json", string(goldenJSON(t, w.HouseholdDescription(), w.HouseholdParameters())))
}

func TestMemberWidgetHome(t *testing.T) {
	_, widget, hub := newTools(t)
	member, _ := principal.Member("m_rex")
	live := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member)
	put := map[string]interface{}{"action": "put", "id": "todo", "slot": "home", "root": map[string]interface{}{"type": "divider"}}
	if res, _ := widget.Execute(live, put); res.Success {
		t.Fatal("home write with home off")
	}
	on := principal.WithHome(live, true)
	if res, _ := widget.Execute(on, put); !res.Success {
		t.Fatalf("member home put: %+v", res)
	}
	if _, ok := hub.MemberHomeWidget("m_rex", "todo"); !ok {
		t.Fatal("tile not on the member's home")
	}
	if _, ok := hub.HomeWidget("todo"); ok {
		t.Fatal("member tile on the owner's home")
	}
	for _, bad := range []map[string]interface{}{
		{"action": "put", "id": "r", "slot": "home", "refresh_every": "5m", "refresh_instructions": "x", "root": map[string]interface{}{"type": "divider"}},
		{"action": "put", "id": "p", "slot": "home", "page": "2", "root": map[string]interface{}{"type": "divider"}},
		{"action": "put", "id": "shared.x", "slot": "home", "root": map[string]interface{}{"type": "divider"}},
		{"action": "patch", "id": "todo", "slot": "home", "data": map[string]interface{}{"a": 1}},
	} {
		if res, _ := widget.Execute(on, bad); res.Success {
			t.Errorf("accepted %v", bad)
		}
	}
	res, _ := widget.Execute(on, map[string]interface{}{"action": "list"})
	if !strings.Contains(res.Content, `"home":[`) || !strings.Contains(res.Content, "todo") {
		t.Fatalf("member list = %s", res.Content)
	}
	if res, _ := widget.Execute(on, map[string]interface{}{"action": "remove", "id": "todo"}); !res.Success {
		t.Fatalf("remove own tile (no slot): %+v", res)
	}
	if _, ok := hub.MemberHomeWidget("m_rex", "todo"); ok {
		t.Fatal("remove did not reach the member's home")
	}
	if desc := widget.(interface{ MemberHomeDescription() string }).MemberHomeDescription(); !strings.Contains(desc, "own home screen") || strings.Contains(desc, "owner's devices") {
		t.Fatalf("member home description = %q", desc)
	}
}

var updateWidgetGolden = flag.Bool("update-widget-golden", false, "rewrite testdata/widget_*_golden.json")

func goldenJSON(t *testing.T, desc string, params map[string]interface{}) []byte {
	t.Helper()
	raw, err := json.MarshalIndent(map[string]interface{}{"description": desc, "parameters": params}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(raw, '\n')
}

// checkGolden compares got with testdata/name (rewritten with
// -update-widget-golden).
func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *updateWidgetGolden {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Fatalf("%s differs:\n%s\nwant\n%s", name, got, want)
	}
}
