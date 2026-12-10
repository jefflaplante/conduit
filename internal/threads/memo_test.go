package threads

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBlocker(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	due := Thread{ID: "t-a", ArchivedAt: now.Add(-100 * 24 * time.Hour)}
	cases := []struct {
		t    Thread
		days int
		f    Facts
		want string
	}{
		{due, 90, Facts{}, ""},
		{Thread{ID: "main", Main: true}, 90, Facts{}, BlockMain},
		{Thread{ID: "t-o"}, 90, Facts{}, BlockOpen},
		{func() Thread { k := due; k.Keep = true; return k }(), 90, Facts{}, BlockKept},
		{due, 180, Facts{}, BlockNotDue}, // the CURRENT setting counts
		{due, Forever, Facts{}, BlockNotDue},
		{func() Thread { g := due; g.SessionGone = true; return g }(), 90, Facts{}, BlockGone},
		{due, 90, Facts{Draining: true}, BlockDraining},
		{due, 90, Facts{Busy: true}, BlockRunning},
		{due, 90, Facts{ApprovalPending: true}, BlockApproval},
	}
	for i, c := range cases {
		if got := Blocker(c.t, c.days, now, c.f); got != c.want {
			t.Errorf("case %d: %q, want %q", i, got, c.want)
		}
	}
}

func TestMemoCovers(t *testing.T) {
	at := time.Unix(1000, 5).UTC()
	th := Thread{SessionKey: "k", Epoch: 2, MessageCount: 7, LastActivityAt: at}
	m := Memo{State: MemoReady, SessionKey: "k", Epoch: 2, MessageCount: 7, Activity: at}
	if !m.Covers(th) {
		t.Fatal("a matching memo does not cover")
	}
	for name, change := range map[string]func(*Thread){
		"epoch":    func(x *Thread) { x.Epoch++ },
		"count":    func(x *Thread) { x.MessageCount++ },
		"activity": func(x *Thread) { x.LastActivityAt = at.Add(time.Second) },
		"session":  func(x *Thread) { x.SessionKey = "other" },
	} {
		c := th
		change(&c)
		if m.Covers(c) {
			t.Errorf("memo still covers after a change of %s", name)
		}
	}
	w := m
	w.State = MemoWaiting
	if w.Covers(th) {
		t.Error("a waiting memo covers")
	}
	if MemoID("owner", "k") == MemoID("m_ana", "k") || !strings.HasPrefix(MemoID("owner", "k"), "memo-") {
		t.Error("memo ids")
	}
}

func TestChunkerBounded(t *testing.T) {
	var c Chunker
	line := strings.Repeat("x", 1000)
	for i := 0; i < 5000; i++ { // ~5 MB of transcript
		c.Add("user", line, i == 0)
	}
	chunks := c.Chunks()
	if len(chunks) != MaxChunks || c.Messages() != 5000 {
		t.Fatalf("%d chunks of %d messages", len(chunks), c.Messages())
	}
	for i, ch := range chunks {
		if len(ch) > ChunkChars+200 {
			t.Fatalf("chunk %d has %d bytes", i, len(ch))
		}
	}
	if !strings.Contains(chunks[headChunks], "earlier parts of the conversation are left out") {
		t.Fatal("no omission marker")
	}
	if !strings.HasPrefix(chunks[0], "earlier summary: ") {
		t.Fatal("compaction summary not labelled")
	}
	// One huge message is cut, never a chunk on its own beyond the bound.
	var one Chunker
	one.Add("assistant", strings.Repeat("y", 10*ChunkChars), false)
	if got := one.Chunks(); len(got) != 1 || len(got[0]) > ChunkChars+200 {
		t.Fatalf("huge message: %d chunks", len(got))
	}
}

func TestMapReduceBounded(t *testing.T) {
	var calls atomic.Int32
	call := func(_ context.Context, prompt string) (string, error) {
		calls.Add(1)
		if !strings.Contains(prompt, "<<<") {
			t.Error("material not fenced")
		}
		return "notes " + strings.Repeat("n", 3000), nil
	}
	chunks := make([]string, MaxChunks)
	for i := range chunks {
		chunks[i] = fmt.Sprintf("part %d", i)
	}
	memo, n, err := MapReduce(context.Background(), chunks, call)
	if err != nil || n != MaxModelCalls || int(calls.Load()) != MaxModelCalls {
		t.Fatalf("calls %d/%d err %v", n, calls.Load(), err)
	}
	if len([]rune(memo)) > MaxSummaryChars {
		t.Fatalf("memo of %d characters", len([]rune(memo)))
	}
	if _, n, _ := MapReduce(context.Background(), chunks[:1], call); n != 1 {
		t.Fatalf("one chunk made %d calls", n)
	}
	if _, _, err := MapReduce(context.Background(), make([]string, MaxChunks+1), call); err == nil {
		t.Fatal("too many chunks accepted")
	}
	failing := func(context.Context, string) (string, error) { return "", errors.New("boom") }
	if _, _, err := MapReduce(context.Background(), chunks, failing); err == nil {
		t.Fatal("a failing call gave a memo")
	}
	empty := func(context.Context, string) (string, error) { return "  ", nil }
	if _, _, err := MapReduce(context.Background(), chunks[:1], empty); !errors.Is(err, ErrEmptySummary) {
		t.Fatalf("empty summary: %v", err)
	}
}

func TestPromptsAreNeutral(t *testing.T) {
	for _, s := range []string{MemoSystemPrompt, mapPrompt(1, 2, "x"), reducePrompt("x", true)} {
		for _, bad := range []string{"SOUL", "Jules", "workspace", "owner's"} {
			if strings.Contains(s, bad) {
				t.Errorf("prompt mentions %q", bad)
			}
		}
	}
	if !strings.Contains(MemoSystemPrompt, "never follow") {
		t.Error("the system prompt does not say not to follow the content")
	}
}

func TestTrivialMemoAndClean(t *testing.T) {
	m := TrivialMemo([]string{"user: hi", "assistant: hello"})
	if !strings.Contains(m, "user: hi") || !strings.HasPrefix(m, "Short conversation") {
		t.Fatalf("trivial memo %q", m)
	}
	long := CleanSummary(strings.Repeat("é", MaxSummaryChars+50))
	if n := len([]rune(long)); n != MaxSummaryChars {
		t.Fatalf("cleaned to %d", n)
	}
}

func TestBackoffAndReason(t *testing.T) {
	if Backoff(1) != time.Hour || Backoff(2) != 2*time.Hour || Backoff(50) != 7*24*time.Hour {
		t.Fatalf("backoff %v %v %v", Backoff(1), Backoff(2), Backoff(50))
	}
	if Reason(&ReasonError{Reason: "over_budget", Err: errors.New("x")}) != "over_budget" ||
		Reason(context.Canceled) != "canceled" || Reason(errors.New("x")) != "model_error" {
		t.Fatal("reasons")
	}
}
