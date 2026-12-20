package surface

import (
	"encoding/json"
	"strings"
	"testing"
)

// memRulesPersister keeps rules, pages and tiles like the gateway DB.
type memRulesPersister struct {
	memPagesPersister
	rules     []HomeRule
	ruleSaves int
}

func (m *memRulesPersister) LoadHomeRules() ([]HomeRule, error) { return m.rules, nil }
func (m *memRulesPersister) SaveHomeRules(rules []HomeRule) error {
	m.ruleSaves++
	m.rules = append([]HomeRule(nil), rules...)
	return nil
}

func newRulesHub(t *testing.T) (*Hub, *memRulesPersister, *recorder) {
	t.Helper()
	p := &memRulesPersister{}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	rec := &recorder{}
	hub.SetHomeDeliverer(rec.deliver)
	for _, name := range []string{"Music", "Energy"} {
		if _, _, err := hub.SetHomePage("", name, 0); err != nil {
			t.Fatal(err)
		}
	}
	return hub, p, rec
}

func setRule(t *testing.T, hub *Hub, raw string) *Result {
	t.Helper()
	_, _, res, err := hub.SetHomeRule(json.RawMessage(raw), 0)
	if err != nil {
		t.Fatalf("rule %s: %v", raw, err)
	}
	return res
}

func tile(t *testing.T, hub *Hub, id string) *Widget {
	t.Helper()
	w, ok := hub.HomeWidget(id)
	if !ok {
		t.Fatalf("no tile %s", id)
	}
	return w
}

func TestHomeRuleValidation(t *testing.T) {
	pages := []Page{{ID: "main", Name: "Home"}, {ID: "music", Name: "Music"}}
	bad := map[string]string{
		`{"id":"r","match":[{"id":"x"}],"set":{"span":2},"extra":1}`:          "unknown field",
		`{"id":"r","match":[{"id":"[x"}],"set":{"span":2}}`:                   "glob",
		`{"id":"r","match":[{"id":"x"}],"set":{"page":"nowhere"}}`:            "page",
		`{"id":"r","match":[{"id":"x"}],"set":{"span":5}}`:                    "span",
		`{"id":"r","match":[{"id":"x"}],"set":{"column":0}}`:                  "column",
		`{"id":"r","match":[{"id":"x"}],"set":{"order":2000}}`:                "order",
		`{"id":"r","match":[{"id":"x"}],"set":{"width":"wide"}}`:              "width",
		`{"id":"r","match":[{"id":"x"}],"set":{"max_width":100}}`:             "max_width",
		`{"id":"r","match":[{"id":"x"}],"set":{"max_height":5000}}`:           "max_height",
		`{"id":"r","match":[{"id":"x"}],"set":{"compact":"tiny"}}`:            "compact",
		`{"id":"r","match":[{"id":"x"}],"set":{}}`:                            "set",
		`{"id":"r","match":[],"set":{"span":2}}`:                              "match",
		`{"id":"r","page":"music","layout":{"kind":"spiral"}}`:                "kind",
		`{"id":"r","page":"music","layout":{"kind":"grid"},"set":{"span":1}}`: "either",
		`{"id":"bad id","match":[{"id":"x"}],"set":{"span":2}}`:               "rule.id",
	}
	for raw, want := range bad {
		if _, err := ParseHomeRule([]byte(raw), pages); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", raw, err, want)
		}
	}
	r, err := ParseHomeRule([]byte(`{"id":"r","match":[{"page":"2"}],"set":{"page":"Music","max_height":0}}`), pages)
	if err != nil || r.Match[0].Page != "music" || r.Set.Page != "music" {
		t.Fatalf("references not resolved to ids: %+v %v", r, err)
	}
}

func TestHomeRuleMatching(t *testing.T) {
	r := HomeRule{ID: "r", Set: &RuleSet{Span: intp(2)},
		Match:   []RuleMatcher{{Plugin: "alpha"}, {ID: "acme*", Page: "music"}},
		Exclude: []RuleMatcher{{ID: "plugin.alpha.secret"}}}
	cases := map[string]bool{
		"plugin.alpha.now|main":    true,  // first matcher
		"plugin.beta.now|main":     false, // other plugin
		"acme-1|music":             true,  // second matcher, all keys
		"acme-1|main":              false, // wrong page
		"plugin.alpha.secret|main": false, // excluded
	}
	for k, want := range cases {
		id, page, _ := strings.Cut(k, "|")
		if got := r.Applies(id, page); got != want {
			t.Errorf("%s: %v, want %v", k, got, want)
		}
	}
	// Later rules override properties earlier ones set, the rest stay.
	rules := []HomeRule{
		{ID: "a", Match: []RuleMatcher{{ID: "*"}}, Set: &RuleSet{Span: intp(1), MaxHeight: intp(400)}},
		{ID: "b", Match: []RuleMatcher{{ID: "acme"}}, Set: &RuleSet{Span: intp(3)}},
	}
	rp := mergeRules(rules, "acme", "main", []Page{{ID: "main"}})
	if *rp.set.Span != 3 || rp.source["span"] != "b" || *rp.set.MaxHeight != 400 || rp.source["max_height"] != "a" {
		t.Fatalf("merge = %+v %v", rp.set, rp.source)
	}
}

// override > rule > put > default for placement; rule > put for size.
func TestHomeRulePrecedence(t *testing.T) {
	hub, _, _ := newRulesHub(t)
	if _, err := hub.ApplyHome(sizedPut("acme", &SizeInput{MaxHeight: intp(300)})); err != nil {
		t.Fatal(err)
	}
	put := homePut("acme", nil)
	put.Widget.Span = 1
	if _, err := hub.ApplyHome(put); err != nil {
		t.Fatal(err)
	}
	if w := tile(t, hub, "acme"); w.Span != 1 || w.MaxHeight != 300 {
		t.Fatalf("put = %+v", w)
	}
	setRule(t, hub, `{"id":"wide","match":[{"id":"acme"}],"set":{"span":2,"max_height":500}}`)
	if w := tile(t, hub, "acme"); w.Span != 2 || w.MaxHeight != 500 {
		t.Fatalf("rule = span %d max_height %d", w.Span, w.MaxHeight)
	}
	// A later put does not beat the rule.
	put = homePut("acme", nil)
	put.Widget.Span = 4
	if _, err := hub.ApplyHome(put); err != nil {
		t.Fatal(err)
	}
	if w := tile(t, hub, "acme"); w.Span != 2 {
		t.Fatalf("put beat the rule: span %d", w.Span)
	}
	// The user's drag beats the rule; a put on it warns.
	if _, err := hub.PlaceHome(Placement{ID: "acme", Page: "music", ByUser: true}); err != nil {
		t.Fatal(err)
	}
	setRule(t, hub, `{"id":"home","match":[{"id":"acme"}],"set":{"page":"main"}}`)
	w := tile(t, hub, "acme")
	if w.Page != "music" || strings.Join(w.Overridden, ",") != "page,order" {
		t.Fatalf("drag lost to a rule: page %q overridden %v", w.Page, w.Overridden)
	}
	put = homePut("acme", nil)
	put.Widget.Page = "energy"
	res, err := hub.ApplyHome(put)
	if err != nil {
		t.Fatal(err)
	}
	if w = tile(t, hub, "acme"); w.Page != "music" || len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "`reset` it") {
		t.Fatalf("put on a dragged tile: page %q warnings %q", w.Page, res.Warnings)
	}
	ex, err := hub.ExplainHomeTile("acme")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range ex.Props {
		got[p.Prop] = p.Source
	}
	if got["page"] != "override" || got["span"] != "rule wide" || got["max_height"] != "rule wide" || got["width"] != "default" {
		t.Fatalf("explain = %v", got)
	}
}

// A rule change moves matching tiles (to the end of the page) and sends
// only what changed; removing it moves nothing back but sizes revert.
func TestHomeRuleChangeMovesTiles(t *testing.T) {
	hub, p, rec := newRulesHub(t)
	for _, id := range []string{"acme", "rex"} {
		if _, err := hub.ApplyHome(homePut(id, nil)); err != nil {
			t.Fatal(err)
		}
	}
	rec.changes = nil
	setRule(t, hub, `{"id":"music","match":[{"id":"acme"}],"set":{"page":"music","max_width":480}}`)
	if got := rec.ops(true); got != "widget.put:acme/music@"+itoa(hub.home.store.Snapshot(homeKey).Rev) {
		t.Fatalf("ops = %s", got)
	}
	if w := tile(t, hub, "acme"); w.Page != "music" || w.MaxWidth != 480 || w.Overridden != nil {
		t.Fatalf("acme = page %q max_width %d", w.Page, w.MaxWidth)
	}
	if len(p.rules) != 1 {
		t.Fatalf("rules saved = %v", p.rules)
	}
	if _, err := hub.RemoveHomeRule("music"); err != nil {
		t.Fatal(err)
	}
	if w := tile(t, hub, "acme"); w.Page != "music" || w.MaxWidth != 0 {
		t.Fatalf("after removal: page %q max_width %d", w.Page, w.MaxWidth)
	}
	// A page rule gives the page's layout.
	rec.changes = nil
	setRule(t, hub, `{"id":"cols","page":"Energy","layout":{"kind":"columns","widths":[0.5,0.5]}}`)
	pages, _ := hub.HomePages()
	if pages[2].Layout == nil || pages[2].Layout.Kind != PageLayoutColumns || !strings.Contains(rec.ops(true), "home.pages") {
		t.Fatalf("page rule: %+v ops %s", pages[2].Layout, rec.ops(true))
	}
}

// A drag survives a rule and a plugin's redraw, and reset restores.
func TestHomeOverrideSurvivesAndResets(t *testing.T) {
	hub, p, _ := newRulesHub(t)
	id := "plugin.alpha.now"
	draw := func() {
		op := homePut(id, nil)
		op.PluginDraw = "alpha"
		op.Widget.Column = 2
		op.Size = FullSize(TileSize{})
		if _, err := hub.ApplyHome(op); err != nil {
			t.Fatal(err)
		}
	}
	draw()
	setRule(t, hub, `{"id":"r","match":[{"plugin":"alpha"}],"set":{"page":"energy"}}`)
	if w := tile(t, hub, id); w.Page != "energy" || w.Column != 2 {
		t.Fatalf("rule: %+v", w)
	}
	if _, err := hub.ReorderHome(id, "music", []string{id}, 3); err != nil {
		t.Fatal(err)
	}
	draw()
	w := tile(t, hub, id)
	if w.Page != "music" || w.Column != 3 || w.Order != 10 || strings.Join(w.Overridden, ",") != "page,order,column" {
		t.Fatalf("after redraw: page %q col %d order %d overridden %v", w.Page, w.Column, w.Order, w.Overridden)
	}
	// Saved and read back the same way.
	var saved *Widget
	for _, w := range p.saved {
		if w.ID == id {
			saved = w
		}
	}
	if saved.Overrides == nil || *saved.Overrides.Was.Page != "energy" || *saved.Overrides.Was.Column != 2 {
		t.Fatalf("saved overrides = %+v", saved.Overrides)
	}
	res, err := hub.ResetHome("", "music")
	if err != nil || res.Unchanged {
		t.Fatalf("reset: %+v %v", res, err)
	}
	if w = tile(t, hub, id); w.Page != "energy" || w.Column != 2 || w.Overridden != nil {
		t.Fatalf("after reset: page %q col %d overridden %v", w.Page, w.Column, w.Overridden)
	}
	if res, _ = hub.ResetHome(id, ""); !res.Unchanged {
		t.Fatal("a second reset changed something")
	}
}

// order_ids give 10, 20, 30 ...; unknown and other-page ids are skipped.
func TestReorderHomeRenumbers(t *testing.T) {
	hub, _, _ := newRulesHub(t)
	for _, id := range []string{"a", "b", "c"} {
		if _, err := hub.ApplyHome(homePut(id, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hub.ReorderHome("c", "main", []string{"c", "nope", "a", "b", "weather"}, 0); err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, id := range []string{"c", "a", "b"} {
		got = append(got, id+itoa(uint64(tile(t, hub, id).Order)))
	}
	if strings.Join(got, ",") != "c10,a20,b30" {
		t.Fatalf("orders = %v", got)
	}
	if w := tile(t, hub, "weather"); w.Order != 40 || !w.PlacementOnly() {
		t.Fatalf("built-in = %+v", w)
	}
	// 64 ids at step 10 stay under the highest order; more are refused.
	many := make([]string, MaxReorderIDs+1)
	for i := range many {
		many[i] = "t" + itoa(uint64(i))
	}
	if _, err := hub.ReorderHome("a", "main", many, 0); err == nil {
		t.Fatal("65 ids accepted")
	}
}

// Rules and overrides are read back from storage.
func TestHomeRulesLoad(t *testing.T) {
	p := &memRulesPersister{}
	p.rules = []HomeRule{
		{ID: "r", Match: []RuleMatcher{{ID: "acme"}}, Set: &RuleSet{MaxHeight: intp(400)}},
		{ID: "r", Match: []RuleMatcher{{ID: "dup"}}, Set: &RuleSet{Span: intp(1)}},
	}
	music := "music"
	p.saved = []*Widget{{ID: "acme", Slot: HomeScope, Title: "Acme", Root: homePut("acme", nil).Widget.Root,
		Overrides: &TileOverrides{Set: PlaceValues{Page: &music}}}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	rules, err := hub.HomeRules()
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules = %v %v", rules, err)
	}
	if w := tile(t, hub, "acme"); w.MaxHeight != 400 || strings.Join(w.Overridden, ",") != "page" {
		t.Fatalf("loaded = max_height %d overridden %v", w.MaxHeight, w.Overridden)
	}
	enc := EncodeOverrides(&TileOverrides{Set: PlaceValues{Page: &music}})
	if o, err := DecodeOverrides(enc); err != nil || *o.Set.Page != "music" {
		t.Fatalf("round trip %q: %+v %v", enc, o, err)
	}
	if _, err := DecodeOverrides(`{"set":{"order":99999}}`); err == nil {
		t.Fatal("an out-of-range order was read")
	}
}
