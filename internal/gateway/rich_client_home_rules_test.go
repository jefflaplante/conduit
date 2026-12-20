package gateway

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Rules and a tile's overrides survive a save and a load; a rule row that
// can no longer be used is left out with a warning.
func TestHomeStoreKeepsRulesAndOverrides(t *testing.T) {
	db := openHomeDB(t)
	var warned []string
	store := homeStore{db: func() *sql.DB { return db }, warn: func(msg string, _ ...any) { warned = append(warned, msg) }}
	two := 2
	rules := []surface.HomeRule{
		{ID: "wide", Match: []surface.RuleMatcher{{Plugin: "alpha"}}, Set: &surface.RuleSet{Span: &two}},
		{ID: "cols", Page: "main", Layout: &surface.PageLayout{Kind: surface.PageLayoutColumns, Widths: []float64{0.5, 0.5}}},
	}
	if err := store.SaveHomeRules(rules); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO home_rules (id, pos, match, "set") VALUES ('broken', 9, '{nope', '')`); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadHomeRules()
	if err != nil || len(got) != 2 || got[0].ID != "wide" || *got[0].Set.Span != 2 || got[1].Layout.Kind != "columns" {
		t.Fatalf("rules = %+v %v", got, err)
	}
	if len(warned) != 1 {
		t.Fatalf("warnings = %q", warned)
	}

	music := "music"
	order := 30
	in := []*surface.Widget{{ID: "acme", Root: surface.Node{"type": "divider"},
		Overrides: &surface.TileOverrides{Set: surface.PlaceValues{Page: &music, Order: &order}}}}
	if err := store.SaveHome(in); err != nil {
		t.Fatal(err)
	}
	out, err := store.LoadHome()
	if err != nil || len(out) != 1 || out[0].Overrides == nil || *out[0].Overrides.Set.Page != "music" || *out[0].Overrides.Set.Order != 30 {
		t.Fatalf("tiles = %+v %v", out, err)
	}
}

// surface_reset is answered: puts when tiles moved, else a snapshot;
// refused for a connection without the layout capability or a bad frame.
func TestSurfaceResetAnswers(t *testing.T) {
	ph := newPagesHarness(t)
	if _, _, err := ph.hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "acme", Root: surface.Node{"type": "divider"},
	}}); err != nil {
		t.Fatal(err)
	}
	owner := ph.connect("owner", true)
	owner.setLayoutCapable(true)
	owner.setRichCapable(true) // the column is a rich field
	older := ph.connect("older", true)

	// A drag from a layout client with order_ids is the user's own.
	ph.gw.handleSurfacePlace(owner, &protocol.SurfacePlace{WidgetID: "acme", Page: "energy", OrderIDs: []string{"acme"}, Column: 2})
	m := drainClientMessage(t, owner)
	w, _ := m["widget"].(map[string]interface{})
	if m["op"] != "widget.put" || w["page"] != "energy" || w["order"] != float64(10) || w["column"] != float64(2) {
		t.Fatalf("drag answered %v", m)
	}
	if raw, _ := json.Marshal(w["overridden"]); string(raw) != `["page","order","column"]` {
		t.Fatalf("overridden = %s", raw)
	}
	if raw := rawFrame(t, older); strings.Contains(string(raw), "overridden") {
		t.Fatalf("an older client was sent overridden: %s", raw)
	}
	var saved string
	if err := ph.db.QueryRow(`SELECT overrides FROM surface_home_widgets WHERE id = 'acme'`).Scan(&saved); err != nil || !strings.Contains(saved, `"page":"energy"`) {
		t.Fatalf("saved overrides = %q %v", saved, err)
	}

	reset := func(c *Client, msg *protocol.SurfaceReset) map[string]interface{} {
		ph.gw.handleSurfaceReset(c, msg)
		return drainClientMessage(t, c)
	}
	for _, bad := range []*protocol.SurfaceReset{{}, {WidgetID: "acme", Page: "main"}, {Scope: "session", WidgetID: "acme"}, {WidgetID: "not valid!"}} {
		if m := reset(owner, bad); m["type"] != "error_response" || m["code"] != "invalid_request" {
			t.Fatalf("%+v answered %v", bad, m)
		}
	}
	if m := reset(older, &protocol.SurfaceReset{WidgetID: "acme"}); m["code"] != "forbidden" {
		t.Fatalf("a client without layout got %v", m)
	}
	m = reset(owner, &protocol.SurfaceReset{WidgetID: "acme"})
	w, _ = m["widget"].(map[string]interface{})
	if m["op"] != "widget.put" || w["page"] != "main" || w["overridden"] != nil {
		t.Fatalf("reset answered %v", m)
	}
	drainClientMessage(t, older)
	// Nothing left to reset: a snapshot.
	if m := reset(owner, &protocol.SurfaceReset{Page: "energy"}); m["op"] != "snapshot" {
		t.Fatalf("an empty reset answered %v", m)
	}
}
