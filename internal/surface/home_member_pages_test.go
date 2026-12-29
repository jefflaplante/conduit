package surface

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"conduit/internal/principal"
)

type memLayouts map[string][]byte

func (m memLayouts) LoadMemberLayout(pid string) (*MemberLayout, error) {
	raw, ok := m[pid]
	if !ok {
		return nil, nil
	}
	var l MemberLayout
	return &l, json.Unmarshal(raw, &l)
}

func (m memLayouts) SaveMemberLayout(pid string, l *MemberLayout) error {
	raw, err := json.Marshal(l)
	m[pid] = raw
	return err
}

// where is member pid's home as "page:tile,tile page:tile".
func where(t *testing.T, h *Hub, pid string) string {
	t.Helper()
	op, err := h.MemberHomeListing(pid)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range op.Pages {
		var on []*Widget
		for _, w := range op.Widgets {
			if w.Page == p.ID {
				on = append(on, w)
			}
		}
		sortByHomeOrder(on)
		var ids []string
		for _, w := range on {
			ids = append(ids, w.ID)
		}
		out = append(out, p.Name+":"+strings.Join(ids, ","))
	}
	return strings.Join(out, " ")
}

func memberTile(id, page string, order int) *Op {
	op := homePut(id, nil)
	op.Widget.Page, op.Widget.Order = page, order
	op.Widget.Root = Node{"type": "metric", "id": "now", "label": "Now", "value": "1"}
	return op
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// A member arranges their own, the shared and nobody else's tiles on pages
// of their own; the owner's home and other members' stay as they were.
func TestMemberPagesAndPlaces(t *testing.T) {
	hub, _, _, sent := memberHub(t)
	layouts := memLayouts{}
	hub.SetMemberLayoutPersister(layouts)
	ok := must[*Result](t)
	ok(hub.ApplyHome(homePut("trash", nil)))
	if _, err := hub.ShareHome("trash", true); err != nil {
		t.Fatal(err)
	}
	owner := ownerJSON(t, hub)
	ok(hub.ApplyMemberHome("m_ana", memberTile("a", "", 10)))
	ok(hub.ApplyMemberHome("m_bo", memberTile("a", "", 10)))
	if _, _, err := hub.SetMemberHomePage("m_ana", "", "Garden", 0); err != nil {
		t.Fatal(err)
	}
	ok(hub.ApplyMemberHome("m_ana", memberTile("b", "Garden", 10)))
	if got := where(t, hub, "m_ana"); got != "Home:a,shared.trash Garden:b" {
		t.Fatal(got)
	}
	// The user drags the shared tile in front of b.
	n := sent["m_ana"]
	ok(hub.PlaceMemberHome("m_ana", Placement{ID: "shared.trash", Page: "garden", ByUser: true}, []string{"shared.trash", "b", "not-there"}))
	if got := where(t, hub, "m_ana"); got != "Home:a Garden:shared.trash,b" || sent["m_ana"] != n+1 {
		t.Fatal(got, sent)
	}
	// A tile dragged to a page stays when a later put names another; place
	// moves it.
	ok(hub.PlaceMemberHome("m_ana", Placement{ID: "b", Page: "main", ByUser: true}, nil))
	ok(hub.PlaceMemberHome("m_ana", Placement{ID: "b", Page: "garden", ByUser: true}, []string{"shared.trash", "b"}))
	res := ok(hub.ApplyMemberHome("m_ana", memberTile("b", "1", 1)))
	if got := where(t, hub, "m_ana"); got != "Home:a Garden:shared.trash,b" || len(res.Warnings) != 1 {
		t.Fatal(got, res.Warnings)
	}
	// It survives a restart.
	again := NewHub(NewStore(DefaultLimits(), 0))
	again.SetMemberLayoutPersister(layouts)
	if pages, err := again.MemberHomePages("m_ana"); err != nil || len(pages) != 2 {
		t.Fatal(pages, err)
	}
	// Removing the page brings its tiles to the end of the first one.
	if _, moved, _, err := hub.RemoveMemberHomePage("m_ana", "Garden"); err != nil || moved != 2 {
		t.Fatal(moved, err)
	}
	if got := where(t, hub, "m_ana"); got != "Home:a,shared.trash,b" {
		t.Fatal(got)
	}
	// Making a page the first one leaves the tiles where they are.
	if _, _, err := hub.SetMemberHomePage("m_ana", "", "First", 1); err != nil {
		t.Fatal(err)
	}
	if got := where(t, hub, "m_ana"); got != "First: Home:a,shared.trash,b" {
		t.Fatal(got)
	}
	for name, err := range map[string]error{
		"other's tile": func() error {
			_, err := hub.PlaceMemberHome("m_ana", Placement{ID: "trash", Page: "1"}, nil)
			return err
		}(),
		"unknown page": func() error {
			_, err := hub.PlaceMemberHome("m_ana", Placement{ID: "a", Page: "nope"}, nil)
			return err
		}(),
		"not a member": func() error { _, _, err := hub.SetMemberHomePage("owner", "", "X", 0); return err }(),
	} {
		if err == nil {
			t.Error(name, "was accepted")
		}
	}
	if got := where(t, hub, "m_bo"); got != "Home:a,shared.trash" {
		t.Fatal("bo:", got)
	}
	if ownerJSON(t, hub) != owner {
		t.Fatal("the owner's home changed")
	}
	hub.SetMemberHomeGate(func(string) error { return fmt.Errorf("home is off") })
	if _, err := hub.PlaceMemberHome("m_ana", Placement{ID: "a", Page: "1"}, nil); err == nil {
		t.Fatal("placed with home off")
	}
	views, _ := hub.MemberViews("m_ana")
	if _, _, err := views.SaveTileView("a", ViewInput{Name: "a"}); err == nil {
		t.Fatal("saved a view with home off")
	}
}

// The same name in three people's views is three views.
func TestMemberViewsAreTheirOwn(t *testing.T) {
	hub, _, _, _ := memberHub(t)
	ctx := context.Background()
	told := map[string]int{}
	hub.SetMemberViews(nil, func(pid string, list []ViewSummary) { told[pid] = len(list) }, nil)
	ok := must[*Result](t)
	set := func(key, value string) {
		ok(hub.Apply(key, &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: Node{"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "metric", "id": "now", "label": "Now", "value": value}}}}}))
	}
	set("own", "CANARY-OWNER")
	set("ana", "ana")
	if _, _, err := hub.SaveCanvasView("own", ViewInput{Name: "day"}); err != nil {
		t.Fatal(err)
	}
	ana, _ := hub.MemberViews("m_ana")
	bo, _ := hub.MemberViews("m_bo")
	if _, _, err := ana.ShowCanvasView(ctx, "ana", "day", nil); err == nil {
		t.Fatal("a member showed the owner's view")
	}
	if _, _, err := ana.SaveCanvasView("ana", ViewInput{Name: "day"}); err != nil {
		t.Fatal(err)
	}
	if list, _ := bo.Views(); len(list) != 0 {
		t.Fatal("bo sees", list)
	}
	if _, err := bo.ForgetView("day"); err == nil {
		t.Fatal("bo forgot ana's view")
	}
	if told["m_ana"] != 1 || told["m_bo"] != 0 {
		t.Fatal(told)
	}
	if _, _, err := ana.ShowCanvasView(ctx, "ana", "day", map[string]interface{}{"now": map[string]interface{}{"value": "2"}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(hub.Store().Snapshot("ana"))
	if !strings.Contains(string(raw), `"value":"2"`) || strings.Contains(string(raw), "CANARY") {
		t.Fatal(string(raw))
	}
	if v, _ := hub.SavedView("day"); !strings.Contains(string(must[[]byte](t)(json.Marshal(v))), "CANARY-OWNER") {
		t.Fatal("the owner's view changed")
	}
}

// Data cannot bring in a node type the owner's clients declared, nor a
// stored picture that is not the member's.
func TestMemberViewDataIsChecked(t *testing.T) {
	hub, _, _, _ := memberHub(t)
	hub.SetImageImporter(ownedImages{})
	ana := must[principal.Principal](t)(principal.Member("m_ana"))
	ctx := principal.With(context.Background(), ana)
	op := homePut("pic", nil)
	op.Widget.Root = Node{"type": "stack", "id": "box", "children": []interface{}{map[string]interface{}{"type": "text", "value": "x"}}}
	op.Widget.Fields = []Field{{ID: "box"}}
	must[*Result](t)(hub.ApplyMemberHome("m_ana", op))
	views, _ := hub.MemberViews("m_ana")
	if _, _, err := views.SaveTileView("pic", ViewInput{Name: "pic"}); err != nil {
		t.Fatal(err)
	}
	for name, child := range map[string]map[string]interface{}{
		"client node": {"type": "owner-dial", "value": "1"},
		"picture":     {"type": "image", "media": strings.Repeat("a", 64), "alt": "x"},
	} {
		data := map[string]interface{}{"box": map[string]interface{}{"children": []interface{}{child}}}
		if _, _, err := hub.PatchMemberData(ctx, "m_ana", "pic", data); err == nil {
			t.Error(name, "accepted by a patch")
		}
		if _, _, _, err := views.ShowTileView(ctx, "pic", TileTarget{}, data); err == nil {
			t.Error(name, "accepted by a show")
		}
	}
}

// ownedImages has every stored image, none of them a member's.
type ownedImages struct{}

func (ownedImages) ImportPath(context.Context, string) (*ImageRef, error) {
	return nil, fmt.Errorf("no")
}
func (ownedImages) ImportURL(context.Context, string) (*ImageRef, error) {
	return nil, fmt.Errorf("no")
}
func (ownedImages) Lookup(id string) (*ImageRef, bool) {
	return &ImageRef{ID: id, MediaType: "image/png"}, true
}
func (ownedImages) LookupFor(context.Context, string) (*ImageRef, bool) { return nil, false }

// A page view replaces the member's own tiles of its page and leaves the
// shared one there alone.
func TestMemberPageView(t *testing.T) {
	hub, _, _, _ := memberHub(t)
	ctx := context.Background()
	ok := must[*Result](t)
	ok(hub.ApplyHome(homePut("trash", nil)))
	if _, err := hub.ShareHome("trash", true); err != nil {
		t.Fatal(err)
	}
	ok(hub.ApplyMemberHome("m_ana", memberTile("a", "", 10)))
	ok(hub.ApplyMemberHome("m_ana", memberTile("b", "", 20)))
	ana, _ := hub.MemberViews("m_ana")
	if _, _, err := ana.SavePageView("1", ViewInput{Name: "home"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ana.SaveTileView("shared.trash", ViewInput{Name: "trash"}); err == nil {
		t.Fatal("saved a shared tile")
	}
	ok(hub.ApplyMemberHome("m_ana", &Op{Op: OpWidgetRemove, WidgetID: "a"}))
	ok(hub.ApplyMemberHome("m_ana", memberTile("c", "", 5)))
	if _, page, _, err := ana.ShowPageView(ctx, "home", "", nil); err != nil || page.Name != "Home" {
		t.Fatal(page, err)
	}
	if got := where(t, hub, "m_ana"); got != "Home:a,b,shared.trash" {
		t.Fatal(got)
	}
}
