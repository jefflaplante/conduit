package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/tools/scheduling"
	"conduit/internal/tools/types"
)

// reminderHarness is a gateway with the member m_ana, a conversation of
// hers and the Reminders tool as her turns call it.
type reminderHarness struct {
	*modelGateway
	p    *answerProvider
	ana  principal.Principal
	tool func(args map[string]interface{}) *types.ToolResult
}

func newReminderHarness(t *testing.T, answer func(string) *ai.GenerateResponse) *reminderHarness {
	t.Helper()
	g := newMemberModelGateway(t)
	h := &reminderHarness{modelGateway: g, ana: mustMember(t, "m_ana"), p: &answerProvider{answer: answer}}
	g.ai.RegisterProvider("testprov", h.p)
	g.say("m_ana", "hello")
	if g.memberStores == nil {
		g.memberStores = newMemberStores(g.config, g.members, g.sessions, g.auditMember, g.logger)
	}
	g.memberStores.reminders = g.remindersFor
	tool := scheduling.NewRemindersTool(&types.ToolServices{Members: g.memberStores})
	h.tool = func(args map[string]interface{}) *types.ToolResult {
		ctx := principal.With(types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "ws_m_ana"), h.ana)
		ctx = approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "websocket"})
		res, err := tool.Execute(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	return h
}

func (h *reminderHarness) runAt(now time.Time) {
	h.runDueReminders(context.Background(), now)
	h.memberReminderLoop.wg.Wait()
}

func (h *reminderHarness) last(t *testing.T, key string) string {
	t.Helper()
	msgs, err := h.sessions.GetMessages(key, 100)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("messages: %v %v", msgs, err)
	}
	return msgs[len(msgs)-1].Content
}

func okAnswer(string) *ai.GenerateResponse { return &ai.GenerateResponse{Content: "ok"} }

func TestMemberReminder_SetListRunDelete(t *testing.T) {
	h := newReminderHarness(t, okAnswer)
	res := h.tool(map[string]interface{}{"action": "set", "text": "Bread CANARY-TEXT", "in_minutes": float64(20)})
	if !res.Success || !strings.Contains(res.Content, "Reminder 1: Bread") {
		t.Fatalf("%+v", res)
	}
	if res = h.tool(map[string]interface{}{"action": "set", "text": "Pills", "at": "9:00", "repeat": "daily"}); !res.Success || !strings.Contains(res.Content, "every day at 09:00") {
		t.Fatalf("%+v", res)
	}
	calls := len(h.p.all())
	h.runAt(time.Now()) // nothing is due
	if h.last(t, "ws_m_ana") != "ok" {
		t.Fatal("a reminder ran early")
	}
	h.runAt(time.Now().Add(21 * time.Minute))
	if got := h.last(t, "ws_m_ana"); got != "Reminder: Bread CANARY-TEXT" {
		t.Fatalf("delivered %q", got)
	}
	if len(h.p.all()) != calls {
		t.Fatal("a plain reminder called the model")
	}
	if list, _ := h.members.Reminders("m_ana"); len(list) != 1 || list[0].Text != "Pills" {
		t.Fatalf("left %+v", list)
	}
	// The daily one runs, says how late it is, and moves on; a run missed
	// by more than a day is dropped.
	due := func() time.Time { l, _ := h.members.Reminders("m_ana"); return l[0].At }
	at := due()
	h.runAt(at.Add(time.Hour))
	if got := h.last(t, "ws_m_ana"); !strings.HasPrefix(got, "Reminder: Pills\n(This was due ") {
		t.Fatalf("delivered %q", got)
	}
	if next := due(); next.Sub(at) < 23*time.Hour || next.Sub(at) > 25*time.Hour {
		t.Fatalf("next %s after %s", next, at)
	}
	before, _ := h.sessions.GetMessages("ws_m_ana", 100)
	h.runAt(due().Add(72 * time.Hour))
	if after, _ := h.sessions.GetMessages("ws_m_ana", 100); len(after) != len(before) {
		t.Fatal("a stale run was delivered")
	}
	if res = h.tool(map[string]interface{}{"action": "delete", "id": float64(2)}); !res.Success {
		t.Fatalf("%+v", res)
	}
	if got := h.memberRemindersCommand(context.Background(), h.ana, "/reminders"); !strings.HasPrefix(got, "No reminders are set.") {
		t.Fatalf("%q", got)
	}
	raw, _ := os.ReadFile(filepath.Join(h.root, "logs", members.AuditFile))
	if !strings.Contains(string(raw), `"reminder"`) || strings.Contains(string(raw), "CANARY-TEXT") {
		t.Fatalf("audit: %s", raw)
	}
}

// A task is a turn of the member's, without the conversation's history,
// on their ledger; its session is gone afterwards.
func TestMemberReminder_Task(t *testing.T) {
	answer := "It will rain."
	h := newReminderHarness(t, func(prompt string) *ai.GenerateResponse { return &ai.GenerateResponse{Content: answer} })
	if res := h.tool(map[string]interface{}{"action": "set", "text": "Look up the weather", "task": true, "at": "9:00", "repeat": "daily"}); !res.Success {
		t.Fatalf("%+v", res)
	}
	at := func() time.Time { l, _ := h.members.Reminders("m_ana"); return l[0].At }
	h.runAt(at())
	if got := h.last(t, "ws_m_ana"); got != answer {
		t.Fatalf("delivered %q", got)
	}
	req := h.p.all()[len(h.p.all())-1]
	for _, m := range req.Messages {
		if strings.Contains(m.Content, "hello") {
			t.Fatal("the task saw the conversation")
		}
	}
	if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "Look up the weather") {
		t.Fatalf("prompt %+v", req.Messages)
	}
	var n int
	if err := h.sessions.DB().QueryRow(`SELECT COUNT(*) FROM sessions WHERE key LIKE 'cron_%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d task sessions left, %v", n, err)
	}
	// Nothing to say: nothing is written.
	answer = "NO_REPLY"
	before, _ := h.sessions.GetMessages("ws_m_ana", 100)
	h.runAt(at())
	if after, _ := h.sessions.GetMessages("ws_m_ana", 100); len(after) != len(before) {
		t.Fatalf("a silent task wrote %q", after[len(after)-1].Content)
	}
	// A failing task is tried three times, then the member is told.
	h.p.answer = func(string) *ai.GenerateResponse { return nil }
	first := at()
	for i := 0; i < 3; i++ {
		h.runAt(first.Add(time.Duration(i) * 5 * time.Minute))
	}
	if got := h.last(t, "ws_m_ana"); !strings.HasPrefix(got, "I could not do this scheduled task: Look up") {
		t.Fatalf("delivered %q", got)
	}
	if !at().After(first) {
		t.Fatal("the failed run was not moved on")
	}
}

func TestMemberReminder_Refusals(t *testing.T) {
	h := newReminderHarness(t, okAnswer)
	setTestMemberLimits(t, h.root, "m_ana", members.Limits{MaxReminders: 1})
	refused := func(why string, args map[string]interface{}) {
		t.Helper()
		if res := h.tool(args); res.Success || !strings.Contains(res.Error, why) {
			t.Fatalf("%v = %+v", args, res)
		}
	}
	refused("too often", map[string]interface{}{"action": "set", "text": "x", "repeat": "*/5 * * * *"})
	refused("too often", map[string]interface{}{"action": "set", "text": "x", "repeat": "*/30 * * * *", "task": true})
	refused("what the reminder is about", map[string]interface{}{"action": "set", "in_minutes": 5})
	refused("too long", map[string]interface{}{"action": "set", "in_minutes": 5, "text": strings.Repeat("x", 1001)})
	refused("no reminder", map[string]interface{}{"action": "delete", "id": "7"})
	if res := h.tool(map[string]interface{}{"action": "set", "text": "x", "in_minutes": 5}); !res.Success {
		t.Fatalf("%+v", res)
	}
	refused("limit", map[string]interface{}{"action": "set", "text": "y", "in_minutes": 5})

	// A turn nobody is in changes nothing; the owner has no such tool.
	tool := scheduling.NewRemindersTool(&types.ToolServices{Members: h.memberStores})
	for _, p := range []principal.Principal{h.ana, principal.Owner, principal.System} {
		res, _ := tool.Execute(principal.With(context.Background(), p), map[string]interface{}{"action": "set", "text": "x", "in_minutes": 5})
		if res.Success {
			t.Fatalf("%s set a reminder in a turn nobody is in", p.ID)
		}
	}
	// Off, and disabled: nothing runs, nothing is lost.
	setTestMemberLimits(t, h.root, "m_ana", members.Limits{MaxReminders: -1})
	refused("not available", map[string]interface{}{"action": "list"})
	h.runAt(time.Now().Add(time.Hour))
	setTestMemberLimits(t, h.root, "m_ana", members.Limits{})
	if list, _ := h.members.Reminders("m_ana"); len(list) != 1 {
		t.Fatalf("%+v", list)
	}
}

// A reminder never leaves its member: a conversation that is someone
// else's, or gone, is replaced by the member's own main chat.
func TestMemberReminder_OwnConversationOnly(t *testing.T) {
	h := newReminderHarness(t, okAnswer)
	mustSession(t, h.sessions, "ws_owner", "jo", "websocket")
	if _, err := h.sessions.StampSessionPrincipal("ws_owner", "owner"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ws_owner", "ws_gone", ""} {
		s, err := h.memberConversation(context.Background(), h.ana, key)
		if err != nil {
			t.Fatal(err)
		}
		if owner, rec := sessionPrincipal(s); !rec || owner != h.ana {
			t.Fatalf("%q went to %s of %v", key, s.Key, owner)
		}
	}
	if err := h.deliverToMember(context.Background(), h.ana, members.Reminder{SessionKey: "ws_owner"}, "secret", nil); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := h.sessions.GetMessages("ws_owner", 10); len(msgs) != 0 {
		t.Fatalf("written to the owner's conversation: %+v", msgs)
	}
}
