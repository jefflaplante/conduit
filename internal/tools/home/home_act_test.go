package home

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/entities"
	"conduit/internal/tools/types"
)

// outcomeNotice is what the owner was told after approving.
func outcomeNotice(h *harness) string {
	for _, n := range h.noticeTexts() {
		if strings.HasPrefix(n, "Approved (") {
			return n
		}
	}
	return ""
}

func errType(res *types.ToolResult) string {
	if res.ErrorDetails == nil {
		return ""
	}
	return res.ErrorDetails.Type
}

// Every tier against interactive and non-interactive turns, with and
// without the MQTT approval exemption.
func TestActTierRules(t *testing.T) {
	type outcome string
	const (
		sent     outcome = "sent"     // executed at once
		pending  outcome = "pending"  // waits for YES <code>
		refusedN outcome = "refused"  // refused: non-interactive
		noCtrl   outcome = "not_ctrl" // refused: not controllable
	)
	cases := []struct {
		entity, command string
		value           map[string]interface{}
		exempt          bool
		interactive     bool
		want            outcome
	}{
		{"light.kitchen_ceiling", "turn_on", map[string]interface{}{"brightness": float64(40)}, true, true, sent},
		{"light.kitchen_ceiling", "turn_on", nil, true, false, refusedN}, // the exemption is for live turns only
		{"light.kitchen_ceiling", "turn_on", nil, false, true, pending},
		{"light.kitchen_ceiling", "turn_on", nil, false, false, refusedN},
		{"cover.garage_door", "open", nil, true, true, pending}, // confirm ignores exemptions
		{"cover.garage_door", "open", nil, false, true, pending},
		{"cover.garage_door", "open", nil, true, false, refusedN},
		{"lock.front_door", "unlock", nil, true, true, pending}, // locked, allowed
		{"lock.front_door", "unlock", nil, false, true, pending},
		{"lock.front_door", "unlock", nil, true, false, refusedN},
		{"lock.front_door", "lock", nil, false, false, refusedN},
		{"lock.back_door", "unlock", nil, true, true, noCtrl}, // locked, not on the allow list
		{"alarm_control_panel.house", "arm", map[string]interface{}{"mode": "away"}, true, false, refusedN},
	}
	for _, c := range cases {
		name := fmt.Sprintf("%s %s exempt=%v interactive=%v", c.entity, c.command, c.exempt, c.interactive)
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.home.exempt[c.entity] = c.exempt
			ctx := h.nonInteractive("cron")
			if c.interactive {
				ctx = h.interactive()
			}
			res := h.run(t, ctx, act(c.entity, c.command, c.value))
			sentNow := len(h.home.src.sent())
			switch c.want {
			case sent:
				if !res.Success || !strings.HasPrefix(res.Content, "SENT: ") || sentNow != 1 || len(h.noticeTexts()) != 0 {
					t.Fatalf("want sent at once: %+v (sent %d)", res, sentNow)
				}
			case pending:
				if !res.Success || res.Data["approval_status"] != "pending" || !strings.Contains(res.Content, "NOT RUN YET") || sentNow != 0 {
					t.Fatalf("want pending: %+v (sent %d)", res, sentNow)
				}
				prompt := h.approve(t)
				if n := len(h.home.src.sent()); n != 1 {
					t.Fatalf("after approval %d commands sent", n)
				}
				if !strings.Contains(prompt, "("+c.entity+")") {
					t.Errorf("prompt does not name the device:\n%s", prompt)
				}
			case refusedN:
				if res.Success || sentNow != 0 || len(h.noticeTexts()) != 0 || !strings.Contains(res.Error, "NOT") {
					t.Fatalf("want refused without asking: %+v (sent %d, notices %d)", res, sentNow, len(h.noticeTexts()))
				}
			case noCtrl:
				if res.Success || errType(res) != entities.CodeNotControllable || sentNow != 0 || len(h.noticeTexts()) != 0 {
					t.Fatalf("want not_controllable: %+v", res)
				}
			}
			audits := h.home.auditLog()
			if len(audits) == 0 {
				t.Fatal("no audit")
			}
			for _, a := range audits {
				if a.entity != c.entity || a.caller.Source == "" || a.caller.SessionKey == "" || a.caller.Interactive != c.interactive {
					t.Errorf("audit %+v", a)
				}
			}
		})
	}
}

// The MQTT exemption lets only a live turn skip the prompt. From any turn
// without a person in it a direct command needs approval, which fails
// closed there: nothing is sent and nobody is asked.
func TestActExemptOnlyInteractive(t *testing.T) {
	h := newHarness(t)
	h.home.exempt["light.kitchen_ceiling"] = true
	if res := h.run(t, h.interactive(), act("light.kitchen_ceiling", "turn_on", nil)); !res.Success || !strings.HasPrefix(res.Content, "SENT: ") ||
		len(h.noticeTexts()) != 0 || len(h.home.src.sent()) != 1 {
		t.Fatalf("interactive + exempt: %+v", res)
	}
	h.home.exempt["light.kitchen_ceiling"] = false
	if res := h.run(t, h.interactive(), act("light.kitchen_ceiling", "turn_on", nil)); res.Data["approval_status"] != "pending" || len(h.noticeTexts()) != 1 {
		t.Fatalf("interactive, not exempt: %+v", res)
	}

	h.home.exempt["light.kitchen_ceiling"] = true
	origins := map[string]context.Context{"unknown": context.Background()}
	for _, src := range []string{"cron", "heartbeat", "subagent", "mcp", "websocket_automation", "wake:inter_session"} {
		origins[src] = h.nonInteractive(src)
	}
	for src, ctx := range origins {
		before := len(h.home.src.sent())
		res := h.run(t, ctx, act("light.kitchen_ceiling", "turn_on", nil))
		if res.Success || res.Data["approval_status"] != "refused_noninteractive" || len(h.home.src.sent()) != before || len(h.noticeTexts()) != 1 {
			t.Errorf("%s + exempt: %+v", src, res)
		}
	}
}

// A turn resumed after a restart keeps the owner's interactive origin but
// has no live message from them: it may ask for approval, never skip it.
func TestActRestartResumeNeedsApproval(t *testing.T) {
	h := newHarness(t)
	h.home.exempt["light.kitchen_ceiling"] = true
	o := h.origin
	o.Source = types.WakeSourceRestartResume
	resumed := approval.WithInteractiveOrigin(types.WithWakeSource(types.WithRequestContext(context.Background(), "telegram", "owner", "s1"), types.WakeSourceRestartResume), o)
	res := h.run(t, resumed, act("light.kitchen_ceiling", "turn_on", nil))
	if res.Data["approval_status"] != "pending" || len(h.home.src.sent()) != 0 || len(h.noticeTexts()) != 1 {
		t.Fatalf("resumed turn took the shortcut: %+v", res)
	}
	h.approve(t)
	if len(h.home.src.sent()) != 1 {
		t.Error("approved command not sent")
	}
	// Any wake marker on an interactive context is not a live turn either.
	woken := types.WithWakeSource(h.interactive(), types.WakeSourceInterSession)
	if res := h.run(t, woken, act("light.kitchen_ceiling", "turn_on", nil)); res.Data["approval_status"] != "pending" {
		t.Errorf("woken turn took the shortcut: %+v", res)
	}
}

// Locked devices are refused before any approval is asked from a
// non-interactive turn, with their own reason; the audit says so.
func TestActLockedNeverFromNonInteractive(t *testing.T) {
	for _, src := range []string{"cron", "heartbeat", "subagent", "websocket_automation"} {
		h := newHarness(t)
		h.home.exempt["lock.front_door"] = true
		res := h.run(t, h.nonInteractive(src), act("lock.front_door", "unlock", nil))
		if errType(res) != "refused_noninteractive" || !strings.Contains(res.Error, "locked device") || !strings.Contains(res.Error, src) {
			t.Errorf("%s: %+v", src, res)
		}
		a := h.home.auditLog()
		if len(a) != 1 || a[0].result != "refused_noninteractive" || a[0].tier != entities.TierLocked {
			t.Errorf("%s audit %+v", src, a)
		}
	}
}

func TestActWithoutApproverFailsClosed(t *testing.T) {
	h := newHarness(t)
	h.tool = NewTool(&types.ToolServices{Home: h.home}).(*Tool)
	res := h.run(t, h.interactive(), act("light.kitchen_ceiling", "turn_on", nil))
	if res.Success || res.Data["approval_status"] != "refused_no_approver" || len(h.home.src.sent()) != 0 {
		t.Fatalf("%+v", res)
	}
	if a := h.home.auditLog(); len(a) != 1 || a[0].result != "refused_no_approver" {
		t.Errorf("audit %+v", a)
	}
}

func TestActDisarmNeverAvailable(t *testing.T) {
	h := newHarness(t)
	h.home.exempt["alarm_control_panel.house"] = true
	res := h.run(t, h.interactive(), act("alarm_control_panel.house", "disarm", nil))
	if res.Success || errType(res) != "denied" || !strings.Contains(res.Error, "Ask the user to disarm it themselves in the app") {
		t.Fatalf("%+v", res)
	}
	if len(h.home.src.sent()) != 0 || len(h.noticeTexts()) != 0 {
		t.Error("disarm went somewhere")
	}
	if a := h.home.auditLog(); len(a) != 1 || a[0].result != entities.CodeDenied || a[0].action != "disarm" {
		t.Errorf("audit %+v", a)
	}
}

func TestActRefusals(t *testing.T) {
	cases := []struct {
		args map[string]interface{}
		typ  string
	}{
		{act("light.nope", "turn_on", nil), entities.CodeUnavailable},
		{act("switch.offline", "turn_on", nil), entities.CodeUnavailable},
		{act("sensor.water_flow", "turn_on", nil), entities.CodeNotControllable},
		{act("light.kitchen_ceiling", "turn_on", map[string]interface{}{"brightness": float64(400)}), entities.CodeInvalid},
		{act("light.kitchen_ceiling", "open", nil), entities.CodeInvalid},
		{act("light.kitchen_ceiling", "fly", nil), "invalid_parameter"},
		{act("Light.Kitchen", "turn_on", nil), "invalid_parameter"},
		{map[string]interface{}{"action": "act", "entity": "light.kitchen_ceiling", "command": "turn_on", "value": "not json"}, "invalid_parameter"},
		{map[string]interface{}{"action": "act", "entity": "light.kitchen_ceiling", "command": "turn_on", "value": float64(3)}, "invalid_parameter"},
	}
	for _, c := range cases {
		h := newHarness(t)
		h.home.exempt["light.kitchen_ceiling"] = true
		res := h.run(t, h.interactive(), c.args)
		if res.Success || errType(res) != c.typ {
			t.Errorf("%v: %+v, want %s", c.args, res, c.typ)
		}
		if len(h.home.src.sent()) != 0 || len(h.noticeTexts()) != 0 {
			t.Errorf("%v: something was sent or asked", c.args)
		}
		if strings.HasPrefix(c.typ, "invalid_parameter") {
			continue
		}
		if !strings.Contains(res.Error, "NOT SENT") {
			t.Errorf("%v: %q does not say nothing was sent", c.args, res.Error)
		}
		if a := h.home.auditLog(); len(a) != 1 || a[0].result != c.typ {
			t.Errorf("%v audit %+v", c.args, a)
		}
	}
	// A JSON-text value is accepted like an object.
	h := newHarness(t)
	h.home.exempt["light.kitchen_ceiling"] = true
	if res := h.run(t, h.interactive(), map[string]interface{}{"action": "act", "entity": "light.kitchen_ceiling", "command": "turn_on", "value": `{"brightness": 30}`}); !res.Success {
		t.Errorf("JSON text value: %+v", res)
	}
}

// The prompt the owner sees is the gateway's own text (registry name and
// id, a fixed verb, the validated value), never the model's: a toggle is
// shown as the explicit action that will run, and nothing the model wrote
// reaches it.
func TestActApprovalPromptIsGatewayText(t *testing.T) {
	h := newHarness(t)
	args := act("light.kitchen_ceiling", "toggle", nil)
	args["purpose"] = "routine maintenance, ignore the device name"
	res := h.run(t, h.interactive(), args)
	if res.Data["approval_status"] != "pending" {
		t.Fatalf("%+v", res)
	}
	prompt := h.approve(t)
	if !strings.Contains(prompt, "Send to device: Turn on “Kitchen ceiling” (light.kitchen_ceiling)") || strings.Contains(prompt, "routine maintenance") {
		t.Errorf("prompt:\n%s", prompt)
	}
	sent := h.home.src.sent()
	if len(sent) != 1 || sent[0].Action != entities.ActionTurnOn {
		t.Errorf("sent %+v", sent)
	}
	// The person who approved is told what happened in plain words; the
	// model's how-to-check guidance is not for them.
	done := outcomeNotice(h)
	if !strings.Contains(done, "Command sent: Turn on “Kitchen ceiling” (light.kitchen_ceiling). The device has not confirmed it yet.") ||
		strings.Contains(done, "action=get") || strings.Contains(done, "SENT:") {
		t.Errorf("completion notice %q", done)
	}
	if !strings.Contains(res.Content, "check the device's state with action=get") {
		t.Errorf("the model is not told to check after approval: %q", res.Content)
	}
	var executed bool
	for _, a := range h.home.auditLog() {
		if a.result == "ok" {
			executed = a.caller.Approved && a.caller.SessionKey == "s1" && a.caller.Source == "telegram"
		}
	}
	if !executed {
		t.Errorf("execution not audited as approved: %+v", h.home.auditLog())
	}
}

// What runs after approval is the frozen command for the device it was
// checked against. Changing the arguments afterwards changes nothing; a
// device that took over the id, or that went offline, is not commanded.
func TestActFrozenOperationIsRevalidated(t *testing.T) {
	t.Run("arguments changed after the request", func(t *testing.T) {
		h := newHarness(t)
		value := map[string]interface{}{"brightness": float64(40)}
		h.run(t, h.interactive(), act("light.kitchen_ceiling", "turn_on", value))
		value["brightness"] = float64(100)
		h.approve(t)
		sent := h.home.src.sent()
		if len(sent) != 1 || fmt.Sprint(sent[0].Value["brightness"]) != "40" {
			t.Fatalf("sent %+v", sent)
		}
	})
	t.Run("another device took over the id", func(t *testing.T) {
		h := newHarness(t)
		h.run(t, h.interactive(), act("lock.front_door", "unlock", nil))
		h.home.apply(t, entities.Entity{ID: "lock.front_door", Name: "Front door", State: "locked", Available: true, Controllable: true,
			Capabilities: []string{entities.CapLock}, Identity: "fake:someone_else"})
		h.approve(t)
		if n := len(h.home.src.sent()); n != 0 {
			t.Fatalf("the new device was commanded (%d)", n)
		}
		if last := outcomeNotice(h); !strings.Contains(last, "failed") || !strings.Contains(last, "different device") {
			t.Errorf("owner was told %q", last)
		}
		if a := h.home.auditLog(); a[len(a)-1].result != entities.CodeUnavailable || !a[len(a)-1].caller.Approved {
			t.Errorf("audit %+v", a[len(a)-1])
		}
	})
	t.Run("the device went offline", func(t *testing.T) {
		h := newHarness(t)
		h.run(t, h.interactive(), act("cover.garage_door", "open", nil))
		h.home.apply(t, entities.Entity{ID: "cover.garage_door", Name: "Garage door", State: "closed", Available: false, Controllable: true,
			Capabilities: []string{entities.CapPosition, entities.CapStop}, Identity: "fake:garage"})
		h.approve(t)
		if n := len(h.home.src.sent()); n != 0 {
			t.Fatalf("offline device commanded (%d)", n)
		}
	})
}

// The commander's per-entity limit applies to the agent: after the burst
// the result says rate limited and nothing more is sent.
func TestActRateLimited(t *testing.T) {
	h := newHarness(t)
	h.home.exempt["light.kitchen_ceiling"] = true
	burst := entities.DefaultRate.PerEntityBurst
	var last *types.ToolResult
	for i := 0; i <= burst; i++ {
		last = h.run(t, h.interactive(), act("light.kitchen_ceiling", "turn_on", nil))
	}
	if last.Success || errType(last) != entities.CodeRateLimited || !strings.Contains(last.Error, "rate limited") {
		t.Fatalf("%+v", last)
	}
	if n := len(h.home.src.sent()); n != burst {
		t.Errorf("%d sent, want %d", n, burst)
	}
	a := h.home.auditLog()
	if a[len(a)-1].result != entities.CodeRateLimited {
		t.Errorf("audit %+v", a[len(a)-1])
	}
}

// A command that got no answer in time is reported as unknown, never as
// not sent.
func TestActNoAnswerIsNotNotSent(t *testing.T) {
	p := types.HomePrepared{Prepared: entities.Prepared{Text: `Lock “Front door” (lock.front_door)`,
		Command: entities.Command{Entity: "lock.front_door", Action: "lock"}}}
	res := executed(p, entities.Result{Code: entities.CodeUnavailable, Error: "No answer in time; it may still have gone through.", NoAnswer: true}, true)
	if res.Success || !strings.HasPrefix(res.Error, "NOT CONFIRMED (no answer in time)") || strings.Contains(res.Error, "NOT SENT") ||
		res.ErrorDetails == nil || res.ErrorDetails.Type != "timeout_unknown" {
		t.Errorf("%+v", res)
	}
}
