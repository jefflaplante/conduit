package gateway

import (
	"fmt"
	"sort"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
)

// /model for a household member: one conversation of theirs on another
// model, among those the owner allows them (members.Limits.Models). Without
// such a list there is nothing to choose, and the model stays the owner's
// setting. The choice is kept on the session as memberModelKey, "provider/
// model", and is judged again at every turn: one that is no longer allowed,
// configured, routable or priced counts for nothing, and the turn runs on
// the owner's setting. Work outside a conversation (summaries, notes,
// scheduled tasks) always does.

// memberModelKey is the session-context key of a member's choice. It is not
// "model", which an owner's session uses and which nothing checks against a
// member's list.
const memberModelKey = "member_model"

func isModelCommand(text string) bool {
	f := strings.Fields(text)
	return len(f) > 0 && f[0] == "/model"
}

// withModelChoice is m with the model chosen in session, when that may be
// used, as the member's own.
func withModelChoice(router *ai.Router, m members.Member, session *sessions.Session) members.Member {
	if router == nil || session == nil {
		return m
	}
	if c := session.Context[memberModelKey]; c != "" && memberMayChoose(router, m, c) {
		m.Limits.Model = c
	}
	return m
}

// memberMayChoose reports whether m's turns may run on model
// ("provider/model") because m asks for it.
func memberMayChoose(router *ai.Router, m members.Member, model string) bool {
	if len(m.Limits.Models) == 0 || isGuest(m) || !m.Limits.ModelAllowed(model) {
		return false
	}
	m.Limits.Model = model
	_, err := checkMemberRoute(router, m, withMemberModel(router, &sessions.Session{}, m))
	return err == nil
}

// memberModel is one model a member may choose.
type memberModel struct {
	name  string // what they type
	model string // provider/model
}

// memberModelChoices lists the models m may choose, by name: the gateway's
// model names (ai.model_aliases), its providers' own models, and what the
// owner's list spells out in full.
func (g *Gateway) memberModelChoices(m members.Member) []memberModel {
	if g.ai == nil || len(m.Limits.Models) == 0 || isGuest(m) {
		return nil
	}
	var out []memberModel
	seen := map[string]bool{}
	add := func(name, model string) {
		if key := strings.ToLower(model); !seen[key] && memberMayChoose(g.ai, m, model) {
			seen[key] = true
			out = append(out, memberModel{name: name, model: model})
		}
	}
	aliases := g.getModelAliases()
	names := make([]string, 0, len(aliases))
	for name := range aliases {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if model := aliases[name]; model != "" && !isModelReset(name) {
			add(name, g.fullModelName(model))
		}
	}
	providers := g.ai.ListProviders()
	sort.Slice(providers, func(i, j int) bool { return providers[i].Name < providers[j].Name })
	for _, p := range providers {
		if p.DefaultModel != "" {
			full := p.Name + "/" + strings.TrimPrefix(p.DefaultModel, p.Name+"/")
			add(full, full)
		}
	}
	for _, entry := range append([]string{m.Limits.Model}, m.Limits.Models...) {
		if provider, bare, err := members.SplitModel(entry); err == nil {
			if _, ok := g.ai.GetProviderMeta(provider); ok {
				add(provider+"/"+bare, provider+"/"+bare)
			}
		}
	}
	return out
}

// fullModelName is model with the provider that serves it in front.
func (g *Gateway) fullModelName(model string) string {
	provider := g.ai.ResolveProviderForModel(model)
	if provider == "" {
		provider = g.ai.DefaultProviderName()
	}
	if len(model) > len(provider) && strings.EqualFold(model[:len(provider)+1], provider+"/") {
		return provider + model[len(provider):]
	}
	return provider + "/" + model
}

func isModelReset(name string) bool {
	return strings.EqualFold(name, "default") || strings.EqualFold(name, "reset")
}

// ownersModelFor is the model m's turns run on without a choice.
func (g *Gateway) ownersModelFor(m members.Member) string {
	if m.Limits.Model != "" {
		return m.Limits.Model
	}
	return g.ai.DefaultModel()
}

// memberModelCommand answers /model for member p in session (nil: none
// yet). model is the model switched to, "" when nothing changed.
func (g *Gateway) memberModelCommand(p principal.Principal, session *sessions.Session, text string) (answer, model string) {
	m, err := g.members.Lookup(p.ID)
	if err != nil || g.ai == nil {
		return memberCommandRefusal, ""
	}
	choices := g.memberModelChoices(m)
	usual := g.ownersModelFor(m)
	args := strings.Fields(text)[1:]
	if len(args) == 0 {
		now := g.ownersModelFor(withModelChoice(g.ai, m, session))
		if len(choices) == 0 {
			return fmt.Sprintf("This conversation runs on %s. There is no other model for you to choose; whoever runs this assistant can allow more.", now), ""
		}
		lines := []string{fmt.Sprintf("This conversation runs on %s.", now), "", "You may choose:"}
		for _, c := range choices {
			line := "- " + c.name
			if c.name != c.model {
				line += " (" + c.model + ")"
			}
			lines = append(lines, line)
		}
		return strings.Join(append(lines, "", "Send /model and a name to change it for this conversation, or /model default for your usual one ("+usual+")."), "\n"), ""
	}
	if session == nil {
		return "Write something first: a model is chosen for a conversation, and this one has not begun.", ""
	}
	if sp, rec := sessionPrincipal(session); rec && sp != p {
		return errForeignSession.Error(), ""
	}
	want := strings.Join(args, " ")
	chosen := ""
	if !isModelReset(want) {
		for _, c := range choices {
			if strings.EqualFold(want, c.name) || strings.EqualFold(want, c.model) {
				chosen = c.model
			}
		}
		if chosen == "" {
			return "That is not one of the models you may choose. Send /model to see them.", ""
		}
	}
	if err := g.sessions.SetSessionContext(session.Key, memberModelKey, chosen); err != nil {
		g.logger.Warn("members: model choice not stored", "principal", p.ID, "error", err)
		return "I could not change the model. Please try again.", ""
	}
	if chosen == "" {
		return fmt.Sprintf("This conversation runs on your usual model again (%s).", usual), usual
	}
	return fmt.Sprintf("This conversation runs on %s now.", chosen), chosen
}

// memberSessionModels is the model list of a member's session_info: what
// /model offers them, "default" first.
func (g *Gateway) memberSessionModels(m members.Member, session *sessions.Session) []protocol.SessionModel {
	choices := g.memberModelChoices(m)
	if len(choices) == 0 {
		return nil
	}
	chosen := withModelChoice(g.ai, m, session).Limits.Model
	if session == nil || session.Context[memberModelKey] != chosen {
		chosen = ""
	}
	usual := g.fullModelName(g.ownersModelFor(m))
	out := []protocol.SessionModel{{Alias: "default", Model: usual, Provider: g.ai.ResolveProviderForModel(usual), Current: chosen == ""}}
	for _, c := range choices {
		provider, _, _ := members.SplitModel(c.model)
		out = append(out, protocol.SessionModel{Alias: c.name, Model: c.model, Provider: provider, Current: c.model == chosen})
	}
	return out
}
