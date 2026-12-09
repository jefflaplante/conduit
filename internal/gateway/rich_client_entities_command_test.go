package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"conduit/internal/entities"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/tools/types"
)

// A direct-tier command publishes once to the device's set topic, never
// retained, and is audited.
func TestEntityCommandDirectPublishesOnce(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	r := eh.command(t, c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", `{"brightness":40}`, "", ""))
	wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "ok")
	pubs := eh.mqtt.published()
	if len(pubs) != 1 {
		t.Fatalf("published %d times: %+v", len(pubs), pubs)
	}
	if p := pubs[0]; p.topic != "zigbee2mqtt/Kitchen ceiling/set" || p.retained || p.qos != 1 || !strings.Contains(p.payload, `"state":"ON"`) {
		t.Fatalf("publish = %+v", p)
	}
	recs := eh.audit.records()
	if len(recs) != 1 {
		t.Fatalf("audit = %+v", recs)
	}
	want := `result=ok action=turn_on tier=direct entity="light.kitchen_ceiling" client=""`
	if rec := recs[0]; rec.Class != "home.light.turn_on" || rec.Origin != "tap" || rec.Target != "light.kitchen_ceiling" ||
		rec.Tool != "entity_command" || rec.Purpose != want {
		t.Fatalf("audit record = %+v", rec)
	}
}

// An entity not on any scene the client is shown is refused before the
// registry is consulted, without a publish.
func TestEntityCommandNotShown(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.other) // the other session shows nothing
	c.setHomeCapable(false)
	r := eh.command(t, c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "not_shown")
	// Unknown ids too.
	r = eh.command(t, c, entityCmd("ec_2", "switch.nowhere", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_2", "switch.nowhere", "not_shown")
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
}

// A confirm-tier command asks first and publishes only on the confirmed
// re-send; the prompt is the gateway's.
func TestEntityCommandConfirmFlow(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	r := eh.command(t, c, entityCmd("ec_1", "cover.garage_door", "open", "", "", ""))
	tok, _ := r["confirm_token"].(string)
	if r["ok"] != false || r["needs"] != "confirm" || r["prompt"] != "Open “Garage door” (cover.garage_door)?" || !strings.HasPrefix(tok, "ct_") {
		t.Fatalf("first step = %v", r)
	}
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published before confirmation: %+v", pubs)
	}
	r = eh.command(t, c, entityCmd("ec_2", "cover.garage_door", "open", "", tok, ""))
	wantEntityResult(t, r, "ec_2", "cover.garage_door", "ok")
	if pubs := eh.mqtt.published(); len(pubs) != 1 || pubs[0].topic != "zigbee2mqtt/Garage door/set" || pubs[0].retained {
		t.Fatalf("published %+v", pubs)
	}
	// The token was single use.
	r = eh.command(t, c, entityCmd("ec_3", "cover.garage_door", "open", "", tok, ""))
	if r["needs"] != "confirm" {
		t.Fatalf("reused token: %v", r)
	}
	if len(eh.mqtt.published()) != 1 {
		t.Fatal("reused token published")
	}
}

// A closed connection's tokens are forgotten.
func TestEntityConnectionCloseForgetsTokens(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	r := eh.command(t, c, entityCmd("ec_1", "lock.front_door", "unlock", "", "", ""))
	tok, _ := r["confirm_token"].(string)
	if r["needs"] != "confirm" || tok == "" {
		t.Fatalf("lock = %v", r)
	}
	eh.gw.forgetEntityClient(c)
	eh.h.push.mu.Lock()
	_, still := eh.h.push.clients[c.ID]
	eh.h.push.mu.Unlock()
	if still {
		t.Fatal("push state kept after close")
	}
	r = eh.command(t, c, entityCmd("ec_2", "lock.front_door", "unlock", "", tok, ""))
	if r["needs"] != "confirm" || r["confirm_token"] == tok {
		t.Fatalf("forgotten token accepted: %v", r)
	}
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
}

const wrongAlarmCode = "WRNG-0042"

// disarm always asks for a code; the code reaches the source and appears
// in no log line and no audit record, right or wrong.
func TestEntityDisarmCodeNeverLogged(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	r := eh.command(t, c, entityCmd("ec_1", "alarm_control_panel.house", "disarm", "", "", ""))
	tok, _ := r["confirm_token"].(string)
	if r["needs"] != "code" || tok == "" || !strings.Contains(r["prompt"].(string), "House alarm") {
		t.Fatalf("first step = %v", r)
	}
	r = eh.command(t, c, entityCmd("ec_2", "alarm_control_panel.house", "disarm", "", tok, wrongAlarmCode))
	wantEntityResult(t, r, "ec_2", "alarm_control_panel.house", "denied")

	r = eh.command(t, c, entityCmd("ec_3", "alarm_control_panel.house", "disarm", "", "", ""))
	tok, _ = r["confirm_token"].(string)
	r = eh.command(t, c, entityCmd("ec_4", "alarm_control_panel.house", "disarm", "", tok, alarmCode))
	wantEntityResult(t, r, "ec_4", "alarm_control_panel.house", "ok")
	if eh.alarm.count() != 1 {
		t.Fatalf("disarmed %d times", eh.alarm.count())
	}
	logs := eh.logs.String()
	for _, code := range []string{alarmCode, wrongAlarmCode} {
		if strings.Contains(logs, code) {
			t.Fatalf("code %s in the log:\n%s", code, logs)
		}
		for _, rec := range eh.audit.records() {
			if strings.Contains(rec.Purpose, code) || strings.Contains(rec.Target, code) || strings.Contains(rec.Rule, code) {
				t.Fatalf("code %s in audit %+v", code, rec)
			}
		}
	}
	if !strings.Contains(logs, "result=wrong_code") {
		t.Fatalf("wrong code not logged as such:\n%s", logs)
	}
}

// The policy table is enforced for taps: deny and ask refuse, without a
// publish, and are audited with the outcome first.
func TestEntityCommandPolicy(t *testing.T) {
	for _, d := range []policy.Decision{policy.Deny, policy.Ask} {
		eh := newEntityHarness(t, true)
		eh.setPolicy(map[string]policy.Decision{"home.light": d})
		c := eh.client(t, "owner", eh.key)
		r := eh.command(t, c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
		wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "denied")
		if d == policy.Ask && !strings.Contains(r["error"].(string), "ask the assistant") {
			t.Fatalf("ask: %v", r)
		}
		if pubs := eh.mqtt.published(); len(pubs) != 0 {
			t.Fatalf("%s: published %+v", d, pubs)
		}
		recs := eh.audit.records()
		if len(recs) != 1 || !strings.HasPrefix(recs[0].Purpose, "result=policy_"+string(d)+" action=turn_on ") || recs[0].Decision != d {
			t.Fatalf("%s: audit %+v", d, recs)
		}
		// Other domains are not affected.
		r = eh.command(t, c, entityCmd("ec_2", "switch.desk_lamp", "turn_on", "", "", ""))
		wantEntityResult(t, r, "ec_2", "switch.desk_lamp", "ok")
	}
}

func TestEntityCommandWhileDraining(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.gw.shutdownMgr = NewShutdownManager(eh.gw.logger, eh.gw)
	eh.gw.shutdownMgr.state.Store(int32(StateDraining))
	r := eh.command(t, c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "unavailable")
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published while draining: %+v", pubs)
	}
	if recs := eh.audit.records(); len(recs) != 1 || !strings.HasPrefix(recs[0].Purpose, "result=draining ") {
		t.Fatalf("audit %+v", recs)
	}
}

// Without mqtt.publish_allowed every entity is read-only: drawn so, and
// commands are refused without a publish.
func TestEntityReadOnlyWithoutPublishAllowed(t *testing.T) {
	eh := newEntityHarness(t, false)
	c := eh.client(t, "owner", eh.key)
	m := eh.entityFrame(t, c)
	for id, e := range frameEntities(m) {
		if id != "alarm_control_panel.house" && e["controllable"] != false { // the alarm is the test's own source
			t.Errorf("%s controllable: %v", id, e)
		}
	}
	r := eh.command(t, c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "not_controllable")
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
}

// A broker that is not connected makes a command unavailable.
func TestEntityCommandBrokerDown(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.mqtt.set(func(st *types.MQTTServiceStatus) { st.Connected = false })
	c := eh.client(t, "owner", eh.key)
	r := eh.command(t, c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "unavailable")
	if _, has := r["no_answer"]; has {
		t.Errorf("an offline device is not a missing answer: %v", r)
	}
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
}

// no_answer is sent only with ok false and code unavailable: a Result
// that sets NoAnswer with any other outcome is sent without it.
func TestEntityResultFrameNoAnswer(t *testing.T) {
	tap := entityTap{requestID: "ec_1", entity: "lock.back_door", action: "lock"}
	cases := []struct {
		name string
		r    entities.Result
		want bool
	}{
		{"timed out", entities.Result{Code: entities.CodeUnavailable, Error: "No answer in time.", NoAnswer: true}, true},
		{"offline", entities.Result{Code: entities.CodeUnavailable, Error: "Device offline."}, false},
		{"ok", entities.Result{OK: true, Code: entities.CodeUnavailable, NoAnswer: true}, false},
		{"failed", entities.Result{Code: entities.CodeFailed, NoAnswer: true}, false},
		{"rate limited", entities.Result{Code: entities.CodeRateLimited, NoAnswer: true}, false},
		{"needs confirm", entities.Result{Code: entities.CodeUnavailable, Needs: entities.NeedsConfirm, NoAnswer: true}, false},
	}
	for _, tc := range cases {
		f := entityResultFrame(tap, tc.r, time.Now())
		if f.NoAnswer != tc.want {
			t.Errorf("%s: no_answer = %t, want %t", tc.name, f.NoAnswer, tc.want)
		}
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if has := strings.Contains(string(b), `"no_answer"`); has != tc.want {
			t.Errorf("%s: frame %s", tc.name, b)
		}
		if f.RequestID != "ec_1" || f.Entity != "lock.back_door" || f.Type != protocol.TypeEntityResult {
			t.Errorf("%s: frame %+v", tc.name, f)
		}
	}
}

// With home devices off nothing changes: no capability, no frames, and a
// command is answered unavailable without an audit record.
func TestEntityHomeDisabled(t *testing.T) {
	h := newTapHarness(t)
	c := h.owner()
	h.gw.helloEntities(c, true)
	if c.EntitiesCapable() {
		t.Fatal("capable without home devices")
	}
	h.gw.handleEntityCommand(c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
	r := waitFrame(t, c)
	if _, has := r["no_answer"]; r["type"] != "entity_result" || r["code"] != "unavailable" || r["request_id"] != "ec_1" || has {
		t.Fatalf("result %v", r)
	}
	noFrame(t, c)
	if recs := h.audit.records(); len(recs) != 0 {
		t.Fatalf("audit %+v", recs)
	}
	h.gw.forgetEntityClient(c)
	h.gw.noteEntityHomeChanged()
	h.gw.noteEntitySessionChanged(h.key)
	h.gw.resendEntitySnapshot(c)
	h.gw.stopHomeEntities()
}

func TestEntityCommandValidation(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	for _, tc := range []struct {
		m             string
		reqID, entity string
		value         string
		action        string
		echoReq       string
		echoEnt       string
	}{
		{m: "bad request id", reqID: "ec 1", entity: "light.kitchen_ceiling", action: "turn_on", echoReq: "", echoEnt: "light.kitchen_ceiling"},
		{m: "bad entity", reqID: "ec_1", entity: "Light.Kitchen", action: "turn_on", echoReq: "ec_1", echoEnt: ""},
		{m: "bad action", reqID: "ec_1", entity: "light.kitchen_ceiling", action: "explode", echoReq: "ec_1", echoEnt: "light.kitchen_ceiling"},
		{m: "array value", reqID: "ec_1", entity: "light.kitchen_ceiling", action: "set", value: `[1]`, echoReq: "ec_1", echoEnt: "light.kitchen_ceiling"},
		{m: "nested value", reqID: "ec_1", entity: "light.kitchen_ceiling", action: "set", value: `{"a":{"b":1}}`, echoReq: "ec_1", echoEnt: "light.kitchen_ceiling"},
		{m: "big value", reqID: "ec_1", entity: "light.kitchen_ceiling", action: "set", value: `{"a":"` + strings.Repeat("x", 2000) + `"}`, echoReq: "ec_1", echoEnt: "light.kitchen_ceiling"},
	} {
		r := eh.command(t, c, entityCmd(tc.reqID, tc.entity, tc.action, tc.value, "", ""))
		if r["code"] != "invalid" || r["request_id"] != tc.echoReq || r["entity"] != tc.echoEnt || r["ok"] != false {
			t.Errorf("%s: %v", tc.m, r)
		}
	}
	// Valid shape, wrong value for the device: the commander's invalid.
	r := eh.command(t, c, entityCmd("ec_9", "light.kitchen_ceiling", "set", `{"brightness":500}`, "", ""))
	wantEntityResult(t, r, "ec_9", "light.kitchen_ceiling", "invalid")
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
	if strings.Contains(eh.logs.String(), strings.Repeat("x", 100)) {
		t.Fatal("frame content logged")
	}
}
