package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/reflection"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

const goodNote = "```json\n" + `{"working_on":["Planning the Lisbon trip"],"open_loops":["Book the hotel"],
"resume_hint":"Ask which week she chose.","lessons":["Give prices in euros."],"extra":1}` + "\n```"

// newReflectionGateway is a member m_ana with memory, a conversation of 40
// messages, and reflection and session state on.
func newReflectionGateway(t *testing.T) (*modelGateway, *answerProvider, string) {
	t.Helper()
	g, p, key := newSummaryGateway(t)
	g.config.Brain = config.BrainConfig{Enabled: true, RecencyWeight: 0.3,
		SessionState: config.SessionStateConfig{Enabled: true, IdleDistill: true}}
	g.memberStores = newMemberStores(g.config, g.members, g.sessions, g.auditMember, newTestLogger())
	t.Cleanup(g.memberStores.Close)
	g.cognition.SessionReflector = reflection.NewSessionReflector(nil)
	g.cognition.FarewellDetector = reflection.NewFarewellDetector()
	g.cognition.memberReflect = g.memberReflect
	p.answer = func(prompt string) *ai.GenerateResponse {
		if strings.HasPrefix(prompt, "You write a handoff note") {
			return &ai.GenerateResponse{Content: goodNote}
		}
		return &ai.GenerateResponse{Content: "ok"}
	}
	return g, p, key
}

func (g *modelGateway) noteSession(t *testing.T, key string) {
	t.Helper()
	s := mustContextSession(t, g.sessions, key)
	if job := g.memberReflectionJob(mustMember(t, "m_ana"), s); job != nil {
		job()
	}
}

// A conversation's end leaves the state and the lessons in the member's own
// files, charged to them, once; the next prompt carries them, the recalled
// facts do not.
func TestMemberReflection_NotesAConversation(t *testing.T) {
	g, p, key := newReflectionGateway(t)
	ana, ctx := mustMember(t, "m_ana"), context.Background()
	before := memberDaySpend(t, g.Gateway, "m_ana")
	n := len(p.all())
	g.noteSession(t, key)
	g.noteSession(t, key)
	reqs := p.all()[n:]
	if len(reqs) != 1 || len(reqs[0].Messages) != 1 || len(reqs[0].Tools) != 0 || len(reqs[0].Messages[0].Content) > memberReflectChars+3000 {
		t.Fatalf("%d requests", len(reqs))
	}
	if got := memberDaySpend(t, g.Gateway, "m_ana") - before; !near(got, 0.1) {
		t.Fatalf("charged %v", got)
	}
	if st := g.memberStores.MemberSessionState(ctx, ana); !strings.Contains(st, "Book the hotel") || strings.Contains(st, "extra") {
		t.Fatalf("state = %s", st)
	}
	info, err := os.Stat(filepath.Join(g.root, "members", "m_ana", memberStateFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", info, err)
	}
	if l := g.memberStores.MemberLessons(ctx, ana, 5); len(l) != 1 || l[0].Value != "Give prices in euros." {
		t.Fatalf("lessons = %+v", l)
	}
	if h := g.memberStores.MemberHighlights(ctx, ana, 5); len(h) != 0 {
		t.Fatalf("a note of the assistant's is shown as theirs: %+v", h)
	}

	// Off: nothing is used or written; the rest of the memory stays.
	if err := g.memberStores.For(ana).Brain.Store(ctx, "tea", "green", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if a := g.memberReflectionCommand(ctx, ana, "/reflection off", "test"); !strings.HasPrefix(a, "It is off.") {
		t.Fatal(a)
	}
	if g.memberStores.MemberSessionState(ctx, ana) != "" || g.memberStores.MemberLessons(ctx, ana, 5) != nil {
		t.Fatal("notes used while off")
	}
	g.memberReflect(principal.With(ctx, ana), func(*reflection.ReflectionStore) { t.Error("a reflection was written while off") })
	if a := g.memberReflectionCommand(ctx, ana, "/reflection delete", "test"); !strings.Contains(a, "are deleted") {
		t.Fatal(a)
	}
	g.memberReflectionCommand(ctx, ana, "/reflection on", "test")
	if g.memberStores.MemberSessionState(ctx, ana) != "" || g.memberStores.MemberLessons(ctx, ana, 5) != nil {
		t.Fatal("notes survived their deletion")
	}
	if h := g.memberStores.MemberHighlights(ctx, ana, 5); len(h) != 1 {
		t.Fatal("deleting the notes deleted a fact of the member's")
	}
}

// Answers that are not the note asked for change nothing, and a model that
// cannot do it is not asked for ever.
func TestMemberReflection_UnusableAnswers(t *testing.T) {
	for name, content := range map[string]string{
		"prose":     "They talked about a trip and still have to book the hotel.",
		"extra":     "Here is the note you asked for:\n" + goodNote,
		"too few":   `{"working_on":["Planning the trip to Lisbon"],"open_loops":[],"resume_hint":"","lessons":["x"]}`,
		"template":  `{"working_on":["..."],"open_loops":["…"],"resume_hint":"...","lessons":[]}`,
		"wrong":     `{"working_on":{"a":1},"open_loops":["b"],"resume_hint":"c","lessons":[]}`,
		"too long":  `{"working_on":["` + strings.Repeat("a", 400) + `"],"open_loops":["b"],"resume_hint":"c","lessons":[]}`,
		"truncated": `{"working_on":["Planning the trip to Lisbon"],"open_loops":["Book`,
	} {
		t.Run(name, func(t *testing.T) {
			g, p, key := newReflectionGateway(t)
			p.answer = func(string) *ai.GenerateResponse { return &ai.GenerateResponse{Content: content} }
			n := len(p.all())
			for i := 0; i < 6; i++ {
				g.noteSession(t, key)
				g.memberReflections.mu.Lock()
				if f, ok := g.memberReflections.failed[key]; ok {
					f.next = time.Time{}
					g.memberReflections.failed[key] = f
				}
				g.memberReflections.mu.Unlock()
			}
			if got := len(p.all()) - n; got != memberReflectTries {
				t.Fatalf("%d calls", got)
			}
			if st := g.memberStores.MemberSessionState(context.Background(), mustMember(t, "m_ana")); st != "" {
				t.Fatalf("stored %s", st)
			}
			if l := g.memberStores.MemberLessons(context.Background(), mustMember(t, "m_ana"), 5); len(l) != 0 {
				t.Fatalf("stored %+v", l)
			}
		})
	}
}

// Nothing is noted, and no model asked, for a member over budget, disabled
// or with memory off, or when the owner has it off.
func TestMemberReflection_Refused(t *testing.T) {
	g, p, key := newReflectionGateway(t)
	n := len(p.all())
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Memory: true, DailyUSD: 0.01})
	g.noteSession(t, key)
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{})
	g.memberConversationEnded(context.Background(), mustContextSession(t, g.sessions, key))
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Memory: true})
	setMemberDisabled(t, g.root, "m_ana")
	g.memberReflections = memberReflectionState{}
	g.noteSession(t, key)
	if len(p.all()) != n {
		t.Fatalf("%d calls", len(p.all())-n)
	}

	g2, p2, key2 := newReflectionGateway(t)
	g2.config.Brain.SessionState.Enabled = false
	g2.cognition.SessionReflector = nil
	n = len(p2.all())
	g2.noteSession(t, key2)
	g2.reflectOnIdleMembers([]string{key2})
	if len(p2.all()) != n {
		t.Fatal("noted although the owner has it off")
	}
}

// A goodbye in a member's chat adds nothing to their message and is noted
// afterwards; an idle conversation is noted by the sweep; neither reaches
// the owner's store.
func TestMemberReflection_GoodbyeAndIdle(t *testing.T) {
	g, p, _ := newReflectionGateway(t)
	ana, ctx := mustMember(t, "m_ana"), context.Background()
	g.say("m_ana", "goodbye")
	waitForCond(t, "the note", func() bool { return g.memberStores.MemberSessionState(ctx, ana) != "" })
	for _, r := range p.all() {
		for _, m := range r.Messages {
			if strings.Contains(m.Content, "SESSION STATE HANDOFF") || strings.Contains(m.Content, "[System:") {
				t.Fatal("something was added to the member's message")
			}
		}
	}
	if n := memberFacts(t, g.memberStores, ana, `SELECT COUNT(*) FROM brain_reflections WHERE type='session_summary'`); n != 1 {
		t.Fatalf("%d session summaries in the member's store", n)
	}

	g2, _, key2 := newReflectionGateway(t)
	g2.reflectOnIdleMembers([]string{key2, "nobody"})
	waitForCond(t, "the idle note", func() bool { return g2.memberStores.MemberSessionState(ctx, ana) != "" })
}

// A member's tool outcomes go to the member's own brain.db.
func TestMemberReflection_ToolOutcomes(t *testing.T) {
	g, _, _ := newReflectionGateway(t)
	ana := mustMember(t, "m_ana")
	engine := tools.NewExecutionEngine(tools.NewRegistry(config.ToolsConfig{}), 1, time.Second, 0)
	c := &g.cognition
	owner := newTestBrainForGateway(t)
	c.Brain = owner
	c.initReflection(g.config, engine, newTestLogger())
	_, _ = engine.ExecuteToolCalls(principal.With(context.Background(), ana), []ai.ToolCall{{ID: "1", Name: "WebSearch"}})
	if n := memberFacts(t, g.memberStores, ana, `SELECT COUNT(*) FROM brain_reflections WHERE tool='WebSearch'`); n != 1 {
		t.Fatalf("%d rows in the member's store", n)
	}
	var n int
	if err := owner.DB().QueryRow(`SELECT COUNT(*) FROM brain_reflections`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows in the owner's store (%v)", n, err)
	}
}
