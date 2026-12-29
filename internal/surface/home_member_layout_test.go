package surface

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func shownTile(t *testing.T, h *Hub, pid, id string) *Widget {
	t.Helper()
	op, err := h.MemberHomeListing(pid)
	if err != nil {
		t.Fatal(err)
	}
	return findTile(op.Widgets, id)
}

func memberRule(t *testing.T, h *Hub, pid, rule string) {
	t.Helper()
	if _, _, _, err := h.SetMemberHomeRule(pid, json.RawMessage(rule), 0); err != nil {
		t.Fatal(err)
	}
}

// Rules, layouts and sizes are laid over what one member sees, shared tiles
// included; nobody else's home moves, and without the rule all is as before.
func TestMemberRulesLayoutsAndSizes(t *testing.T) {
	hub, _, _, _ := memberHub(t)
	layouts := memLayouts{}
	hub.SetMemberLayoutPersister(layouts)
	ok := must[*Result](t)
	ok(hub.ApplyHome(homePut("trash", nil)))
	if _, err := hub.ShareHome("trash", true); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []string{"m_ana", "m_bo"} {
		ok(hub.ApplyMemberHome(pid, memberTile("a", "", 10)))
		ok(hub.ApplyMemberHome(pid, memberTile("b", "", 20)))
		if _, _, err := hub.SetMemberHomePage(pid, "", "Garden", 0); err != nil {
			t.Fatal(err)
		}
	}
	owner, bo := ownerJSON(t, hub), where(t, hub, "m_bo")
	before := where(t, hub, "m_ana")

	memberRule(t, hub, "m_ana", `{"id":"chores","match":[{"id":"shared.*"},{"id":"a"}],"set":{"page":"Garden","max_height":120}}`)
	if got := where(t, hub, "m_ana"); got != "Home:b Garden:a,shared.trash" {
		t.Fatal(got)
	}
	if w := shownTile(t, hub, "m_ana", "shared.trash"); w.MaxHeight != 120 {
		t.Fatalf("%+v", w)
	}
	ex, err := hub.ExplainMemberTile("m_ana", "shared.trash")
	if raw, _ := json.Marshal(ex); err != nil || !strings.Contains(string(raw), "rule chores") {
		t.Fatalf("%s %v", raw, err)
	}
	// A put that names another page is told what holds the tile.
	if res := ok(hub.ApplyMemberHome("m_ana", memberTile("a", "1", 10))); len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "chores") {
		t.Fatal(res.Warnings)
	}
	// Their own drag outranks the rule until a reset.
	ok(hub.PlaceMemberHome("m_ana", Placement{ID: "a", Page: "main", ByUser: true}, nil))
	if got := where(t, hub, "m_ana"); got != "Home:b,a Garden:shared.trash" {
		t.Fatal(got)
	}
	if _, err := hub.ResetMemberHome("m_ana", "a", ""); err != nil {
		t.Fatal(err)
	}
	if got := where(t, hub, "m_ana"); got != "Home:b Garden:a,shared.trash" {
		t.Fatal(got)
	}

	page, _, err := hub.SetMemberPageLayout("m_ana", "Garden", &PageLayout{Kind: PageLayoutColumns, Widths: []float64{0.5, 0.5}})
	if err != nil || page.Layout == nil {
		t.Fatal(page, err)
	}
	ok(hub.PlaceMemberHome("m_ana", Placement{ID: "a", Page: page.ID, ByUser: true, Column: 2}, []string{"shared.trash", "a"}))
	if w := shownTile(t, hub, "m_ana", "a"); w.Column != 2 || strings.Join(w.Overridden, ",") != "order,column" {
		t.Fatalf("%+v", w)
	}

	// All of it survives a restart; a broken rule or layout is dropped.
	again := NewHub(NewStore(DefaultLimits(), 0))
	again.SetMemberLayoutPersister(layouts)
	if rules, _ := again.MemberHomeRules("m_ana"); len(rules) != 1 {
		t.Fatal(rules)
	}
	if pages, _ := again.MemberHomePages("m_ana"); !SamePageLayout(pages[1].Layout, page.Layout) {
		t.Fatal(pages)
	}
	layouts["m_cy"] = []byte(`{"pages":[{"id":"main","name":"Home"}],"layouts":{"main":{"kind":"spiral"},"gone":{"kind":"master"}},"rules":[{"id":"x"}]}`)
	if rules, err := again.MemberHomeRules("m_cy"); err != nil || len(rules) != 0 {
		t.Fatal(rules, err)
	}
	if pages, _ := again.MemberHomePages("m_cy"); len(pages) != 1 || pages[0].Layout != nil {
		t.Fatal(pages)
	}

	// Without the rule and by-hand places everything is where it was.
	ok(hub.RemoveMemberHomeRule("m_ana", "chores"))
	for _, id := range []string{"a", "shared.trash"} {
		if _, err := hub.ResetMemberHome("m_ana", id, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := where(t, hub, "m_ana"); got != before {
		t.Fatal(got, "was", before)
	}
	if where(t, hub, "m_bo") != bo || ownerJSON(t, hub) != owner {
		t.Fatal("someone else's home changed")
	}
	if rules, _ := hub.HomeRules(); len(rules) != 0 {
		t.Fatal("the owner has the member's rule")
	}
}

func refreshing(id, every string) *Op {
	op := memberTile(id, "", 0)
	op.Widget.Refresh = &Refresh{Every: every, Instructions: "count"}
	return op
}

// A refresh stays with the tile, is asked for at the gate, never reaches a
// device, and a closed tile comes back with its next change.
func TestMemberTileRefreshSchedule(t *testing.T) {
	hub, _, _, _ := memberHub(t)
	ok := must[*Result](t)
	deny := errors.New("no")
	hub.SetMemberHomeExtras(func(pid string) error {
		if pid == "m_guest" {
			return deny
		}
		return nil
	}, func(_, _ string, others int) error {
		if others >= 2 {
			return deny
		}
		return nil
	})
	ok(hub.ApplyMemberHome("m_ana", refreshing("a", "1h")))
	ok(hub.ApplyMemberHome("m_ana", refreshing("b", "1h")))
	if _, err := hub.ApplyMemberHome("m_ana", refreshing("c", "1h")); !errors.Is(err, deny) {
		t.Fatal("over the cap:", err)
	}
	ok(hub.ApplyMemberHome("m_ana", refreshing("a", "1h"))) // the same again
	ok(hub.ApplyMemberHome("m_ana", memberTile("a", "", 0)))
	if n := len(hub.MemberRefreshes("m_ana")); n != 2 {
		t.Fatal(n)
	}
	if len(hub.MemberRefreshes("m_bo")) != 0 {
		t.Fatal("bo has ana's")
	}
	if w := shownTile(t, hub, "m_ana", "a"); w.Refresh != nil {
		t.Fatal("the schedule is in what devices are sent")
	}
	ok(hub.DismissMemberHome("m_ana", "a"))
	if shownTile(t, hub, "m_ana", "a") != nil || len(hub.MemberRefreshes("m_ana")) != 2 {
		t.Fatal("a closed tile must keep its schedule, out of sight")
	}
	ok(hub.ApplyMemberHome("m_ana", memberTile("a", "", 0)))
	if shownTile(t, hub, "m_ana", "a") == nil {
		t.Fatal("the refresh did not bring it back")
	}
	ok(hub.ApplyMemberHome("m_ana", refreshing("a", "off")))
	if n := len(hub.MemberRefreshes("m_ana")); n != 1 {
		t.Fatal(n)
	}

	// A guest has tiles and none of this.
	ok(hub.ApplyMemberHome("m_guest", memberTile("a", "", 0)))
	h120 := 120
	sized := memberTile("a", "", 0)
	sized.Size = &SizeInput{MaxHeight: &h120}
	_, e1 := hub.ApplyMemberHome("m_guest", refreshing("a", "1h"))
	_, e2 := hub.ApplyMemberHome("m_guest", sized)
	_, _, e3 := hub.SetMemberPageLayout("m_guest", "1", &PageLayout{Kind: PageLayoutMaster})
	_, _, _, e4 := hub.SetMemberHomeRule("m_guest", json.RawMessage(`{"id":"x","match":[{"id":"*"}],"set":{"span":2}}`), 0)
	for i, err := range []error{e1, e2, e3, e4} {
		if !errors.Is(err, deny) {
			t.Errorf("guest %d: %v", i, err)
		}
	}
}
