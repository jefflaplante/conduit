package gateway

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A board plugin as a shell script. Its view is a board with a compose
// field (send, schedule with a form, discard), a button with a form and a
// list whose row action asks for a time. Every call is appended to
// $ACME_DIR/calls; `send` fails on the text "nope".
const boardPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme board.","guide":"Use acme_*.",
 "tools":[{"name":"send","description":"Send.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"later","description":"Later.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"discard","description":"Discard.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"quiet","description":"Quiet.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"move","description":"Move.","input_schema":{"type":"object"},"effect":"write","changes":["today"]}],
 "views":[{"name":"today","title":"Today","description":"Board."}]}
JSON
;;
view) cat <<'JSON'
{"ok":true,"root":{"type":"stack","children":[
 {"type":"flapboard","id":"draft","rows":1,"cols":5,"cells":[[8,5,12,12,15]],
  "compose":{"placeholder":"Write","text":"HELLO","align":"left","rev":1,"actions":[
   {"id":"send","label":"Send","style":"primary","plugin":{"tool":"send","args":{"text":"{{input.text}}","align":"{{input.align}}","op":"{{op_id}}"}}},
   {"id":"later","label":"Schedule","form":{"fields":[{"name":"at","label":"Time","kind":"time"},
      {"name":"repeat","label":"Repeat","kind":"choice","options":[{"value":"once","label":"Once"},{"value":"daily","label":"Daily"}]}]},
    "plugin":{"tool":"later","args":{"text":"{{input.text}}","at":"{{form.at}}","repeat":"{{form.repeat}}"}}},
   {"id":"discard","label":"Discard","plugin":{"tool":"discard","args":{"all":true}}}]}},
 {"type":"action","action_id":"quiet","label":"Quiet hours","form":{"fields":[{"name":"from","label":"From","kind":"time"}]},
  "plugin":{"tool":"quiet","args":{"from":"{{form.from}}"}}},
 {"type":"list","id":"queue","trailing":["move"],"actions":[{"id":"move","label":"Move","effect":"keep","undo":false,
    "form":{"fields":[{"name":"at","label":"Time","kind":"time"}]},
    "plugin":{"tool":"move","args":{"id":"{{item.ref}}","at":"{{form.at}}"}}}],
  "items":[{"id":"q1","ref":"ab12cd34","title":"GOOD MORNING"}]}]}}
JSON
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  case "$req" in *'"text":"nope"'*) echo '{"ok":false,"error":"that does not fit the board"}'; exit 0;; esac
  echo '{"ok":true,"content":"Done.","changed":["today"]}'
;;
*) exit 2;;
esac
`

func (h *pluginTileHarness) board(action, text, align string, form map[string]string) map[string]interface{} {
	h.t.Helper()
	h.gw.handleSurfaceBoardAction(h.owner, &protocol.SurfaceBoardAction{
		Scope: "home", WidgetID: acmeToday, NodeID: "draft", Action: action, Text: text, Align: align, Form: form, OpID: h.opID(),
	})
	return nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
}

// A button under a board's compose field gives what was typed to the
// plugin's tool: once, with no undo window, the lines joined with \n.
func TestBoardAction(t *testing.T) {
	h := newPluginTileHarnessWith(t, boardPlugin, []string{"today"}, nil)
	key := itemKey{acmeToday, "draft", surface.ComposeItemID}

	// A client that does not draw boards may not send the frame.
	wantResult(t, h.board("send", "HI", "", nil), false, "", protocol.ItemCodeForbidden)
	h.owner.setFlapCapable(true)

	res := h.board("send", " dinner\tat 7 \r\n{{form.at}}\n\n", "center", nil)
	wantResult(t, res, true, surface.ItemQueued, "")
	if ms, _ := res["undo_ms"].(float64); ms != 0 {
		t.Fatalf("a board action has no undo window: undo_ms = %v", ms)
	}
	if st := h.gw.itemActions.q.stateOf(key); st.Pending != "send" {
		t.Fatalf("waiting state = %+v", st)
	}
	if n := h.run(); n != 1 {
		t.Fatalf("ran %d entries", n)
	}
	// The script's echo turns the request's \\n (a backslash and an n, in
	// JSON) into \n; a real line break would have broken the line.
	if !strings.Contains(h.calls(), `"align":"center"`) || !strings.Contains(h.calls(), `"text":"dinner at 7\n{{form.at}}"`) ||
		!strings.Contains(h.calls(), `"op":"00000000-0000-4000-8000-`) {
		t.Fatalf("call request = %s", h.calls())
	}
	if st := h.gw.itemActions.q.stateOf(key); !st.Empty() {
		t.Fatalf("a sent message leaves no state: %+v", st)
	}

	// The same frame again changes nothing.
	h.ops--
	wantResult(t, h.board("send", "AGAIN", "", nil), true, protocol.ItemResultDuplicate, "")
	if n := h.run(); n != 0 {
		t.Fatalf("a duplicate ran %d entries", n)
	}

	// The plugin's refusal is the field's state, with its reason.
	wantResult(t, h.board("send", "nope", "", nil), true, surface.ItemQueued, "")
	h.run()
	if st := h.gw.itemActions.q.stateOf(key); st.Failed != "send" || st.Reason != "that does not fit the board" {
		t.Fatalf("failed state = %+v", st)
	}

	// A form's values fill the call; the alignment defaults to left.
	wantResult(t, h.board("later", "GOOD MORNING", "", map[string]string{"at": "07:00", "repeat": "daily"}), true, surface.ItemQueued, "")
	h.run()
	if !strings.Contains(h.calls(), `"args":{"at":"07:00","repeat":"daily","text":"GOOD MORNING"}`) {
		t.Fatalf("call request = %s", h.calls())
	}
	// An action that takes no text runs on an empty field.
	wantResult(t, h.board("discard", "", "", nil), true, surface.ItemQueued, "")
	h.run()
	if !strings.Contains(h.calls(), `"tool":"discard"`) {
		t.Fatalf("call request = %s", h.calls())
	}

	before := h.calls()
	for name, c := range map[string]struct {
		action, text, align string
		form                map[string]string
		code                string
	}{
		"empty text":        {"send", " \n ", "", nil, surface.ItemCodeBadInput},
		"too long":          {"send", strings.Repeat("x", surface.ListMaxInput+1), "", nil, surface.ItemCodeBadInput},
		"an odd align":      {"send", "HI", "right", nil, surface.ItemCodeBadInput},
		"a form unasked":    {"send", "HI", "", map[string]string{"at": "07:00"}, surface.ItemCodeBadInput},
		"no form":           {"later", "HI", "", nil, surface.ItemCodeBadInput},
		"an odd time":       {"later", "HI", "", map[string]string{"at": "7am", "repeat": "daily"}, surface.ItemCodeBadInput},
		"not an option":     {"later", "HI", "", map[string]string{"at": "07:00", "repeat": "hourly"}, surface.ItemCodeBadInput},
		"an unknown action": {"nope", "HI", "", nil, surface.ItemCodeUnknownAction},
	} {
		wantResult(t, h.board(c.action, c.text, c.align, c.form), false, "", c.code)
		_ = name
	}
	h.run()
	if h.calls() != before {
		t.Fatalf("a refused frame reached the plugin: %s", strings.TrimPrefix(h.calls(), before))
	}
}

// The tool policy judges a board action like any tap.
func TestBoardActionPolicy(t *testing.T) {
	h := newPluginTileHarnessWith(t, boardPlugin, []string{"today"}, map[string]string{"plugin.acme.send": "deny"})
	h.owner.setFlapCapable(true)
	wantResult(t, h.board("send", "HI", "", nil), false, "", protocol.ItemCodeNotAllowed)
	if h.calls() != "" {
		t.Fatalf("a denied action reached the plugin: %s", h.calls())
	}
}

// A button and a row action with a form run with its values, and not
// without them.
func TestPluginTileForms(t *testing.T) {
	h := newPluginTileHarnessWith(t, boardPlugin, []string{"today"}, nil)
	h.owner.Owner = true
	h.owner.setFlapCapable(true)
	press := func(form map[string]string, id string) {
		ev := &protocol.SurfaceEvent{ActionID: "quiet", WidgetID: acmeToday, RequestID: id, Form: form}
		if !h.gw.runPluginButton(context.Background(), h.owner, "", ev) {
			t.Fatal("the button was not taken as a plugin call")
		}
	}
	press(nil, "r1")
	if res := waitFrameOf(t, h.owner, string(protocol.TypeErrorResponse)); res["code"] != "bad_input" || res["request_id"] != "r1" {
		t.Fatalf("refusal = %v", res)
	}
	press(map[string]string{"from": "22:30"}, "r2")
	if ack := waitFrameOf(t, h.owner, string(protocol.TypeSurfaceAck)); ack["request_id"] != "r2" {
		t.Fatalf("ack = %v", ack)
	}
	if !strings.Contains(h.calls(), `"args":{"from":"22:30"}`) || strings.Count(h.calls(), "\n") != 1 {
		t.Fatalf("call requests = %s", h.calls())
	}

	move := func(form map[string]string) map[string]interface{} {
		h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
			Scope: "home", WidgetID: acmeToday, NodeID: "queue", ItemID: "q1", Action: "move", OpID: h.opID(), Form: form,
		})
		return nextOfType(t, h.owner, string(protocol.TypeSurfaceItemResult))
	}
	wantResult(t, move(nil), false, "", surface.ItemCodeBadInput)
	wantResult(t, move(map[string]string{"at": "25:00"}), false, "", surface.ItemCodeBadInput)
	wantResult(t, move(map[string]string{"at": "06:15"}), true, surface.ItemQueued, "")
	h.run()
	if !strings.Contains(h.calls(), `"args":{"at":"06:15","id":"ab12cd34"}`) {
		t.Fatalf("call requests = %s", h.calls())
	}
}
