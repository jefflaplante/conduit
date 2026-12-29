package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/protocol"
)

// A plugin whose view `slow` is drawn only once $ACME_DIR/slow is gone,
// and whose view `box` has a row that opens the sheet `letter`. Each run of
// a view is a line in $ACME_DIR/views.
const slowTilePlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme mail.","guide":"Use acme_*.","tools":[{"name":"list","description":"List.","input_schema":{"type":"object"},"effect":"read"}],
 "views":[{"name":"slow","description":"Slow."},{"name":"box","description":"Mail."},{"name":"letter","description":"One mail.","sheet":true}]}
JSON
;;
view)
  echo "$3" >> "$D/views"
  case "$3" in
  slow) while [ -e "$D/slow" ]; do sleep 0.02; done; echo '{"ok":true,"root":{"type":"text","value":"at last"}}';;
  box) echo '{"ok":true,"root":{"type":"list","id":"box","items":[{"id":"m1","title":"Rex","sheet":{"view":"letter","args":{"id":"m1"}}}]}}';;
  letter) echo '{"ok":true,"root":{"type":"text","value":"Dear Acme"}}';;
  esac
;;
*) exit 2;;
esac
`

func newSlowTileHarness(t *testing.T) *pluginTileHarness {
	h := newPluginTileHarnessWith(t, slowTilePlugin, []string{"slow", "box"}, nil)
	h.owner.setJournalCapable(true)
	h.owner.setSheetCapable(true)
	return h
}

func (h *pluginTileHarness) drawn(view string) int {
	raw, _ := os.ReadFile(filepath.Join(h.dir, "views"))
	return strings.Count(string(raw), view+"\n")
}

func (h *pluginTileHarness) waitDrawn(view string, n int) {
	h.t.Helper()
	for end := time.Now().Add(10 * time.Second); h.drawn(view) < n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			h.t.Fatalf("%s was drawn %d times, want %d", view, h.drawn(view), n)
		}
	}
}

// Opening a mail does not wait while the round of all tiles is held up by
// a slow one.
func TestPluginSheetDoesNotWaitForASlowTile(t *testing.T) {
	h := newSlowTileHarness(t)
	slow := filepath.Join(h.dir, "slow")
	if err := os.WriteFile(slow, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	round := make(chan struct{})
	go func() { defer close(round); h.draw() }()
	defer func() { _ = os.Remove(slow); <-round }()
	h.waitDrawn("slow", 2)

	opened := make(chan struct{})
	go func() {
		defer close(opened)
		h.gw.handleSurfaceSheetOpen(context.Background(), h.owner, &protocol.SurfaceSheetOpen{
			Scope: "home", WidgetID: "plugin.acme.box", NodeID: "box", ItemID: "m1", RequestID: "open",
		})
	}()
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the sheet waited for the slow tile")
	}
	res := nextOfType(t, h.owner, string(protocol.TypeSurfaceSheet))
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("open = %v", res)
	}
	select {
	case <-round:
		t.Fatal("the slow tile was already drawn: nothing was tested")
	default:
	}
	// Closing it does not wait either.
	h.gw.handleSurfaceSheetClose(h.owner, &protocol.SurfaceSheetClose{SheetID: res["sheet_id"].(string)})
	if _, ok := h.hub.HomeWidget(res["sheet_id"].(string)); ok {
		t.Fatal("the closed sheet is still there")
	}
}

// Someone who needs a tile's new look waits for the draw of it that is
// already running, and does not run it a second time.
func TestPluginTileDrawIsWaitedFor(t *testing.T) {
	h := newSlowTileHarness(t)
	slow := filepath.Join(h.dir, "slow")
	if err := os.WriteFile(slow, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	round := make(chan struct{})
	go func() { defer close(round); h.draw() }()
	h.waitDrawn("slow", 2)
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		h.gw.drawPluginTileNow(context.Background(), &h.gw.pluginTiles, "plugin.acme.slow")
	}()
	select {
	case <-waited:
		t.Error("it did not wait for the draw in flight")
	case <-time.After(200 * time.Millisecond):
	}
	_ = os.Remove(slow)
	<-waited
	<-round
	if n := h.drawn("slow"); n != 2 {
		t.Fatalf("the tile was drawn %d times, want 2", n)
	}
	h.gw.pluginTiles.mu.Lock()
	defer h.gw.pluginTiles.mu.Unlock()
	if n := len(h.gw.pluginTiles.drawing); n != 0 {
		t.Fatalf("%d draw locks were left behind", n)
	}
}
