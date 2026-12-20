package surface

import (
	"encoding/json"
	"strings"
	"testing"
)

func intp(n int) *int       { return &n }
func strp(s string) *string { return &s }

// A bad size is cleaned, never refused, and every change is named.
func TestMergeSizeClampsAndWarns(t *testing.T) {
	cases := []struct {
		in    SizeInput
		want  TileSize
		warns int
	}{
		{SizeInput{Width: strp("fixed"), MaxWidth: intp(480), MaxHeight: intp(520), Compact: strp("hide")},
			TileSize{Width: "fixed", MaxWidth: 480, MaxHeight: 520, Compact: "hide"}, 0},
		{SizeInput{Width: strp("FILL"), Compact: strp("show")}, TileSize{}, 0},
		{SizeInput{Width: strp("wide"), Compact: strp("tiny")}, TileSize{}, 2},
		{SizeInput{MaxWidth: intp(10), MaxHeight: intp(5)}, TileSize{MaxWidth: MinTileMaxWidth, MaxHeight: MinTileMaxHeight}, 2},
		{SizeInput{MaxWidth: intp(9000), MaxHeight: intp(-4)}, TileSize{MaxWidth: MaxTileLimit}, 2},
		{SizeInput{MaxWidth: intp(0), MaxHeight: intp(0)}, TileSize{}, 0},
	}
	for i, c := range cases {
		got, warns := MergeSize(TileSize{}, &c.in)
		if got != c.want || len(warns) != c.warns {
			t.Errorf("%d: %+v %q, want %+v and %d warnings", i, got, warns, c.want, c.warns)
		}
	}
	// A partial input keeps the rest.
	got, _ := MergeSize(TileSize{Width: "fixed", MaxHeight: 400}, &SizeInput{MaxHeight: intp(0)})
	if got != (TileSize{Width: "fixed"}) {
		t.Errorf("partial = %+v", got)
	}
}

func sizedPut(id string, size *SizeInput) *Op {
	op := homePut(id, nil)
	op.Size = size
	return op
}

// A put's size is kept by a put that gives none (a refresh, a restated
// change), replaced key by key by one that does, saved as the base and
// sent as the effective values.
func TestHomePutSize(t *testing.T) {
	hub, p, _ := newPagedHub(t)
	res, err := hub.ApplyHome(sizedPut("acme", &SizeInput{Width: strp("fixed"), MaxHeight: intp(50)}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "max_height 50 was raised to 120") {
		t.Fatalf("warnings = %q", res.Warnings)
	}
	w, _ := hub.HomeWidget("acme")
	if w.Width != "fixed" || w.MaxHeight != 120 || w.Size == nil || *w.Size != (TileSize{Width: "fixed", MaxHeight: 120}) {
		t.Fatalf("stored = %+v size %+v", w, w.Size)
	}
	if _, err := hub.ApplyHome(homePut("acme", nil)); err != nil {
		t.Fatal(err)
	}
	if w, _ = hub.HomeWidget("acme"); w.Width != "fixed" || w.MaxHeight != 120 {
		t.Fatalf("a plain put lost the size: %+v", w)
	}
	// A change the gateway restates (a tile closed, a box ticked) keeps it.
	if _, err := hub.applyHome(&Op{Op: OpWidgetPut, Widget: w, Restated: true}, true); err != nil {
		t.Fatal(err)
	}
	if w, _ = hub.HomeWidget("acme"); !w.Dismissed || w.MaxHeight != 120 {
		t.Fatalf("a restated put = %+v", w)
	}
	if _, err := hub.ApplyHome(sizedPut("acme", &SizeInput{Width: strp("fill"), Compact: strp("hide")})); err != nil {
		t.Fatal(err)
	}
	if w, _ = hub.HomeWidget("acme"); w.Width != "" || w.MaxHeight != 120 || w.Compact != "hide" {
		t.Fatalf("a partial put = %+v", w)
	}
	saved := p.saved[0]
	if saved.Size == nil || *saved.Size != (TileSize{MaxHeight: 120, Compact: "hide"}) {
		t.Fatalf("saved base = %+v", saved.Size)
	}

	// After a restart the effective size is worked out from the base.
	again := NewHub(NewStore(DefaultLimits(), 0))
	again.SetHomePersister(p)
	if w, _ = again.HomeWidget("acme"); w.MaxHeight != 120 || w.Compact != "hide" {
		t.Fatalf("after a restart = %+v", w)
	}
}

// A client without surface.layout.v1 gets the frames it got before
// sizes existed, byte for byte; an op with no size is passed on as it is.
func TestLegacyLayoutOpIsByteIdentical(t *testing.T) {
	hub, _, rec := newPagedHub(t)
	if _, err := hub.ApplyHome(homePut("plain", nil)); err != nil {
		t.Fatal(err)
	}
	plain := rec.changes[len(rec.changes)-1].Paged
	if LegacyLayoutOp(plain) != plain {
		t.Fatal("an op without layout fields was copied")
	}
	if _, err := hub.ApplyHome(sizedPut("sized", &SizeInput{Width: strp("fixed"), MaxWidth: intp(480), MaxHeight: intp(520), Compact: strp("hide")})); err != nil {
		t.Fatal(err)
	}
	sized := rec.changes[len(rec.changes)-1].Paged
	raw, _ := json.Marshal(sized)
	for _, want := range []string{`"width":"fixed"`, `"max_width":480`, `"max_height":520`, `"compact":"hide"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("layout form lacks %s: %s", want, raw)
		}
	}
	legacy, _ := json.Marshal(LegacyLayoutOp(sized))
	// The same tile put without a size, at the same revision and time.
	bare := *sized
	w := *sized.Widget
	setEffectiveSize(&w, TileSize{})
	bare.Widget = &w
	want, _ := json.Marshal(&bare)
	if string(legacy) != string(want) {
		t.Fatalf("legacy form\n%s\nwant\n%s", legacy, want)
	}
	if sized.Widget.Width != "fixed" {
		t.Fatal("LegacyLayoutOp changed the op it was given")
	}
	snap, _ := hub.HomeSnapshotFor(true)
	raw, _ = json.Marshal(LegacyLayoutOp(snap))
	if strings.Contains(string(raw), "max_width") || strings.Contains(string(raw), `"width"`) {
		t.Fatalf("legacy snapshot = %s", raw)
	}
}

func TestTileSizeEncoding(t *testing.T) {
	if EncodeTileSize(nil) != "" || EncodeTileSize(&TileSize{}) != "" {
		t.Fatal("no size is not ''")
	}
	s := &TileSize{Width: "fixed", MaxWidth: 480, MaxHeight: 520, Compact: "hide"}
	raw := EncodeTileSize(s)
	if raw != `{"width":"fixed","max_width":480,"max_height":520,"compact":"hide"}` {
		t.Fatalf("encoded = %s", raw)
	}
	back, err := DecodeTileSize(raw)
	if err != nil || *back != *s {
		t.Fatalf("decoded = %+v %v", back, err)
	}
	if _, err := DecodeTileSize("{nope"); err == nil {
		t.Fatal("bad JSON read")
	}
	if back, err := DecodeTileSize(`{"width":"odd","max_height":7}`); err != nil || *back != (TileSize{MaxHeight: MinTileMaxHeight}) {
		t.Fatalf("a saved value is cleaned: %+v %v", back, err)
	}
}
