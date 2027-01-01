package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// runTurn runs one owner turn and returns its result.
func runTurn(gw *Gateway, s *sessions.Session, text string) *TurnResult {
	return gw.turns().Run(context.Background(), TurnRequest{Session: s, Text: text, NonInteractiveSource: "test"}, &subAgentTurnSink{g: gw, sessionKey: s.Key})
}

// A turn that dies after its tools ran leaves a record, the next turn is
// shown it once, and a completed turn clears it.
func TestRun_CutOffTurnLeavesItsRecord(t *testing.T) {
	gw, store, p, reg := newSteerTestGateway(t)
	close(reg.gate)
	p.fail = func(n int) error {
		if n == 2 {
			return errors.New("model server went away")
		}
		return nil
	}
	sess, _ := store.GetOrCreateSession("42", "telegram")
	res := runTurn(gw, sess, "fix the build")
	if res.Err == nil || res.Run.StepCount != 1 {
		t.Fatalf("err %v run %+v", res.Err, res.Run)
	}
	fresh, _ := store.GetSession(sess.Key)
	if !strings.Contains(fresh.Context[ctxKeyTaskRun], "Probe") {
		t.Fatalf("no record: %q", fresh.Context[ctxKeyTaskRun])
	}
	// The transcript row a failed sub-agent leaves names the work too.
	if rows := transcript(t, store, sess.Key); !strings.Contains(rows[len(rows)-1], "Probe ok") {
		t.Errorf("rows %v", rows)
	}
	if res = runTurn(gw, fresh, "continue"); res.Err != nil {
		t.Fatal(res.Err)
	}
	if fresh, _ = store.GetSession(sess.Key); fresh.Context[ctxKeyTaskRun] != "" {
		t.Errorf("record kept after a completed turn: %q", fresh.Context[ctxKeyTaskRun])
	}
}

// The owner sees a running sub-agent's steps from the parent session, and
// what they write to it is read before its next step.
func TestRun_SubAgentIsShownAndTold(t *testing.T) {
	gw, store, p, reg := newSteerTestGateway(t)
	gw.setLifecycleCtx(context.Background())
	parent, _ := store.GetOrCreateSession("user1", "ws_test")
	client := newTestWSClient("rich")
	client.setSessionInfoCapable(true)
	client.SetSessionKey(parent.Key)
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[client.ID] = client
	gw.ws.ClientMu.Unlock()

	key, err := gw.SpawnSubAgentWithCallback(sessionCtx(parent.Key), "survey the logs", "", "", "log survey", 60, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg.waitEntered(t)

	// A moving run is sent without anybody asking.
	waitForCond(t, "the sub-agent's run on the wire", func() bool {
		if len(client.Send) == 0 {
			return false
		}
		info := nextOfType(t, client, string(protocol.TypeSessionInfo))
		subs, _ := info["subagents"].([]interface{})
		if len(subs) != 1 {
			return false
		}
		run, _ := subs[0].(map[string]interface{})["run"].(map[string]interface{})
		return run != nil && run["current"] == "Probe"
	})

	stranger, _ := store.GetOrCreateSession("user1", "elsewhere")
	for _, c := range []struct{ parent, command, want string }{
		{stranger.Key, "/tell log survey stop at June", "no sub-agent of that name"},
		{parent.Key, "/tell", "name the sub-agent"},
		{parent.Key, "/tell log surveyor hi", "no sub-agent of that name"},
		{parent.Key, "/tell log survey", "write the message"},
		{parent.Key, "/tell log survey stop at June", "Sent to sub-agent log survey"},
	} {
		if got := tellSubAgentResponse(gw.turns(), c.parent, c.command); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q", c.command, got)
		}
	}
	close(reg.gate)
	waitSub(t, "sub-agent ended", subAgentEnded(gw, key))

	round2 := p.request(2)
	if last := round2[len(round2)-1].Content; last != steerPrefix+"stop at June" {
		t.Errorf("round 2 ends with %q", last)
	}
	if rows := strings.Join(transcript(t, store, key), "|"); !strings.Contains(rows, "user:stop at June") {
		t.Errorf("transcript %s", rows)
	}
	if info, _ := gw.turns().SubAgent(key); info.Run.StepCount != 1 {
		t.Errorf("the finished sub-agent's work is gone: %+v", info.Run)
	}
	if got := tellSubAgentResponse(gw.turns(), parent.Key, "/tell log survey more"); !strings.Contains(got, "not running") {
		t.Errorf("after the end: %q", got)
	}
}

// A message the sub-agent never read reaches its parent.
func TestRun_UntoldMessageGoesToTheParent(t *testing.T) {
	gw, store, p, _ := newSteerTestGateway(t)
	gw.setLifecycleCtx(context.Background())
	p.toolCalls = nil
	p.hold(1)
	parent, _ := store.GetOrCreateSession("user1", "ws_test")
	key, err := gw.SpawnSubAgentWithCallback(sessionCtx(parent.Key), "survey", "", "", "survey", 60, "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitEntered(t, p, 1)
	if got := tellSubAgentResponse(gw.turns(), parent.Key, "/tell survey skip June"); !strings.HasPrefix(got, "Sent") {
		t.Fatal(got)
	}
	p.release(1)
	waitSub(t, "sub-agent ended", subAgentEnded(gw, key))
	waitSub(t, "parent told", func() bool {
		w := wakeMessages(t, store, parent.Key)[types.WakeSourceSubAgentSilent]
		return len(w) == 1 && strings.Contains(w[0], "skip June")
	})
}
