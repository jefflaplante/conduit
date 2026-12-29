package gateway

import (
	"errors"
	"fmt"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/members"
	"conduit/internal/sessions"
)

// The model a member's turns run on: the member's own (members.Limits.Model,
// `conduit member set <name> --model provider/model`) when set, else the
// gateway's default. A member may choose another one the owner allows them
// for one conversation (member_model_choice.go).
//
// The member's model rides a per-turn copy of the session, in the keys an
// owner's /model writes, so everything that asks the session which model it
// is on (prompt, router, cost, context window, photos) agrees. It is never
// stored on the session: a changed or cleared setting applies to the next
// turn.

// errMemberModel refuses a member's turn whose own model cannot be used.
// It is never answered on another model instead.
var errMemberModel = errors.New("the model chosen for this account cannot be used right now")

// withMemberModel returns session as member m's turns see it: a copy that
// carries m's own model, or session itself when m has none.
func withMemberModel(router *ai.Router, session *sessions.Session, m members.Member) *sessions.Session {
	model := strings.TrimSpace(m.Limits.Model)
	if model == "" || session == nil || router == nil {
		return session
	}
	provider, bare, _ := members.SplitModel(model)
	// OpenAI-compatible providers take the prefix off themselves; the
	// others send the name as it is.
	if meta, ok := router.GetProviderMeta(provider); ok && meta.Type != "openai" && meta.Type != "ollama" {
		model = bare
	}
	own := *session
	own.Context = withContextValue(session.Context, "model", model)
	own.Context["provider"] = provider
	return &own
}

// checkMemberRoute returns the model a turn of m in session (as returned by
// withMemberModel) runs on, or why it cannot run: a member's own model
// needs a configured provider that may be routed to, and every model needs
// a price (0 on a provider marked free), since the cost of an unpriced one
// cannot be capped. The member's model list is the store's check.
func checkMemberRoute(router *ai.Router, m members.Member, session *sessions.Session) (members.Route, error) {
	provider, override := session.Context["provider"], session.Context["model"]
	_, priced := router.TurnCost(provider, override, ai.Usage{PromptTokens: 1})
	if m.Limits.Model == "" {
		model := override
		if model == "" {
			model = router.DefaultModel()
		}
		if !priced {
			return members.Route{Model: model}, errUnpricedModel
		}
		return members.Route{Model: model, Free: router.FreeModel(provider, override)}, nil
	}
	model := strings.TrimSpace(m.Limits.Model)
	bad := members.Route{Model: model}
	want, _, err := members.SplitModel(model)
	if err != nil {
		return bad, fmt.Errorf("%w: %v", errMemberModel, err)
	}
	if _, ok := router.GetProviderMeta(want); !ok {
		return bad, fmt.Errorf("%w: no provider named %q", errMemberModel, want)
	}
	if got, _ := router.EffectiveRoute(provider, override); got != want {
		return bad, fmt.Errorf("%w: %s would run on provider %q", errMemberModel, model, got)
	}
	if err := router.CheckRoutable(want, model); err != nil {
		return bad, fmt.Errorf("%w: %v", errMemberModel, err)
	}
	if !priced {
		return bad, fmt.Errorf("%w: %s has no price configured", errMemberModel, model)
	}
	return members.Route{Model: model, Free: router.FreeModel(provider, override)}, nil
}

// memberFallbackGate says which model may take over when the turn's own
// provider fails: none for a member with their own model, else one the
// member's model list allows and whose cost is known. canPay is asked before
// a turn moves to a model that costs money: a turn on a free model was let in
// without a look at the budget.
func memberFallbackGate(router *ai.Router, lim members.Limits, canPay func() bool) func(model string) bool {
	if lim.Model != "" {
		return func(string) bool { return false }
	}
	return func(model string) bool {
		if !lim.ModelAllowed(model) {
			return false
		}
		if _, priced := router.TurnCost("", model, ai.Usage{PromptTokens: 1}); !priced {
			return false
		}
		return router.FreeModel("", model) || canPay()
	}
}

// sessionAsRun is session as its turns see it: a member's session carries
// the member's own model. Anything that shows or sizes by a session's model
// outside a turn reads it through this.
func (g *Gateway) sessionAsRun(session *sessions.Session) *sessions.Session {
	p, rec := sessionPrincipal(session)
	if !rec || !p.IsMember() {
		return session
	}
	m, err := g.members.Lookup(p.ID)
	if err != nil {
		return session
	}
	return withMemberModel(g.ai, session, withModelChoice(g.ai, m, session))
}
