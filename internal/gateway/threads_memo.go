package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"conduit/internal/ai"
	"conduit/internal/brain"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/searchdb"
	"conduit/internal/sessions"
	"conduit/internal/threads"
	"conduit/internal/tools/types"
)

// Retention with memos (owner decision 8): the gateway's side of
// threads.Pruner. An archived thread past its principal's retention is
// deleted only after a memo of it is committed (threads/prune.go); this
// file supplies what only the gateway knows (running turns, approvals,
// draining), the summariser (side model calls under the thread's
// principal: a member's charged to the member's ledger and refused over
// budget, the owner's under a daily cap), the Brain copy, and what happens
// after a deletion.
//
// Cost model: a thread with fewer than three user/assistant messages gets
// a memo without a model call. Any other memo makes at most
// threads.MaxModelCalls calls (one per transcript chunk of 16,000
// characters, at most 12 chunks, plus one reduce call), each answering at
// most memoMaxTokens. At most threads.memo_max_per_run model memos are
// written per run; the owner's calls stop at threads.memo_daily_usd per
// UTC day (checked before every call, spend recorded after every call);
// a member's calls are admitted like a member turn and stop when the
// member's budget is reached.

// memoMaxTokens bounds one summariser answer.
const memoMaxTokens = 1500

// memoBrainMaxChars keeps a memo inside a member Brain's value limit.
const memoBrainMaxChars = memberBrainMaxValue - 100

// threadGate implements threads.Gate.
type threadGate struct{ g *Gateway }

func (tg threadGate) Facts(sessionKey string) threads.Facts {
	g := tg.g
	f := threads.Facts{Draining: g.draining()}
	if g.ws != nil {
		f.Busy = g.turns().Busy(sessionKey)
	}
	if g.approvals != nil {
		f.ApprovalPending = len(g.approvals.Pending(sessionKey)) > 0
	}
	return f
}

// memoSummarizer implements threads.Summarizer.
type memoSummarizer struct{ g *Gateway }

func refuse(reason string, err error) error { return &threads.ReasonError{Reason: reason, Err: err} }

// memoRoute is the provider and model memo calls use.
func (g *Gateway) memoRoute() (provider, model string) {
	model = ""
	if g.config != nil {
		model = strings.TrimSpace(g.config.Threads.MemoModel)
	}
	if model == "" {
		model = g.ai.DefaultModel()
	}
	provider = g.ai.ResolveProviderForModel(model)
	if provider == "" {
		provider = g.ai.DefaultProviderName()
	}
	return provider, model
}

func (s memoSummarizer) Open(ctx context.Context, principalID string) (threads.MemoSession, error) {
	g := s.g
	if g.ai == nil {
		return nil, refuse("no_model", errors.New("no AI router"))
	}
	if g.draining() {
		return nil, refuse(threads.BlockDraining, errors.New("the gateway is draining"))
	}
	p, err := principal.Parse(principalID)
	if err != nil || !(p.IsOwner() || p.IsMember()) {
		return nil, refuse("principal", fmt.Errorf("no memos for %q", principalID))
	}
	provider, model := g.memoRoute()
	// An unpriced model's cost can be neither capped nor charged.
	if _, priced := g.ai.TurnCost(provider, model, ai.Usage{PromptTokens: 1}); !priced {
		return nil, refuse("unpriced_model", fmt.Errorf("model %q has no price", model))
	}
	sess := &memoSession{g: g, p: p, provider: provider, model: model}
	if p.IsOwner() {
		sess.cap = g.config.Threads.EffectiveMemoDailyUSD()
		if sess.cap <= 0 {
			return nil, refuse("owner_memos_off", errors.New("threads.memo_daily_usd is 0"))
		}
		if err := sess.checkOwnerCap(ctx); err != nil {
			return nil, err
		}
		return sess, nil
	}
	mem, release, err := gatewayTurnMembers{g}.AdmitMemberTurn(p, model)
	if err != nil {
		switch {
		case errors.Is(err, members.ErrDailyBudget), errors.Is(err, members.ErrMonthlyBudget):
			return nil, refuse("over_budget", err)
		case errors.Is(err, members.ErrBusy):
			return nil, refuse("member_busy", err)
		case errors.Is(err, members.ErrModel):
			return nil, refuse("model_not_allowed", err)
		}
		return nil, refuse("member_refused", err)
	}
	sess.member, sess.release = mem, release
	return sess, nil
}

// memoSession is one memo's calls for one principal.
type memoSession struct {
	g               *Gateway
	p               principal.Principal
	provider, model string
	cap             float64 // owner daily cap (USD)
	member          members.Member
	release         func()
	cost            float64
}

func memoDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

func (s *memoSession) checkOwnerCap(ctx context.Context) error {
	spent, err := s.g.threadsSvc.store.MemoSpend(ctx, principal.OwnerID, memoDay(time.Now()))
	if err != nil {
		return refuse("store_error", err)
	}
	if spent >= s.cap {
		return refuse("daily_cap", fmt.Errorf("memo spend today $%.2f of $%.2f", spent, s.cap))
	}
	return nil
}

func (s *memoSession) Call(ctx context.Context, prompt string) (string, error) {
	g := s.g
	if g.draining() {
		return "", refuse(threads.BlockDraining, errors.New("the gateway is draining"))
	}
	if s.p.IsOwner() {
		if err := s.checkOwnerCap(ctx); err != nil {
			return "", err
		}
	} else if g.members.OverBudget(s.member, s.cost) {
		return "", refuse("over_budget", errors.New("the member's budget is reached"))
	}
	ctx = principal.With(ctx, s.p)
	resp, err := g.ai.GenerateSideCall(ctx, s.provider, &ai.GenerateRequest{
		Messages:  []ai.ChatMessage{{Role: "user", Content: threads.MemoSystemPrompt + "\n\n" + prompt}},
		Model:     s.model,
		MaxTokens: memoMaxTokens,
	})
	if resp != nil {
		s.cost += resp.Usage.CostUSD
		if s.p.IsOwner() && resp.Usage.CostUSD > 0 {
			if serr := g.threadsSvc.store.AddMemoSpend(ctx, principal.OwnerID, memoDay(time.Now()), resp.Usage.CostUSD); serr != nil {
				g.logger.Warn("threads: memo spend not recorded", "error", serr)
			}
		}
	}
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

func (s *memoSession) Model() string { return s.model }

func (s *memoSession) Close() float64 {
	if s.p.IsMember() {
		gatewayTurnMembers{s.g}.MemberTurnCost(s.p, s.cost)
		if s.release != nil {
			s.release()
		}
	}
	return s.cost
}

// memoBrain implements threads.BrainWriter: the owner's memos go to the
// owner's Brain, a member's to that member's own Brain only while their
// memory is on. Never across.
type memoBrain struct{ g *Gateway }

func (b memoBrain) WriteMemo(ctx context.Context, principalID, key, text string) error {
	g := b.g
	p, err := principal.Parse(principalID)
	if err != nil {
		return threads.ErrNoBrain
	}
	if p.IsOwner() {
		if g.cognition == nil || g.cognition.Brain == nil {
			return threads.ErrNoBrain
		}
		return g.cognition.Brain.Store(brain.WithUserID(ctx, "system"), key, text, brain.TierLongTerm, "system:thread_memo")
	}
	if !p.IsMember() || g.memberStores == nil {
		return threads.ErrNoBrain
	}
	mem, err := g.memberFor(p)
	if err != nil || !mem.MemoryOn() {
		return threads.ErrNoBrain
	}
	mb := g.memberStores.For(p).Brain
	if mb == nil {
		return threads.ErrNoBrain
	}
	if r := []rune(text); len(r) > memoBrainMaxChars {
		text = string(r[:memoBrainMaxChars])
	}
	return mb.Store(principal.With(ctx, p), key, text, types.BrainTierLongTerm, "thread_memo")
}

// deleteMemoBrain removes a memo's Brain copy from its principal's Brain.
func (g *Gateway) deleteMemoBrain(ctx context.Context, m threads.Memo) {
	if m.BrainKey == "" {
		return
	}
	p, err := principal.Parse(m.Principal)
	if err != nil {
		return
	}
	var derr error
	switch {
	case p.IsOwner() && g.cognition != nil && g.cognition.Brain != nil:
		derr = g.cognition.Brain.Delete(brain.WithUserID(ctx, "system"), m.BrainKey)
	case p.IsMember() && g.memberStores != nil:
		if mb := g.memberStores.For(p).Brain; mb != nil {
			derr = mb.Delete(principal.With(ctx, p), m.BrainKey)
		}
	}
	if derr != nil {
		g.logger.Warn("threads: memo's Brain copy not deleted", "principal", m.Principal, "memo", m.ID, "error", derr)
	}
}

// deleteThreadSession is the session deletion of a retention delete.
func (g *Gateway) deleteThreadSession(ctx context.Context, tx *sql.Tx, key string) error {
	tables, err := sessions.DetectDependentTables(ctx, tx)
	if err != nil {
		return err
	}
	return sessions.DeleteSessionWithSurfaceTx(ctx, tx, key, tables)
}

// threadPruner builds the bounded retention routine.
func (g *Gateway) threadPruner(dryRun bool) *threads.Pruner {
	svc := g.threadsSvc
	return &threads.Pruner{
		Store:         svc.store,
		Gate:          threadGate{g},
		Summarizer:    memoSummarizer{g},
		Brain:         memoBrain{g},
		Days:          svc.retentionDays,
		MaxModelMemos: g.config.Threads.EffectiveMemoMaxPerRun(),
		DeleteSession: g.deleteThreadSession,
		Locked: func(fn func()) {
			svc.mu.Lock()
			defer svc.mu.Unlock()
			fn()
		},
		Deleted: g.threadDeletedByRetention,
		Logf: func(format string, args ...any) {
			g.logger.Warn(fmt.Sprintf(format, args...))
		},
		DryRun: dryRun,
	}
}

// threadDeletedByRetention runs after a retention delete committed (svc.mu
// held): the session's search.db rows and in-memory surface and policy go,
// and the principal's devices are told.
func (g *Gateway) threadDeletedByRetention(t threads.Thread, rev int64) {
	ctx := context.Background()
	if g.search != nil && g.search.SearchDB != nil {
		if _, err := searchdb.PurgeSessionMessages(ctx, g.search.SearchDB.DB(), []string{t.SessionKey}); err != nil {
			g.logger.Warn("threads: search rows of a deleted thread not purged", "thread", t.ID, "error", err)
		}
	}
	if g.surface != nil {
		g.surface.Store().Drop(t.SessionKey)
	}
	if g.ws != nil {
		g.ws.disconnect.set(t.SessionKey, false, 0)
	}
	g.logger.Info("threads: archived thread deleted after its memo", "thread", t.ID, "principal", t.Principal)
	g.deliverThreadOpLocked(t.Principal, &protocol.ThreadOp{Op: protocol.ThreadOpRemove, Rev: rev, ID: t.ID, Reason: "expired"})
}

// threadRetentionRun runs the retention routine once (start, daily). Runs
// never overlap; a run in progress makes this one a no-op.
func (g *Gateway) threadRetentionRun(ctx context.Context) threads.Report {
	svc := g.threadsSvc
	if !svc.pruneMu.TryLock() {
		return threads.Report{}
	}
	defer svc.pruneMu.Unlock()
	rep, err := g.threadPruner(false).Run(ctx)
	if err != nil {
		g.logger.Warn("threads: retention run failed", "error", err)
		return rep
	}
	for _, it := range rep.Items {
		g.logger.Debug("threads: retention", "thread", it.ThreadID, "principal", it.Principal, "action", it.Action, "reason", it.Reason)
	}
	if rep.Due > 0 {
		g.logger.Info("threads: retention run", "due", rep.Due, "deleted", rep.Deleted,
			"memos_written", rep.MemosWritten, "model_memos", rep.ModelMemos)
	}
	return rep
}
