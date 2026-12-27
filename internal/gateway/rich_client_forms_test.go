package gateway

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/protocol"
)

// A plugin whose tile has a mail form; every call is kept in
// $ACME_DIR/calls.
const mailPlugin = `#!/bin/sh
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme mail.",
 "tools":[{"name":"send","description":"Send.","input_schema":{"type":"object"},"effect":"write"}],
 "views":[{"name":"today","title":"Mail","description":"Mail."}]}
JSON
;;
view) cat <<'JSON'
{"ok":true,"root":{"type":"action","action_id":"new","label":"New message",
 "form":{"title":"New message","submit":"Send","fields":[
  {"name":"to","label":"To","kind":"text","content":"email"},
  {"name":"text","label":"Message","kind":"text","multiline":true}]},
 "plugin":{"tool":"send","args":{"to":"{{form.to}}","text":"{{form.text}}"}}}}
JSON
;;
call) cat >> "$ACME_DIR/calls"; echo >> "$ACME_DIR/calls"; echo '{"ok":true,"content":"Sent."}' ;;
esac
`

// A client that declared surface.forms.v1 is sent the long field, any other
// a line of text; what is typed reaches the plugin with its line breaks,
// marked as the owner's own words.
func TestMailForm(t *testing.T) {
	h := newPluginTileHarnessWith(t, mailPlugin, []string{"today"}, nil)
	h.owner.Owner = true
	h.owner.setFlapCapable(true)
	h.owner.setFormsCapable(true)
	if info := h.gw.gatewayInfo(h.owner); !hasCapability(info.Supports, protocol.CapabilitySurfaceFormsV1) {
		t.Errorf("supports = %v", info.Supports)
	}
	h.gw.sendHomeSnapshot(h.owner)
	if f := lastFrame(t, h.owner); !strings.Contains(f, `"multiline":true`) || !strings.Contains(f, `"submit":"Send"`) {
		t.Errorf("forms client: %s", f)
	}
	h.owner.setFormsCapable(false)
	h.gw.sendHomeSnapshot(h.owner)
	if f := lastFrame(t, h.owner); strings.Contains(f, "multiline") || !strings.Contains(f, `"name":"text"`) {
		t.Errorf("older client: %s", f)
	}
	long := strings.Repeat("A line of the mail.\n", 100)
	ev := &protocol.SurfaceEvent{ActionID: "new", WidgetID: acmeToday, RequestID: "r1", Form: map[string]string{"to": "sam@acme.example", "text": long}}
	if !h.gw.runPluginButton(context.Background(), h.owner, "", ev) {
		t.Fatal("not taken")
	}
	waitFrameOf(t, h.owner, string(protocol.TypeSurfaceAck))
	want := strings.ReplaceAll(strings.TrimSpace(long), "\n", `\n`)
	if got := h.calls(); !strings.Contains(got, want) || !strings.Contains(got, `"root_origin":"tap"`) {
		t.Errorf("calls = %s", got)
	}
}

func TestFormsHello(t *testing.T) {
	ph := newPagesHarness(t)
	c := ph.connect("forms", true)
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceFormsV1}})
	if !c.FormsCapable() || ph.connect("older", true).FormsCapable() {
		t.Error("the hello decides the capability")
	}
}
