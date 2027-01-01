package gateway

import (
	"fmt"
	"sort"
	"strconv"
	"time"

	"conduit/internal/ai"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
)

// Session info for rich clients: the model in use, how full the context
// is, the models that can be switched to and the slash commands the
// gateway understands, as data. A client that declares session.info.v1
// gets it after client_hello and after every slash command, so it can
// show a model picker and a context meter without parsing the text of
// /model and /context. The commands themselves are unchanged: a client
// runs one by sending it as chat text, exactly as a Telegram user does.

// sessionInfoCommands is the command list sent to rich clients. It mirrors
// the cases handleWebSocketCommandFromChat understands.
var sessionInfoCommands = []protocol.SessionCommand{
	{Name: "/model", Args: "[alias]", Description: "Show or switch the model"},
	{Name: "/provider", Args: "[name]", Description: "Show or switch the provider"},
	{Name: "/context", Description: "Show context window usage"},
	{Name: "/compact", Description: "Summarize older messages to free context"},
	{Name: "/reset", Description: "Clear the conversation and start fresh", Confirm: true},
	{Name: "/stop", Args: "[sub-agent]", Description: "Stop the current operation, or one sub-agent by label"},
	{Name: "/tell", Args: "<sub-agent> <message>", Description: "Send a message to a running sub-agent"},
	{Name: "/status", Description: "Show session info"},
	{Name: "/cost", Description: "Show the cost breakdown"},
	{Name: "/topic", Args: "[slug|home|park|close|rename|persona|stitch]", Description: "List, switch or manage topics"},
	{Name: "/home", Description: "Back to the home session"},
	{Name: "/goodbye", Description: "End the session with a reflection", Confirm: true},
	{Name: "/help", Description: "List the commands"},
}

// SessionInfoCapable reports whether the client declared session.info.v1.
func (c *Client) SessionInfoCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionInfo
}

func (c *Client) setSessionInfoCapable(v bool) {
	c.mu.Lock()
	c.sessionInfo = v
	c.mu.Unlock()
}

// sendSessionInfo sends the current session info to a client that asked
// for it. An empty or unknown session key describes the defaults a new
// session would start with.
func (g *Gateway) sendSessionInfo(client *Client, sessionKey string) {
	g.sendSessionInfoState(client, sessionKey, false)
}

// sendSessionInfoState is sendSessionInfo for a caller that knows the
// session's running turn is finishing: a turn's sink reports from inside
// the turn lock, where the turn still counts as running, so "busy" then
// means only that another turn is queued behind it.
func (g *Gateway) sendSessionInfoState(client *Client, sessionKey string, turnEnding bool) {
	if client == nil || !client.SessionInfoCapable() || g.ai == nil {
		return
	}
	var session *sessions.Session
	if sessionKey != "" && g.sessions != nil {
		if s, err := g.sessions.GetSession(sessionKey); err == nil && wsCanAccessSession(client, s) {
			session = s
		}
	}
	info := g.sessionInfoFor(client.TurnPrincipal(), session)
	info.BaseMessage = protocol.BaseMessage{
		Type:      protocol.TypeSessionInfo,
		ID:        fmt.Sprintf("si_%d", time.Now().UnixNano()),
		Timestamp: time.Now(),
	}
	info.SubAgents = []protocol.SessionSubAgent{}
	if session != nil {
		info.SessionKey = session.Key
		if g.ws != nil {
			// A turn whose stream_end went out is over for clients, though
			// the runner still holds the session for a moment.
			if turnEnding {
				info.Busy = g.turns().HasQueued(session.Key)
			} else {
				info.Busy = g.sessionBusy(session.Key)
			}
			if grace, on, stoppedAt := g.ws.disconnect.report(session.Key); on || !stoppedAt.IsZero() {
				info.StopOnDisconnect = on
				if on {
					info.DisconnectGraceSeconds = int(grace / time.Second)
				}
				if !stoppedAt.IsZero() {
					info.DisconnectStoppedAt = stoppedAt.UTC().Format(time.RFC3339)
				}
			}
			if run, ok := g.turns().RunOf(session.Key); ok && !turnEnding {
				info.Run = runState(run)
			}
			for _, sub := range g.turns().SubAgents(session.Key) {
				entry := protocol.SessionSubAgent{
					SessionKey: sub.SessionKey, Label: sub.Label, Task: sub.Task, Model: sub.Model,
					Status: string(sub.Status), StartedAt: sub.StartedAt.UTC().Format(time.RFC3339),
				}
				run := sub.Run
				if sub.EndedAt.IsZero() {
					run, _ = g.turns().RunOf(sub.SessionKey)
				} else {
					entry.EndedAt = sub.EndedAt.UTC().Format(time.RFC3339)
				}
				entry.Run = runState(run)
				info.SubAgents = append(info.SubAgents, entry)
			}
		}
	}
	g.sendToClient(client, info)
}

// notifySubAgentChange tells every connection that has the parent session
// open, and shows session state, that its sub-agents changed (one was
// spawned, finished, failed or was canceled).
func (g *Gateway) notifySubAgentChange(parentSessionKey string) {
	g.notifySessionWatchers(parentSessionKey, nil, false)
}

// notifySessionWatchers sends the session's info to every connection that
// has it open and shows session state, except one (the connection that is
// told directly, or nil). turnEnding is as for sendSessionInfoState.
func (g *Gateway) notifySessionWatchers(sessionKey string, except *Client, turnEnding bool) {
	if g.ws == nil || sessionKey == "" {
		return
	}
	g.ws.ClientMu.RLock()
	var targets []*Client
	for _, c := range g.ws.Clients {
		if c != except && c.SessionInfoCapable() && c.Watches(sessionKey) {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	for _, c := range targets {
		g.sendSessionInfoState(c, sessionKey, turnEnding)
	}
}

// sessionInfoFor is buildSessionInfo for principal p: a member sees the
// model their turns run on, the ones they may choose, and the commands
// they may use.
func (g *Gateway) sessionInfoFor(p principal.Principal, session *sessions.Session) *protocol.SessionState {
	if !p.IsMember() {
		return g.buildSessionInfo(session)
	}
	as := session
	m, err := g.members.Lookup(p.ID)
	used := withModelChoice(g.ai, m, session)
	if err == nil && used.Limits.Model != "" {
		if as == nil {
			as = &sessions.Session{}
		}
		as = withMemberModel(g.ai, as, used)
	}
	info := g.buildSessionInfo(as)
	info.Models = g.memberSessionModels(m, session)
	info.ModelIsDefault = len(info.Models) == 0 || info.Models[0].Current
	info.Commands = memberSessionCommands(err != nil || isGuest(m), len(info.Models) > 0) // multi-user phase 1
	return info
}

// buildSessionInfo describes session (nil = a session that does not exist
// yet) without touching the connection.
func (g *Gateway) buildSessionInfo(session *sessions.Session) *protocol.SessionState {
	info := &protocol.SessionState{Commands: sessionInfoCommands}
	var ctx map[string]string
	if session != nil {
		ctx = session.Context
		info.MessageCount = session.MessageCount
	}

	info.Model, info.ModelIsDefault = ctx["model"], false
	if info.Model == "" {
		info.Model, info.ModelIsDefault = g.ai.DefaultModel(), true
	}
	info.Provider = ctx["provider"]
	if info.Provider == "" && !info.ModelIsDefault {
		info.Provider = g.ai.ResolveProviderForModel(info.Model)
	}
	if info.Provider == "" {
		info.Provider = g.ai.DefaultProviderName()
	}
	info.ContextWindow = g.contextWindowFor(info.Provider, info.Model)
	info.ContextTokens, _ = strconv.Atoi(ctx["last_prompt_tokens"])
	if cost, err := strconv.ParseFloat(ctx["session_total_cost"], 64); err == nil {
		info.SessionCost = cost
	}

	aliases := g.getModelAliases()
	names := make([]string, 0, len(aliases))
	for alias := range aliases {
		names = append(names, alias)
	}
	sort.Strings(names)
	for _, alias := range names {
		model := aliases[alias]
		choice := protocol.SessionModel{Alias: alias, Model: model}
		choice.Provider = g.ai.ResolveProviderForModel(model)
		if choice.Provider == "" {
			choice.Provider = g.ai.DefaultProviderName()
		}
		// A model on a provider that may not be routed to is listed, so
		// the picker matches /model, but marked so it is not offered.
		choice.Unavailable = checkModelRoutable(g.ai, model) != nil
		choice.Current = model != "" && model == info.Model
		info.Models = append(info.Models, choice)
	}
	return info
}

// contextWindowFor is the context window of a provider/model pair: the
// provider's configured window when it has one, else the model's.
func (g *Gateway) contextWindowFor(provider, model string) int {
	if meta, ok := g.ai.GetProviderMeta(provider); ok && meta.ContextWindow > 0 {
		return meta.ContextWindow
	}
	return ai.ContextWindowForModel(model)
}
