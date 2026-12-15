package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A journal plugin as a shell script: entries are lines "<id> <icon>
// <title>" in $ACME_DIR/tasks. `mark` rewrites one entry's icon (to
// bujo-done, or bujo-scheduled when the call has a month) and reports the
// view changed. Rows stay (effect keep), a tap on the bullet runs done,
// later asks which month, and priority is in the hold menu only.
const journalPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme journal.","guide":"Use acme_*.",
 "tools":[{"name":"mark","description":"Mark an entry.","input_schema":{"type":"object"},"effect":"write","changes":["today"]}],
 "views":[{"name":"today","title":"Today","description":"The day."}]}
JSON
;;
view)
  printf '{"ok":true,"root":{"type":"list","id":"today","actions":['
  printf '{"id":"done","label":"Done","icon":"bujo-done","pending_icon":"bujo-done","effect":"keep","plugin":{"tool":"mark","args":{"id":"{{item.ref}}"}}},'
  printf '{"id":"later","label":"Later","icon":"bujo-scheduled","pending_icon":"bujo-scheduled","plugin":{"tool":"mark","args":{"id":"{{item.ref}}","month":"none"}},"options":[{"label":"January","args":{"month":"2026-01"}},{"label":"Someday","args":{}}]},'
  printf '{"id":"priority","label":"Priority","icon":"bujo-priority","plugin":{"tool":"mark","args":{"id":"{{item.ref}}","signifier":"priority"}}}],'
  printf '"trailing":["later"],"menu":["priority"],"slider":["done","later"],"items":['
  sep=""
  while read id icon title; do printf '%s{"id":"%s","title":"%s","ref":"%s","icon":"%s","tap":"done"}' "$sep" "$id" "$title" "$id" "$icon"; sep=","; done < "$D/tasks"
  printf ']}}\n'
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  id=$(printf '%s' "$req" | sed -n 's/.*"id":"\([a-z0-9]*\)".*/\1/p')
  icon=bujo-done
  case "$req" in *'"month"'*) icon=bujo-scheduled;; esac
  sed "s/^$id [a-z-]* /$id $icon /" "$D/tasks" > "$D/tasks.new"; mv "$D/tasks.new" "$D/tasks"
  echo '{"ok":true,"content":"Marked.","changed":["today"]}'
;;
*) exit 2;;
esac
`

func (h *pluginTileHarness) gesture(item, action string, option *int) map[string]interface{} {
	h.t.Helper()
	h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
		Scope: "home", WidgetID: acmeToday, NodeID: "today", ItemID: item, Action: action, OpID: h.opID(), Option: option,
	})
	return nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
}

func (h *pluginTileHarness) icons() string {
	h.t.Helper()
	w, _ := h.hub.HomeWidget(acmeToday)
	items, _ := w.Root["items"].([]interface{})
	var out []string
	for _, raw := range items {
		it, _ := raw.(map[string]interface{})
		out = append(out, it["icon"].(string))
	}
	return strings.Join(out, ",")
}

// A tap on a row's icon and an action in the hold menu run like a swipe.
// The row stays, and its tile is drawn again before it stops waiting.
func TestPluginTileTapKeepsTheRow(t *testing.T) {
	h := newPluginTileHarnessWith(t, journalPlugin, []string{"today"}, nil)
	h.writeTasks("t1 bujo-task Water plants\nt2 bujo-task Call Rex\n")
	h.draw()
	if h.icons() != "bujo-task,bujo-task" {
		t.Fatalf("drawn icons = %q", h.icons())
	}

	// done is on no side: the row offers it as its tap.
	wantResult(t, h.gesture("t1", "done", nil), true, surface.ItemQueued, "")
	key := itemKey{acmeToday, "today", "t1"}
	if st := h.gw.itemActions.q.stateOf(key); st.Pending != "done" || st.Hidden {
		t.Fatalf("waiting row state = %+v", st)
	}
	h.now = h.now.Add(time.Minute)
	if n := h.run(); n != 1 {
		t.Fatalf("ran %d entries", n)
	}
	// No pass of the tile loop ran: the action drew the tile itself.
	if h.icons() != "bujo-done,bujo-task" {
		t.Fatalf("after the tap the tile shows %q", h.icons())
	}
	if st := h.gw.itemActions.q.stateOf(key); !st.Empty() {
		t.Fatalf("the row still has an overlay: %+v", st)
	}

	// priority is offered by the list's menu.
	wantResult(t, h.gesture("t2", "priority", nil), true, surface.ItemQueued, "")
	// An action no side, tap or menu of the row offers is refused.
	h.writeTasks("t1 bujo-task Water plants\n")
	h.draw()
	wantResult(t, h.gesture("t1", "nope", nil), false, "", surface.ItemCodeUnknownAction)
}

// An action with options needs the user's choice, whose args are laid
// over the action's own.
func TestPluginTileOptions(t *testing.T) {
	h := newPluginTileHarnessWith(t, journalPlugin, []string{"today"}, nil)
	h.writeTasks("t1 bujo-task Water plants\n")
	h.draw()
	n := func(i int) *int { return &i }

	wantResult(t, h.gesture("t1", "later", nil), false, "", surface.ItemCodeBadOption)
	wantResult(t, h.gesture("t1", "later", n(2)), false, "", surface.ItemCodeBadOption)
	wantResult(t, h.gesture("t1", "later", n(-1)), false, "", surface.ItemCodeBadOption)
	// An action without options takes none.
	wantResult(t, h.gesture("t1", "done", n(0)), false, "", surface.ItemCodeBadOption)

	wantResult(t, h.gesture("t1", "later", n(0)), true, surface.ItemQueued, "")
	h.now = h.now.Add(time.Minute)
	h.run()
	calls, _ := os.ReadFile(filepath.Join(h.dir, "calls"))
	if !strings.Contains(string(calls), `"args":{"id":"t1","month":"2026-01"}`) {
		t.Fatalf("call request = %s", calls)
	}
	if h.icons() != "bujo-scheduled" {
		t.Fatalf("after the choice the tile shows %q", h.icons())
	}

	// A choice with no args leaves the action's own as they are.
	h.writeTasks("t1 bujo-task Water plants\n")
	h.draw()
	wantResult(t, h.gesture("t1", "later", n(1)), true, surface.ItemQueued, "")
	h.now = h.now.Add(time.Minute)
	h.run()
	calls, _ = os.ReadFile(filepath.Join(h.dir, "calls"))
	if !strings.Contains(string(calls), `"args":{"id":"t1","month":"none"}`) {
		t.Fatalf("call request = %s", calls)
	}
}
