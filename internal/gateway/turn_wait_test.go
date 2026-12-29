package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/channels"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/scheduler"
	"conduit/internal/sessions"
)

// The queue for a model with a limit, seen from the gateway: who is told
// what while a turn waits (turn_wait.go).

// slowModelGateway is a test gateway whose model takes limit calls at once.
func slowModelGateway(t *testing.T, limit int) (*Gateway, *sessions.Store, *turnProvider) {
	t.Helper()
	gw, store, p := newTurnTestGateway(t)
	cfg := gw.config.AI
	cfg.Providers = slices.Clone(cfg.Providers)
	cfg.Providers[0].MaxConcurrent = limit
	router, err := ai.NewRouter(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.SetSessionStore(store)
	router.RegisterProvider("testprov", p)
	p.entered = make(chan int, 64)
	gw.ai, gw.config.AI = router, cfg
	return gw, store, p
}

// waitSinkRecorder records what a turn's person is told.
type waitSinkRecorder struct {
	recordingSink
	waits []ai.WaitStatus
}

func (s *waitSinkRecorder) Waiting(_ context.Context, st ai.WaitStatus) {
	s.mu.Lock()
	s.waits = append(s.waits, st)
	s.mu.Unlock()
}

func (s *waitSinkRecorder) told() []ai.WaitStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.waits)
}

func startTurn(gw *Gateway, p principal.Principal, s *sessions.Session, text string, sink TurnSink) chan *TurnResult {
	done := make(chan *TurnResult, 1)
	go func() {
		done <- gw.turns().Run(context.Background(), TurnRequest{Session: s, Text: text, Principal: p,
			Origin: &approval.Origin{Source: "websocket"}}, sink)
	}()
	return done
}

func turnDone(t *testing.T, done chan *TurnResult) *TurnResult {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(20 * time.Second):
		t.Fatal("the turn never ended")
		return nil
	}
}

func waitFrames(t *testing.T, c *Client) (out []map[string]any) {
	t.Helper()
	for _, m := range drainAll(t, c) {
		if m["type"] == string(protocol.TypeTurnWait) {
			out = append(out, m)
		}
	}
	return out
}

// Owner and member alike are told their place on their own connection, by
// number only, and that the wait is over; an older client gets nothing new.
func TestTurnWait_WebSocket(t *testing.T) {
	for _, who := range []string{"owner", "member"} {
		t.Run(who, func(t *testing.T) {
			t.Parallel()
			gw, store, p := slowModelGateway(t, 1)
			enableTestMembers(t, gw, "m_ana", "m_bo")
			p.hold(1)
			bo, _ := principal.Member("m_bo")
			first := startTurn(gw, bo, mustSession(t, store, "ws_bo", "principal:m_bo", "websocket"), "secret plan", &recordingSink{})
			waitEntered(t, p, 1)

			pr, user, c := principal.Owner, "u-a", newTestWSClient("a")
			if who == "member" {
				pr, _ = principal.Member("m_ana")
				user, c = "principal:m_ana", newMemberWSClient("a", "m_ana")
			}
			key := "ws_" + who
			sess := mustSession(t, store, key, user, "websocket")
			c.UserID, c.Send = user, make(chan []byte, 256)
			registerClient(gw, c)
			c.Watch(key)
			gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis", Capabilities: []string{protocol.CapabilityTurnWaitV1}})
			old := newTestWSClient("old")
			old.UserID, old.Send = user, make(chan []byte, 256)
			registerClient(gw, old)
			old.Watch(key)
			drainAll(t, c)

			second := startTurn(gw, pr, sess, "hi", &wsTurnSink{g: gw, client: c, sessionKey: key, requestID: "r1", userText: "hi"})
			var got []map[string]any
			waitForCond(t, "a turn_wait frame", func() bool { got = append(got, waitFrames(t, c)...); return len(got) > 0 })
			f := got[0]
			if f["reason"] != ai.WaitModel || f["request_id"] != "r1" || f["session_key"] != key || f["seq"] != nil {
				t.Fatalf("frame = %v", f)
			}
			if s := fmt.Sprint(f); strings.Contains(s, "bo") || strings.Contains(s, "secret") {
				t.Fatalf("the frame says who is ahead: %v", f)
			}
			p.release(1)
			turnDone(t, first)
			if res := turnDone(t, second); res.Err != nil {
				t.Fatal(res.Err)
			}
			if got = waitFrames(t, c); len(got) != 1 || got[0]["reason"] != "" {
				t.Fatalf("after the wait: %v", got)
			}
			if got = waitFrames(t, old); len(got) != 0 {
				t.Fatalf("a client without the capability got %v", got)
			}
		})
	}
}

// Another live connection sees the wait too, also one that joins later, and
// the numbering of the turn's frames has no gap.
func TestTurnWait_Mirror(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	late := liveClient(t, gw, "l", "u-l", "aegis-ipad", true)
	for _, c := range []*Client{a, b, late} {
		c.setTurnWaitCapable(true)
	}
	a.Watch(sess.Key)
	b.Watch(sess.Key)
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1", userText: "x"}
	ctx := context.Background()
	cb := s.Begin(ctx)
	s.Waiting(ctx, ai.WaitStatus{Reason: ai.WaitModel, Ahead: 2, Long: true})
	for name, c := range map[string]*Client{"starter": a, "mirror": b} {
		fs := waitFrames(t, c)
		if len(fs) != 1 || fs[0]["ahead"] != float64(2) || fs[0]["long"] != true {
			t.Fatalf("%s: %v", name, fs)
		}
	}
	late.Watch(sess.Key)
	gw.liveJoin(late, sess.Key)
	if fs := waitFrames(t, late); len(fs) != 1 || fs[0]["ahead"] != float64(2) {
		t.Fatalf("late joiner: %v", fs)
	}
	s.Waiting(ctx, ai.WaitStatus{})
	cb("done", true)
	s.Finish(ctx, &TurnResult{Content: "done", Raw: "done"})
	frames := drainAll(t, a)
	want := 2 // stream_start was 1
	for _, m := range frames {
		if m["type"] == string(protocol.TypeTurnWait) {
			if m["reason"] != "" {
				t.Fatalf("frame = %v", m)
			}
			continue
		}
		if n := seqOf(m); n != 0 {
			if n != want {
				t.Fatalf("seq %d, want %d: %v", n, want, frames)
			}
			want++
		}
	}
}

// A member's second conversation says that it waits for the first.
func TestTurnWait_OwnChat(t *testing.T) {
	gw, store, p := slowModelGateway(t, 4)
	enableTestMembers(t, gw, "m_ana")
	ana, _ := principal.Member("m_ana")
	p.hold(1)
	first := startTurn(gw, ana, mustSession(t, store, "ws_ana_1", "principal:m_ana", "websocket"), "one", &recordingSink{})
	waitEntered(t, p, 1)
	sink := &waitSinkRecorder{}
	second := startTurn(gw, ana, mustSession(t, store, "ws_ana_2", "principal:m_ana", "websocket"), "two", sink)
	waitForCond(t, "the notice", func() bool { return len(sink.told()) > 0 })
	p.release(1)
	turnDone(t, first)
	turnDone(t, second)
	if got := sink.told(); got[0].Reason != ai.WaitOwnChat || got[len(got)-1] != (ai.WaitStatus{}) {
		t.Fatalf("told %+v", got)
	}
}

// Four slots; the owner runs ten sub-agents, two members chat and a nightly
// job is due: the members come next, the job last and with its wait in its
// run record, and every slot is free at the end.
func TestTurnWait_BusyHousehold(t *testing.T) {
	gw, store, p := slowModelGateway(t, 4)
	enableTestMembers(t, gw, "m_ana", "m_bo")
	gw.setLifecycleCtx(context.Background())
	for n := 1; n <= 13; n++ {
		p.hold(n)
	}
	ownerCtx := principal.With(ai.WithLive(context.Background()), principal.Owner)
	for i := range 10 {
		if _, err := gw.SpawnSubAgent(ownerCtx, fmt.Sprintf("sub %d", i), "", "", "", 60); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 4; n++ {
		waitEntered(t, p, n)
	}
	job := &scheduler.Job{ID: "nightly", Name: "nightly", Command: "tidy up"}
	jobDone := make(chan error, 1)
	go func() { jobDone <- gw.executeScheduledJob(context.Background(), job) }()
	slot := func() ai.ProviderSlotStats { return gw.ai.ProviderSlots()[0] }
	waitForCond(t, "the job waits", func() bool { return slot().WaitingBackground == 1 && slot().Waiting == 6 })

	var chats []chan *TurnResult
	for _, id := range []string{"m_ana", "m_bo"} {
		m, _ := principal.Member(id)
		chats = append(chats, startTurn(gw, m, mustSession(t, store, "ws_"+id, "principal:"+id, "websocket"), "chat "+id, &recordingSink{}))
	}
	waitForCond(t, "the members wait", func() bool { return slot().Waiting == 8 })
	asked := func(n int) string {
		msgs := p.request(n)
		return msgs[len(msgs)-1].Content
	}
	var order []string
	time.Sleep(1100 * time.Millisecond) // long enough for the job's record
	for n := 1; n <= 13; n++ {
		if n > 4 {
			order = append(order, asked(n))
		}
		p.release(n)
		switch {
		case n+4 < 13:
			waitEntered(t, p, n+4)
		case n == 10: // the job starts once it does not take the last free slot
			waitEntered(t, p, 13)
		}
	}
	for _, c := range chats {
		if res := turnDone(t, c); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	if err := <-jobDone; err != nil {
		t.Fatal(err)
	}
	place := func(what string) int {
		return slices.IndexFunc(order, func(s string) bool { return strings.Contains(s, what) })
	}
	if a, b, j := place("chat m_ana"), place("chat m_bo"), place("tidy up"); a > 1 || b > 1 || a < 0 || b < 0 || j != len(order)-1 {
		t.Fatalf("members at %d and %d, the job at %d of %q", a, b, j, order)
	}
	if job.LastQueuedMs < 1000 {
		t.Fatalf("the job's wait is not in its record: %+v", job)
	}
	waitForCond(t, "all slots free", func() bool { return slot().InFlight == 0 && slot().Waiting == 0 && slot().WaitingBackground == 0 })
}

// /stop ends a turn that waits, and its place in the queue is given up.
func TestTurnWait_StopWhileWaiting(t *testing.T) {
	gw, store, p := slowModelGateway(t, 1)
	p.hold(1)
	first := startTurn(gw, principal.Owner, mustSession(t, store, "ws_1", "u", "websocket"), "one", &recordingSink{})
	waitEntered(t, p, 1)
	second := startTurn(gw, principal.Owner, mustSession(t, store, "ws_2", "u", "websocket"), "two", &recordingSink{})
	waitForCond(t, "the second turn waits", func() bool { return gw.ai.ProviderSlots()[0].Waiting == 1 })
	gw.turns().Stop("ws_2")
	if res := turnDone(t, second); !res.Cancelled {
		t.Fatalf("result = %+v", res)
	}
	if n := gw.ai.ProviderSlots()[0].Waiting; n != 0 {
		t.Fatalf("%d still waiting", n)
	}
	p.release(1)
	turnDone(t, first)
}

// chatEdits is a messaging channel that records what its one message says.
type chatEdits struct {
	channels.StreamingAdapter
	mu   sync.Mutex
	says []string
}

func (c *chatEdits) EditMessageText(_ int64, _ int, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.says = append(c.says, text)
	return nil
}

func (c *chatEdits) last() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.says) == 0 {
		return ""
	}
	return c.says[len(c.says)-1]
}

// A chat's placeholder says it once the wait is long enough, and is itself
// again afterwards; a short wait changes nothing.
func TestTurnWait_Chat(t *testing.T) {
	old := chatWaitDelay
	chatWaitDelay = 30 * time.Millisecond
	t.Cleanup(func() { chatWaitDelay = old })
	gw, store, _ := newTurnTestGateway(t)
	sess, _ := store.GetOrCreateSession("42", "telegram")
	ctx := context.Background()
	sink := func() (*channelTurnSink, *chatEdits) {
		s, c := newChannelTurnSink(gw, tgMsg("x"), sess), &chatEdits{}
		s.streamer, s.chatID, s.placeholderID = c, 42, 7
		return s, c
	}

	s, c := sink()
	s.Waiting(ctx, ai.WaitStatus{Reason: ai.WaitModel, Ahead: 1})
	s.Waiting(ctx, ai.WaitStatus{})
	time.Sleep(3 * chatWaitDelay)
	if got := c.last(); got != "" {
		t.Fatalf("a short wait said %q", got)
	}

	s, c = sink()
	s.Waiting(ctx, ai.WaitStatus{Reason: ai.WaitModel, Ahead: 2})
	waitForCond(t, "the notice", func() bool { return strings.Contains(c.last(), "2 ahead of you") })
	s.Waiting(ctx, ai.WaitStatus{Reason: ai.WaitModel, Ahead: 1, Long: true})
	if got := c.last(); !strings.Contains(got, "1 ahead of you") || !strings.Contains(got, "/stop") {
		t.Fatalf("long wait says %q", got)
	}
	s.Waiting(ctx, ai.WaitStatus{})
	if got := c.last(); got != "..." {
		t.Fatalf("after the wait the placeholder says %q", got)
	}

	s, c = sink() // a later round of the reply
	s.textBuilder.WriteString("So far")
	s.Waiting(ctx, ai.WaitStatus{Reason: ai.WaitProvider})
	waitForCond(t, "the notice", func() bool { return strings.HasPrefix(c.last(), "So far\n\n(") })
	s.Waiting(ctx, ai.WaitStatus{})
	if got := c.last(); got != "So far" {
		t.Fatalf("after the wait: %q", got)
	}

	s, c = sink() // answered by Queued already
	s.Waiting(ctx, ai.WaitStatus{Reason: ai.WaitOwnChat})
	time.Sleep(3 * chatWaitDelay)
	if got := c.last(); got != "" {
		t.Fatalf("own chat said twice: %q", got)
	}
}

func TestModelQueueCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		slot  ai.ProviderSlotStats
		shown bool
		state string
	}{
		{"no limit", ai.ProviderSlotStats{InFlight: 3}, false, ""},
		{"short waits", ai.ProviderSlotStats{Limit: 4, InFlight: 4, Waiting: 1, LongestWaitMs: 2000}, true, "ok"},
		{"long wait now", ai.ProviderSlotStats{Limit: 4, Waiting: 1, LongestWaitMs: 31000}, true, "warn"},
		{"long wait lately", ai.ProviderSlotStats{Limit: 4, LongWaitAgoS: 60}, true, "warn"},
		{"long wait yesterday", ai.ProviderSlotStats{Limit: 4, LongWaitAgoS: 86400}, true, "ok"},
	} {
		c, ok := judgeModelQueue([]ai.ProviderSlotStats{tc.slot})
		if ok != tc.shown || string(c.State) != tc.state {
			t.Errorf("%s: %v %+v", tc.name, ok, c)
		}
	}
}
