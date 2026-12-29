package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"conduit/internal/ai"
	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/searchdb"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// Retention with memos (owner decision 8): the gateway's side of
// threads.Pruner. It supplies what only the gateway knows (running turns,
// approvals, draining), the summariser (side calls under the thread's
// principal: a member's charged to the member's ledger and refused over
// budget, without taking the member's turn slot; the owner's under a
// daily cap), the Brain copy (brain_memo.go), the search purge and the
// audit log.
//
// Cost model: a transcript up to threads.VerbatimChars is its own memo
// (no call). A longer one costs one call per 16,000-character chunk of
// it, plus one per group of notes at each level above, plus one final
// call; every call answers at most memoMaxTokens. A run makes at most
// threads.memo_max_calls_per_run calls; the owner's calls stop at
// threads.memo_daily_usd per UTC day (checked before every call, spend
// recorded after every call, failed calls that report usage included); a
// member's stop at the member's budget. A summary that stops part way
// continues at the next run.

// memoMaxTokens bounds one summariser answer.
const memoMaxTokens = 1500

// memoProviderTypes are the provider types that only generate text. Any
// other (claude-code runs tools) is refused unsupported_provider.
var memoProviderTypes = map[string]bool{"anthropic": true, "openai": true, "ollama": true}

// threadRetentionDelay is how long after start the first retention run
// waits (the server is serving by then).
var threadRetentionDelay = 10 * time.Minute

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

// memoRoute is the provider and model memo calls use: threads.memo_model,
// else the model the principal's turns run on (own is a member's own model,
// "" = none).
func (g *Gateway) memoRoute(own string) (provider, model string) {
	if g.config != nil {
		model = strings.TrimSpace(g.config.Threads.MemoModel)
	}
	if model == "" && own != "" {
		s := withMemberModel(g.ai, &sessions.Session{}, members.Member{Limits: members.Limits{Model: own}})
		return s.Context["provider"], s.Context["model"]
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
	// A member: active and allowed this model, within budget. A memo is
	// not a turn: it takes no turn slot and counts toward no turn rate,
	// so a member who is chatting does not hold it up.
	var mem members.Member
	if p.IsMember() {
		if mem, err = g.memberFor(p); err != nil {
			return nil, refuse("member_refused", err)
		}
	}
	provider, model := g.memoRoute(mem.Limits.Model)
	if meta, ok := g.ai.GetProviderMeta(provider); !ok || !memoProviderTypes[meta.Type] {
		return nil, refuse(threads.ReasonUnsupported, fmt.Errorf("provider %q does not only generate text", provider))
	}
	// An unpriced model's cost can be neither capped nor charged.
	if _, priced := g.ai.TurnCost(provider, model, ai.Usage{PromptTokens: 1}); !priced {
		return nil, refuse("unpriced_model", fmt.Errorf("model %q has no price", model))
	}
	sess := &memoSession{g: g, p: p, provider: provider, model: model, free: g.ai.FreeModel(provider, model)}
	if p.IsOwner() {
		sess.cap = g.config.Threads.EffectiveMemoDailyUSD()
		if sess.cap <= 0 {
			return nil, refuse("owner_memos_off", errors.New("threads.memo_daily_usd is 0"))
		}
		if err := sess.checkBudget(ctx); err != nil {
			return nil, err
		}
		return sess, nil
	}
	if lim := mem.Limits; !lim.ModelAllowed(model) && !lim.ModelAllowed(provider+"/"+model) {
		return nil, refuse("model_not_allowed", fmt.Errorf("%w (%s)", members.ErrModel, model))
	}
	sess.member = mem
	if err := sess.checkBudget(ctx); err != nil {
		return nil, err
	}
	return sess, nil
}

// memoSession is one memo's calls for one principal.
type memoSession struct {
	g               *Gateway
	p               principal.Principal
	provider, model string
	cap             float64 // owner daily cap (USD)
	member          members.Member
	free            bool // the model costs nothing: no budget is asked
	maxTokens       int  // bound on one answer (0 = memoMaxTokens)
	cost            float64
}

func memoDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// today is the memo spend day by the trusted clock (a wall clock set
// ahead or back cannot open a fresh day's cap).
func (s *memoSession) today() string {
	if c := s.g.threadsSvc.clock; c != nil {
		return memoDay(c.Now())
	}
	return memoDay(time.Now())
}

// checkBudget refuses (reason budget) once the owner's daily cap or the
// member's budget is reached. Spend is recorded after every call, so
// nothing is running. A free model needs no budget.
func (s *memoSession) checkBudget(ctx context.Context) error {
	if s.free {
		return nil
	}
	if s.p.IsMember() {
		if s.g.members.OverBudget(s.member, 0) {
			return refuse(threads.ReasonBudget, errors.New("the member's budget is reached"))
		}
		return nil
	}
	spent, err := s.g.threadsSvc.store.MemoSpend(ctx, principal.OwnerID, s.today())
	if err != nil {
		return refuse(threads.ReasonStoreError, err)
	}
	if spent >= s.cap {
		return refuse(threads.ReasonBudget, fmt.Errorf("memo spend today $%.2f of $%.2f", spent, s.cap))
	}
	return nil
}

// charge records usd: the owner's memo spend or the member's ledger. It
// runs on a context that survives cancellation.
func (s *memoSession) charge(ctx context.Context, usd float64) {
	if usd <= 0 {
		return
	}
	s.cost += usd
	if s.p.IsMember() {
		gatewayTurnMembers{s.g}.MemberTurnCost(s.p, usd)
		return
	}
	if err := s.g.threadsSvc.store.AddMemoSpend(context.WithoutCancel(ctx), principal.OwnerID, s.today(), usd); err != nil {
		s.g.logger.Warn("threads: memo spend not recorded", "error", err)
	}
}

func (s *memoSession) Call(ctx context.Context, prompt string) (threads.Answer, error) {
	g := s.g
	if g.draining() {
		return threads.Answer{}, refuse(threads.BlockDraining, errors.New("the gateway is draining"))
	}
	if err := s.checkBudget(ctx); err != nil {
		return threads.Answer{}, err
	}
	// One user message: no system prompt, no tools, no history.
	resp, err := g.ai.GenerateSideCall(ai.WithBackground(principal.With(ctx, s.p)), s.provider, &ai.GenerateRequest{
		Messages:  []ai.ChatMessage{{Role: "user", Content: prompt}},
		Model:     s.model,
		MaxTokens: s.answerTokens(),
	})
	switch {
	case resp != nil && (err == nil || resp.Usage.PromptTokens+resp.Usage.CompletionTokens > 0):
		usd := resp.Usage.CostUSD
		if err != nil {
			// A failed call that still reports usage is charged too.
			usd, _ = g.ai.TurnCost(s.provider, s.model, resp.Usage)
		}
		s.charge(ctx, usd)
	case err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		// Cancelled with no usage reported: the provider may still have
		// done the work. Charge an estimate from the request size (about
		// four characters a token) and a full answer.
		usd, _ := g.ai.TurnCost(s.provider, s.model, memoEstimate(prompt, s.answerTokens()))
		s.charge(ctx, usd)
	}
	if err != nil {
		return threads.Answer{}, err
	}
	if len(resp.ToolCalls) > 0 {
		return threads.Answer{}, fmt.Errorf("%w: tool calls", threads.ErrBadOutput)
	}
	stop := resp.StopReason
	if stop == "" {
		stop = resp.FinishReason
	}
	return threads.Answer{Text: resp.Content, Stop: stop, Partial: resp.Partial}, nil
}

// memoEstimate is the usage charged for a cancelled call that reported
// none: the prompt at about four characters a token and a full answer.
func memoEstimate(prompt string, answer int) ai.Usage {
	in := len(prompt)/4 + 1
	return ai.Usage{PromptTokens: in, CompletionTokens: answer, TotalTokens: in + answer}
}

func (s *memoSession) answerTokens() int {
	if s.maxTokens > 0 {
		return s.maxTokens
	}
	return memoMaxTokens
}

func (s *memoSession) Model() string  { return s.model }
func (s *memoSession) Cost() float64  { return s.cost }
func (s *memoSession) Close() float64 { return s.cost }

// deleteThreadSession is the session deletion of a retention delete.
func (g *Gateway) deleteThreadSession(ctx context.Context, tx *sql.Tx, key string) error {
	tables, err := sessions.DetectDependentTables(ctx, tx)
	if err != nil {
		return err
	}
	return sessions.DeleteSessionWithSurfaceTx(ctx, tx, key, tables)
}

// purgeThreadSearch drops a deleted session's search.db rows. It fails
// closed: with search configured or a search.db file present but no open
// index, the purge is not done (and is retried at the next run).
func (g *Gateway) purgeThreadSearch(ctx context.Context, key string) error {
	if g.search != nil && g.search.SearchDB != nil {
		_, err := searchdb.PurgeSessionMessages(ctx, g.search.SearchDB.DB(), []string{key})
		return err
	}
	if g.config != nil {
		if g.config.Search.IsEnabled() {
			return errors.New("search is configured but its index is not open")
		}
		path := searchdb.ResolvePath(g.config.Search.Path, auth.ResolveDatabasePath(g.config))
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("a search index exists at %s but is not open", path)
		}
	}
	return nil
}

// auditThreadEvent appends ev to <data_dir>/logs/threads.jsonl (the file
// the CLI writes too).
func (g *Gateway) auditThreadEvent(ev map[string]any) error {
	dataDir := ""
	if g.config != nil {
		dataDir = g.config.DataDir
	}
	dd, err := datadir.New(dataDir)
	if err == nil {
		err = threads.AppendAudit(filepath.Join(dd.Root(), "logs"), ev)
	}
	if err != nil && g.logger != nil {
		g.logger.Warn("threads: audit line not written", "error", err)
	}
	return err
}

// drainThreadOutbox does the work deletions queued (search purge, Brain
// copy and its removal, audit lines); what fails stays queued for the
// next run.
func (g *Gateway) drainThreadOutbox(ctx context.Context) {
	b := memoBrain{g}
	res, err := g.threadSvc().store.DrainOutbox(ctx, threads.OutboxHandlers{
		Purge: g.purgeThreadSearch,
		BrainWrite: func(ctx context.Context, m threads.Memo) error {
			return b.WriteMemo(ctx, m.Principal, threads.MemoBrainKey(m.ID), m)
		},
		BrainDelete: b.DeleteMemo,
		Audit:       g.auditThreadEvent,
	})
	if err != nil || res.Failed > 0 {
		g.logger.Warn("threads: queued work not finished (retried next run)", "failed", res.Failed, "error", err)
	}
}

// sweepThreadSearch removes search.db message rows whose session no
// longer exists (rows a purge missed); it fails closed like the purge.
func (g *Gateway) sweepThreadSearch(ctx context.Context) (int, error) {
	if g.search == nil || g.search.SearchDB == nil {
		if err := g.purgeThreadSearch(ctx, ""); err != nil {
			return 0, err
		}
		return 0, nil
	}
	return searchdb.PurgeOrphanMessages(ctx, g.sessions.DB(), g.search.SearchDB.DB())
}

// threadSummaryReview is threads.summary_review_days.
func (g *Gateway) threadSummaryReview() time.Duration {
	days := config.DefaultSummaryReviewDays
	if g.config != nil {
		days = g.config.Threads.EffectiveSummaryReviewDays()
	}
	return time.Duration(days) * 24 * time.Hour
}

// threadPruner builds the bounded retention routine.
func (g *Gateway) threadPruner(dryRun bool) *threads.Pruner {
	svc := g.threadsSvc
	return &threads.Pruner{
		Store:         svc.store,
		Clock:         svc.clock,
		Mode:          g.config.Threads.EffectiveDeletion(),
		Gate:          threadGate{g},
		Summarizer:    memoSummarizer{g},
		Brain:         memoBrain{g},
		Days:          svc.retentionDays,
		MaxCalls:      g.config.Threads.EffectiveMemoMaxCallsPerRun(),
		DeleteSession: g.deleteThreadSession,
		Locked: func(fn func()) {
			svc.mu.Lock()
			defer svc.mu.Unlock()
			fn()
		},
		Deleted:       g.threadDeletedByRetention,
		Purge:         g.purgeThreadSearch,
		Sweep:         g.sweepThreadSearch,
		Audit:         g.auditThreadEvent,
		SummaryReview: g.threadSummaryReview(),
		Logf: func(format string, args ...any) {
			g.logger.Warn(fmt.Sprintf(format, args...))
		},
		DryRun: dryRun,
	}
}

// threadDeletedByRetention runs after a retention delete committed (svc.mu
// held): the session's in-memory surface and policy go, and the
// principal's devices are told.
func (g *Gateway) threadDeletedByRetention(t threads.Thread, rev int64) {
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
	if rep.Clock != "" {
		// Once per run, until the owner runs accept-clock.
		g.logger.Warn("threads: retention clock anomaly: nothing is deleted until the owner checks the clock and runs `conduit thread retention accept-clock`",
			"clock_anomaly", rep.Clock, "trusted_time", rep.Trusted)
	}
	if rep.Due > 0 || rep.Clock != "" || rep.Purged > 0 || rep.OutboxLeft > 0 || rep.Orphans > 0 {
		g.logger.Info("threads: retention run", "due", rep.Due, "deleted", rep.Deleted, "memos_written", rep.MemosWritten,
			"model_calls", rep.ModelCalls, "clock_anomaly", rep.Clock, "deletion", rep.Mode, "purged", rep.Purged,
			"outbox_left", rep.OutboxLeft, "search_orphans_purged", rep.Orphans)
	}
	return rep
}

// threadDeletionMode is the configured threads.deletion mode.
func (g *Gateway) threadDeletionMode() string {
	if g.config == nil {
		return threads.DeletionOff
	}
	return g.config.Threads.EffectiveDeletion()
}
