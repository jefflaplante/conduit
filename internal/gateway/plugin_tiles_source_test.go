package gateway

import (
	"testing"

	"conduit/internal/entities"
)

// A plugin's tile may bind metric, gauge and spark to a live sensor
// (`source`): the entity's changes reach a client that shows the tile with
// no redraw of the plugin. The Conduit monitor's headline numbers rest on
// this (docs/top.md).
const sourcePlugin = `#!/bin/sh
case "$2" in
manifest) echo '{"protocol":1,"name":"acme","version":"0.1","description":"Acme.","tools":[{"name":"noop","description":"Nothing.","input_schema":{"type":"object"},"effect":"read"}],"views":[{"name":"today","title":"Speed","description":"Speed."}]}';;
view) echo '{"ok":true,"title":"Speed","root":{"type":"stack","children":[
 {"type":"metric","label":"Now","value":"0","source":{"entity":"sensor.conduit_tok_s"}},
 {"type":"gauge","label":"CPU","value":1,"min":0,"max":100,"source":{"entity":"sensor.conduit_cpu"}},
 {"type":"spark","label":"Speed","source":{"entity":"sensor.conduit_tok_s"}}]}}';;
*) exit 2;;
esac
`

func TestPluginTileBindsToASensor(t *testing.T) {
	h := newPluginTileHarnessWith(t, sourcePlugin, []string{"today"}, nil)
	w, ok := h.hub.HomeWidget(acmeToday)
	if !ok || w.Root["type"] != "stack" {
		t.Fatalf("tile = %+v", w)
	}
	if refs := h.hub.HomeSourceRefs(); len(refs.IDs) != 2 {
		t.Fatalf("source refs = %+v", refs)
	}

	eh := newEntityHarness(t, false)
	eh.gw.surface = h.hub
	h.hub.SetHomeDeliverer(eh.gw.deliverHomeOp)
	src := &fakeAlarm{}
	if err := eh.h.reg.Register(namedSource{src, "acme_top"}, 0); err != nil {
		t.Fatal(err)
	}
	set := func(v string) {
		t.Helper()
		if err := eh.h.reg.Apply("acme_top", []entities.Entity{{ID: "sensor.conduit_tok_s", Name: "Speed", State: v, Available: true, Identity: "top:tok_s"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	set("41")
	c := eh.client(t, "owner", eh.key)
	wait := func(want string) {
		t.Helper()
		for i := 0; i < 5; i++ {
			for _, raw := range eh.entityFrame(t, c)["entities"].([]interface{}) {
				e := raw.(map[string]interface{})
				if e["id"] == "sensor.conduit_tok_s" && e["state"] == want {
					return
				}
			}
		}
		t.Fatalf("the client never got state %s", want)
	}
	wait("41")
	set("57")
	wait("57")
}

type namedSource struct {
	entities.Source
	name string
}

func (s namedSource) Name() string { return s.name }
