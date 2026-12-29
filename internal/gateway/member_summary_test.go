package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/members"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// answerProvider answers with answer(prompt of the last message) and keeps
// every request.
type answerProvider struct {
	mu     sync.Mutex
	reqs   []*ai.GenerateRequest
	answer func(prompt string) *ai.GenerateResponse
	usage  ai.Usage
}

func (p *answerProvider) Name() string { return "testprov" }
func (p *answerProvider) GenerateResponse(_ context.Context, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, req)
	resp := p.answer(req.Messages[len(req.Messages)-1].PromptText())
	resp.Usage = p.usage
	if resp.FinishReason == "" {
		resp.FinishReason = "stop"
	}
	return resp, nil
}
func (p *answerProvider) all() []*ai.GenerateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*ai.GenerateRequest(nil), p.reqs...)
}

func isSummaryRequest(r *ai.GenerateRequest) bool {
	return len(r.Messages) == 1 && strings.HasPrefix(r.Messages[0].Content, memberSummaryRule)
}

const goodSummary = "Alice plans a trip to Lisbon in May, prefers trains, and asked which week is cheapest. Still open: the hotel."

func newSummaryGateway(t *testing.T) (*modelGateway, *answerProvider, string) {
	t.Helper()
	g := newMemberModelGateway(t)
	setTestMemberMemory(t, g.root, "m_ana", true)
	p := &answerProvider{usage: ai.Usage{PromptTokens: 100_000, TotalTokens: 100_000}, answer: func(prompt string) *ai.GenerateResponse {
		if strings.HasPrefix(prompt, memberSummaryRule) {
			return &ai.GenerateResponse{Content: goodSummary}
		}
		return &ai.GenerateResponse{Content: "ok"}
	}}
	g.ai.RegisterProvider("testprov", p)
	g.say("m_ana", "hello") // creates and stamps the session
	key := "ws_m_ana"
	for i := 0; i < 40; i++ {
		if _, err := g.sessions.AddMessage(key, []string{"user", "assistant"}[i%2], fmt.Sprintf("old-%02d %s", i, strings.Repeat("x", 1000)), nil); err != nil {
			t.Fatal(err)
		}
	}
	return g, p, key
}

// Older messages are folded step by step into a summary, on the member's
// ledger, with a bare prompt; every message stays stored; the next prompt
// carries the summary and the messages after it only.
func TestMemberSummary_FoldsBesideTheMessages(t *testing.T) {
	g, p, key := newSummaryGateway(t)
	before := memberDaySpend(t, g.Gateway, "m_ana")
	stored, _ := g.sessions.GetMessages(key, 1000)
	g.summariseMemberSession(mustMember(t, "m_ana"), key)

	calls := 0
	for _, r := range p.all() {
		if !isSummaryRequest(r) {
			continue
		}
		calls++
		if len(r.Tools) != 0 || len(r.Messages[0].Content) > memberSummaryChunk+memberSummaryMax+2000 {
			t.Fatalf("summary request: %d tools, %d characters", len(r.Tools), len(r.Messages[0].Content))
		}
		if calls > 1 && !strings.Contains(r.Messages[0].Content, goodSummary) {
			t.Fatal("a later step does not carry the summary so far")
		}
	}
	if calls < 3 {
		t.Fatalf("%d steps", calls)
	}
	if got := memberDaySpend(t, g.Gateway, "m_ana") - before; !near(got, 0.1*float64(calls)) {
		t.Fatalf("charged %v for %d calls", got, calls)
	}
	if after, _ := g.sessions.GetMessages(key, 1000); len(after) != len(stored) {
		t.Fatalf("%d messages left of %d", len(after), len(stored))
	}
	sum, ok := sessions.MemberSummaryOf(mustContextSession(t, g.sessions, key))
	if !ok || sum.Text != goodSummary || sum.Count < 25 {
		t.Fatalf("summary = %+v", sum)
	}

	g.say("m_ana", "and now?")
	reqs := p.all()
	last := reqs[len(reqs)-1].Messages
	if countContaining(last, "assistant", goodSummary) != 1 || countContaining(last, "user", "old-00") != 0 || countContaining(last, "assistant", "old-39") != 1 {
		t.Fatal("the prompt does not carry the summary in the place of the older messages")
	}

	// Nothing new to fold: no call.
	n := len(p.all())
	g.summariseMemberSession(mustMember(t, "m_ana"), key)
	if len(p.all()) != n {
		t.Fatal("a second run asked the model again")
	}

	// Memory off: the prompt is as it was without a summary.
	setTestMemberMemory(t, g.root, "m_ana", false)
	g.say("m_ana", "still there?")
	reqs = p.all()
	if countContaining(reqs[len(reqs)-1].Messages, "assistant", goodSummary) != 0 {
		t.Fatal("the summary is used with memory off")
	}
	setTestMemberMemory(t, g.root, "m_ana", true)

	// A reset takes the summary with the messages.
	if err := g.sessions.ClearSessionMessages(key); err != nil {
		t.Fatal(err)
	}
	if _, ok := sessions.MemberSummaryOf(mustContextSession(t, g.sessions, key)); ok {
		t.Fatal("the summary survived a reset")
	}
}

// An answer that cannot be used changes nothing, and the session is not
// tried again at once.
func TestMemberSummary_UnusableAnswers(t *testing.T) {
	for name, resp := range map[string]*ai.GenerateResponse{
		"empty":     {},
		"truncated": {Content: goodSummary, FinishReason: "length"},
		"tool call": {Content: goodSummary, ToolCalls: []ai.ToolCall{{ID: "1", Name: "Brain"}}},
		"refusal":   {Content: "I'm sorry, but I cannot help with that request because it holds private data."},
		"echo":      {Content: "SUMMARY SO FAR: " + goodSummary},
		"short":     {Content: "A long talk about a trip."},
		"huge":      {Content: strings.Repeat("Alice likes trains. ", 1000)},
	} {
		t.Run(name, func(t *testing.T) {
			g, p, key := newSummaryGateway(t)
			p.answer = func(string) *ai.GenerateResponse { r := *resp; return &r }
			n := len(p.all())
			g.summariseMemberSession(mustMember(t, "m_ana"), key)
			g.summariseMemberSession(mustMember(t, "m_ana"), key)
			if got := len(p.all()) - n; got != 1 {
				t.Fatalf("%d calls", got)
			}
			if s, ok := sessions.MemberSummaryOf(mustContextSession(t, g.sessions, key)); ok {
				t.Fatalf("stored %+v", s)
			}
		})
	}
	if _, err := checkMemberSummary(threads.Answer{Text: goodSummary}, strings.Repeat("a fact. ", 100)); err == nil {
		t.Fatal("a summary that lost most of the old one was accepted")
	}
}

// Nobody else's session, no disabled member, no member over budget.
func TestMemberSummary_Refused(t *testing.T) {
	g, p, key := newSummaryGateway(t)
	n := len(p.all())
	mustSession(t, g.sessions, "own", "u", "websocket")
	g.summariseMemberSession(mustMember(t, "m_ana"), "own")
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Memory: true, DailyUSD: 0.01})
	g.summariseMemberSession(mustMember(t, "m_ana"), key)
	setMemberDisabled(t, g.root, "m_ana")
	g.memberSummaries = memberSummaryState{}
	g.summariseMemberSession(mustMember(t, "m_ana"), key)
	if len(p.all()) != n {
		t.Fatalf("%d calls", len(p.all())-n)
	}
}

// waitForMemberSummary waits until no job summarises key. A job that a turn
// started goes on after its first saved step; left running, it writes to
// the member's ledger while the test's directory is being removed.
func waitForMemberSummary(t *testing.T, g *Gateway, key string) {
	t.Helper()
	waitForCond(t, "the summary job to end", func() bool {
		s := &g.memberSummaries
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.running[key]
	})
}

// A member's turn over the threshold starts the summary; the owner's
// compaction never sees the session.
func TestMemberSummary_StartsAfterALongTurn(t *testing.T) {
	g, _, key := newSummaryGateway(t)
	fc := &fakeCompactor{threshold: 50_000, compacted: make(chan string, 1)}
	g.turns().compactor = fc
	g.say("m_ana", "one more")
	waitForCond(t, "the summary", func() bool {
		s, err := g.sessions.GetSession(key)
		if err != nil {
			return false
		}
		_, ok := sessions.MemberSummaryOf(s)
		return ok
	})
	waitForMemberSummary(t, g.Gateway, key)
	select {
	case <-fc.compacted:
		t.Fatal("the owner's compaction ran on a member's session")
	default:
	}
}
