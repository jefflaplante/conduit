package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	"conduit/internal/ai"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// Model work done for a household member outside their turns: the summary of
// a long conversation, the state of one that ended. It runs as the member,
// on the member's own model, charged to the member's ledger, with nothing
// but its own prompt (no tools, no system prompt, no history). It waits
// behind every live turn at the model server (ai.WithBackground), and one
// job runs at a time for the whole household.

// memberAnswerTokens bounds one answer. It leaves room for a local model
// that thinks before it writes.
const memberAnswerTokens = 4000

// memberJobTime bounds a job's model calls, waits for the server aside.
const memberJobTime = 10 * time.Minute

// memberJob runs fn once no other member job runs. fn gets p's caller, or
// the job does not run and the reason is returned: a disabled member, a
// reached budget, a model that cannot be used.
func (g *Gateway) memberJob(ctx context.Context, p principal.Principal, fn func(context.Context, *memoSession) error) error {
	return g.memberSlot(ctx, func() error {
		ctx, cancel := ai.WithQueueTimeout(ai.WithBackground(principal.With(ctx, p)), memberJobTime, ai.BackgroundQueueAllowance)
		defer cancel()
		sess, err := g.memberCaller(ctx, p)
		if err != nil {
			return err
		}
		return fn(ctx, sess)
	})
}

// memberSlot runs fn once no other background work for members runs.
func (g *Gateway) memberSlot(ctx context.Context, fn func() error) error {
	g.memberJobOnce.Do(func() { g.memberJobSlot = make(chan struct{}, 1) })
	select {
	case g.memberJobSlot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-g.memberJobSlot }()
	return fn()
}

// memberCaller makes model calls for member p on the model p's turns use.
func (g *Gateway) memberCaller(ctx context.Context, p principal.Principal) (*memoSession, error) {
	if g.ai == nil {
		return nil, refuse("no_model", errors.New("no AI router"))
	}
	if g.draining() {
		return nil, refuse(threads.BlockDraining, errors.New("the gateway is draining"))
	}
	mem, err := g.memberFor(p)
	if err != nil {
		return nil, refuse("member_refused", err)
	}
	own := withMemberModel(g.ai, &sessions.Session{Context: map[string]string{}}, mem)
	rt, err := checkMemberRoute(g.ai, mem, own)
	if err != nil {
		return nil, refuse("member_model", err)
	}
	provider, model := g.ai.EffectiveRoute(own.Context["provider"], own.Context["model"])
	if meta, ok := g.ai.GetProviderMeta(provider); !ok || !memoProviderTypes[meta.Type] {
		return nil, refuse(threads.ReasonUnsupported, fmt.Errorf("provider %q does not only generate text", provider))
	}
	if lim := mem.Limits; !lim.ModelAllowed(rt.Model) && !lim.ModelAllowed(provider+"/"+model) {
		return nil, refuse("model_not_allowed", fmt.Errorf("model %q is not on the member's list", rt.Model))
	}
	sess := &memoSession{g: g, p: p, provider: provider, model: model, member: mem, free: rt.Free, maxTokens: memberAnswerTokens}
	return sess, sess.checkBudget(ctx)
}

// memberCall checks the member again before every call: a member disabled or
// removed during a job gets no further call.
func (s *memoSession) memberCall(ctx context.Context, prompt string) (threads.Answer, error) {
	mem, err := s.g.memberFor(s.p)
	if err != nil {
		return threads.Answer{}, refuse("member_refused", err)
	}
	s.member = mem
	return s.Call(ctx, prompt)
}
