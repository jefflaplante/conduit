package surface

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckPageLayout(t *testing.T) {
	ok := []struct{ in, want string }{
		{`null`, `null`},
		{`{"kind":"grid"}`, `null`},
		{`{"kind":"master"}`, `{"kind":"master","side":"leading","ratio":0.6}`},
		{`{"kind":"Master","side":"trailing","ratio":0.9,"hero":"plugin.spot.now"}`, `{"kind":"master","side":"trailing","ratio":0.75,"hero":"plugin.spot.now"}`},
		{`{"kind":"master","ratio":0.2}`, `{"kind":"master","side":"leading","ratio":0.5}`},
		{`{"kind":"columns","widths":[0.5,0.25,0.25]}`, `{"kind":"columns","widths":[0.5,0.25,0.25]}`},
		{`{"kind":"columns","widths":[0.5,0.55]}`, `{"kind":"columns","widths":[0.4762,0.5238]}`},
	}
	for _, c := range ok {
		got, err := ParsePageLayout([]byte(c.in))
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		raw, _ := json.Marshal(got)
		if string(raw) != c.want {
			t.Errorf("%s = %s, want %s", c.in, raw, c.want)
		}
	}
	bad := map[string]string{
		`{"kind":"tabs"}`:                                  "grid, master or columns",
		`{"kind":"master","side":"left"}`:                  "leading or trailing",
		`{"kind":"master","hero":"a b"}`:                   "not a tile id",
		`{"kind":"master","widths":[0.5,0.5]}`:             "columns layout",
		`{"kind":"columns","widths":[1]}`:                  "2 to 4",
		`{"kind":"columns","widths":[0.2,0.2,0.2]}`:        "add up to 0.60",
		`{"kind":"columns","widths":[0.95,0.05]}`:          "at least 0.1",
		`{"kind":"columns","widths":[0.5,0.5],"hero":"x"}`: "master layout",
		`{"kind":"grid","ratio":0.6}`:                      "no side",
		`{"kind":"master","colour":"red"}`:                 "unknown field",
	}
	for in, want := range bad {
		if _, err := ParsePageLayout([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
}

// A page's layout is saved with the pages, sent to paged clients in a
// home.pages op, kept across a restart and left out of a client without
// surface.layout.v1.
func TestSetHomePageLayout(t *testing.T) {
	hub, p, rec := newPagedHub(t)
	if _, err := hub.ApplyHome(homePut("acme", nil)); err != nil {
		t.Fatal(err)
	}
	master := &PageLayout{Kind: "master", Hero: "acme"}
	page, res, err := hub.SetHomePageLayout("1", master)
	if err != nil || res.Unchanged || page.ID != "main" || page.Layout == nil || page.Layout.Ratio != 0.6 {
		t.Fatalf("set = %+v %+v %v", page, res, err)
	}
	last := rec.changes[len(rec.changes)-1]
	if last.Paged.Op != OpHomePages || last.Paged.Pages[0].Layout == nil {
		t.Fatalf("paged op = %+v", last.Paged)
	}
	if last.Legacy.Op != OpSnapshot || last.Legacy.Pages != nil {
		t.Fatalf("legacy op = %+v", last.Legacy)
	}
	raw, _ := json.Marshal(last.Paged)
	if !strings.Contains(string(raw), `"layout":{"kind":"master","side":"leading","ratio":0.6,"hero":"acme"}`) {
		t.Fatalf("paged op = %s", raw)
	}
	stripped := LegacyLayoutOp(last.Paged)
	if raw, _ = json.Marshal(stripped); strings.Contains(string(raw), "layout") {
		t.Fatalf("legacy layout form = %s", raw)
	}
	if last.Paged.Pages[0].Layout == nil {
		t.Fatal("LegacyLayoutOp changed the op it was given")
	}
	if len(p.pages) != 1 || p.pages[0].Base == nil || p.pages[0].Base.Hero != "acme" {
		t.Fatalf("saved pages = %+v", p.pages)
	}
	n := len(rec.changes)
	if _, res, err := hub.SetHomePageLayout("main", &PageLayout{Kind: "master", Hero: "acme", Ratio: 0.6}); err != nil || !res.Unchanged || len(rec.changes) != n {
		t.Fatalf("the same layout again: %+v %v", res, err)
	}
	if _, _, err := hub.SetHomePageLayout("main", &PageLayout{Kind: "columns", Widths: []float64{1}}); err == nil {
		t.Fatal("a bad layout was accepted")
	}
	// Renaming the page keeps its layout.
	if _, _, err := hub.SetHomePage("main", "Start", 0); err != nil {
		t.Fatal(err)
	}
	again := NewHub(NewStore(DefaultLimits(), 0))
	again.SetHomePersister(p)
	snap, err := again.HomeSnapshotFor(true)
	if err != nil || snap.Pages[0].Name != "Start" || snap.Pages[0].Layout == nil || snap.Pages[0].Layout.Kind != "master" {
		t.Fatalf("after a restart = %+v %v", snap.Pages, err)
	}
	// The grid clears it.
	if _, _, err := again.SetHomePageLayout("Start", nil); err != nil {
		t.Fatal(err)
	}
	if pages, _ := again.HomePages(); pages[0].Layout != nil || pages[0].Base != nil {
		t.Fatalf("cleared = %+v", pages[0])
	}
}
