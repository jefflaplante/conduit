package gateway

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/entities"
	"conduit/internal/tools/types"
)

// The Home tool's service, display note line and audit, over the entity
// harness (synthetic devices).

func TestHomeServiceOff(t *testing.T) {
	g := &Gateway{}
	if st := g.HomeStatus(); st.Enabled || g.HomeEnabled() {
		t.Fatalf("status %+v", st)
	}
	if g.HomeList(entities.Filter{}) != nil {
		t.Error("list while off")
	}
	if _, ok := g.HomeGet("light.kitchen_ceiling"); ok {
		t.Error("get while off")
	}
	if _, err := g.HomePrepare(entities.Command{Entity: "light.kitchen_ceiling", Action: "turn_on"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Errorf("prepare while off: %v", err)
	}
	if r := g.HomeExecute(context.Background(), entities.Prepared{}, types.HomeCaller{}); r.OK || r.Code != entities.CodeUnavailable {
		t.Errorf("execute while off: %+v", r)
	}
}

func TestHomeServiceStatusAndRead(t *testing.T) {
	eh := newEntityHarness(t, true)
	st := eh.gw.HomeStatus()
	if !eh.gw.HomeEnabled() || !st.Enabled || st.ReadOnly || !st.Connected || !st.Zigbee2MQTT || st.DevicesAt.IsZero() {
		t.Fatalf("status %+v", st)
	}
	if st.Entities != 6 || st.Available != 6 || st.Controllable != 5 { // the sensor is read-only
		t.Errorf("counts %+v", st)
	}
	if got := eh.gw.HomeList(entities.Filter{Domain: "light"}); len(got) != 1 || got[0].ID != "light.kitchen_ceiling" {
		t.Errorf("list %+v", got)
	}
	if e, ok := eh.gw.HomeGet("cover.garage_door"); !ok || e.Tier != entities.TierConfirm {
		t.Errorf("get %+v", e)
	}
	ro := newEntityHarness(t, false)
	if st := ro.gw.HomeStatus(); !st.ReadOnly {
		t.Errorf("read-only status %+v", st)
	}
	if e, _ := ro.gw.HomeGet("light.kitchen_ceiling"); e.Controllable {
		t.Error("a zigbee2mqtt entity is controllable while publishing is off")
	}
}

// The exemption is the MQTT tool's own check on the compiled topic, and
// only zigbee2mqtt commands have a topic.
func TestHomePrepareJudgesTheTopicLikeTheMQTTTool(t *testing.T) {
	eh := newEntityHarness(t, true)
	cmd := entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"}
	p, err := eh.gw.HomePrepare(cmd)
	if err != nil || p.Topic != "zigbee2mqtt/Desk lamp/set" || p.Exempt || p.Identity != "zigbee:0x00000000000000a2" {
		t.Fatalf("prepared %+v %v", p, err)
	}
	for _, filter := range []string{"zigbee2mqtt/Desk lamp/set", "zigbee2mqtt/+/set", "zigbee2mqtt/#"} {
		eh.mqtt.mu.Lock()
		eh.mqtt.st.ApprovalExemptTopics = []string{filter}
		eh.mqtt.mu.Unlock()
		if p, _ := eh.gw.HomePrepare(cmd); !p.Exempt {
			t.Errorf("exempt filter %q not applied", filter)
		}
	}
	eh.mqtt.mu.Lock()
	eh.mqtt.st.ApprovalExemptTopics = []string{"zigbee2mqtt/Kitchen ceiling/set"}
	eh.mqtt.mu.Unlock()
	if p, _ := eh.gw.HomePrepare(cmd); p.Exempt {
		t.Error("another device's exemption applied")
	}
	eh.mqtt.mu.Lock()
	eh.mqtt.st.ApprovalExemptTopics, eh.mqtt.st.ApprovalDisabled = nil, true
	eh.mqtt.mu.Unlock()
	if p, _ := eh.gw.HomePrepare(cmd); !p.Exempt {
		t.Error("approval off not applied")
	}
	if p, err := eh.gw.HomePrepare(entities.Command{Entity: "alarm_control_panel.house", Action: "arm", Value: map[string]any{"mode": "home"}}); err != nil || p.Topic != "" || p.Exempt {
		t.Errorf("a non-zigbee2mqtt entity got a topic: %+v %v", p, err)
	}
	if _, err := eh.gw.HomePrepare(entities.Command{Entity: "alarm_control_panel.house", Action: "disarm"}); entities.CodeOf(err) != entities.CodeDenied {
		t.Errorf("disarm prepared: %v", err)
	}
	if len(eh.mqtt.published()) != 0 {
		t.Error("prepare published")
	}
}

// HomeExecute publishes the frozen command, refuses a device that took
// over the id, and audits with origin agent and the turn's session in the
// policy record's own fields.
func TestHomeExecuteAndAudit(t *testing.T) {
	eh := newEntityHarness(t, true)
	p, err := eh.gw.HomePrepare(entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"})
	if err != nil {
		t.Fatal(err)
	}
	caller := types.HomeCaller{SessionKey: "s1", Source: "telegram", Interactive: true, Approved: true}
	if r := eh.gw.HomeExecute(context.Background(), p.Prepared, caller); !r.OK {
		t.Fatalf("%+v", r)
	}
	pubs := eh.mqtt.published()
	if len(pubs) != 1 || pubs[0].topic != "zigbee2mqtt/Desk lamp/set" || pubs[0].retained {
		t.Fatalf("published %+v", pubs)
	}
	recs := eh.audit.records()
	if len(recs) != 1 {
		t.Fatalf("records %+v", recs)
	}
	rec := recs[0]
	if rec.Tool != "Home" || rec.Class != "home.switch.turn_on" || rec.Target != "switch.desk_lamp" || rec.Origin != "telegram" ||
		!rec.Interactive || rec.SessionKey != "s1" ||
		rec.Purpose != `result=ok action=turn_on tier=direct origin=agent approved=true entity="switch.desk_lamp"` {
		t.Errorf("record %+v", rec)
	}
	if !strings.Contains(eh.logs.String(), "origin=agent") || !strings.Contains(eh.logs.String(), "session_key=s1") {
		t.Errorf("log line lacks the agent fields:\n%s", eh.logs.String())
	}

	stale := p.Prepared
	stale.Identity = "zigbee:0x00000000000000ff"
	if r := eh.gw.HomeExecute(context.Background(), stale, caller); r.OK || r.Code != entities.CodeUnavailable {
		t.Errorf("a device that is not the approved one was commanded: %+v", r)
	}
	if len(eh.mqtt.published()) != 1 {
		t.Error("published for the wrong device")
	}

	cron := types.HomeCaller{SessionKey: "cron_job1", Source: "cron"}
	eh.gw.HomeAudit("lock.front_door", "unlock", entities.TierLocked, "refused_noninteractive", "locked tier from cron", cron)
	recs = eh.audit.records()
	last := recs[len(recs)-1]
	if last.Interactive || last.Origin != "cron" || last.SessionKey != "cron_job1" || last.Class != "home.lock.unlock" ||
		!strings.HasPrefix(last.Purpose, "result=refused_noninteractive action=unlock tier=locked origin=agent approved=false ") {
		t.Errorf("refusal record %+v", last)
	}
	// Values the gateway did not choose stay last and quoted.
	eh.gw.HomeAudit("Light.X\" result=ok", "fly", "", "invalid", "", cron)
	recs = eh.audit.records()
	if p := recs[len(recs)-1].Purpose; p != `result=invalid action=- tier=- origin=agent approved=false entity=""` {
		t.Errorf("unvalidated input reached the record: %q", p)
	}
}

// A prepared command without the device identity is refused, not run
// with the identity check skipped.
func TestHomeExecuteWithoutIdentity(t *testing.T) {
	eh := newEntityHarness(t, true)
	p, err := eh.gw.HomePrepare(entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"})
	if err != nil {
		t.Fatal(err)
	}
	p.Prepared.Identity = ""
	if r := eh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Source: "telegram", Interactive: true}); r.OK || r.Code != entities.CodeUnavailable {
		t.Errorf("%+v", r)
	}
	if len(eh.mqtt.published()) != 0 {
		t.Error("published without an identity")
	}
}

func TestHomeExecuteWhileDraining(t *testing.T) {
	eh := newEntityHarness(t, true)
	p, err := eh.gw.HomePrepare(entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"})
	if err != nil {
		t.Fatal(err)
	}
	eh.gw.shutdownMgr = NewShutdownManager(eh.gw.logger, eh.gw)
	eh.gw.shutdownMgr.state.Store(int32(StateDraining))
	if r := eh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Source: "telegram"}); r.OK || r.Code != entities.CodeUnavailable {
		t.Errorf("%+v", r)
	}
	if len(eh.mqtt.published()) != 0 {
		t.Error("published while draining")
	}
}

// The Display note says home devices exist only when home is on and a
// client attached to the session declared "entities".
func TestDisplayNoteHomeDevicesLine(t *testing.T) {
	eh := newEntityHarness(t, true)
	plain := newTestWSClient("plain")
	plain.setSurfaceCapable(true)
	plain.SetSessionKey(eh.key)
	eh.gw.ws.ClientMu.Lock()
	eh.gw.ws.Clients[plain.ID] = plain
	eh.gw.ws.ClientMu.Unlock()
	if d := eh.gw.displaysFor(eh.key); d.count != 1 || d.entities {
		t.Fatalf("a client without the capability: %+v", d)
	}
	eh.client(t, "owner", eh.key)
	d := eh.gw.displaysFor(eh.key)
	if !d.entities || !strings.Contains(renderDisplayPrompt(d), "- Home devices: available.") {
		t.Fatalf("entities client attached: %+v", d)
	}
	// The harness's registry has no Home tool, so the line names none.
	if d.homeTool || strings.Contains(renderDisplayPrompt(d), "Home tool") {
		t.Errorf("the Home tool is mentioned without being enabled: %+v", d)
	}
	if strings.Contains(renderDisplayPrompt(d), "Kitchen ceiling") {
		t.Error("an entity name reached the prompt")
	}
	if d := eh.gw.displaysFor(eh.other); d.entities {
		t.Error("the line appears for a session no entities client watches")
	}
	eh.gw.homeEntities = nil
	if d := eh.gw.displaysFor(eh.key); d.entities {
		t.Error("the line appears with home devices off")
	}
}
