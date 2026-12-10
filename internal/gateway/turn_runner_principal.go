package gateway

import (
	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// turnPrincipal resolves who a turn acts for (multi-user design, phase 0)
// and records it on the session the first time:
//
//   - a principal resolved at ingress (req.Principal) is the turn's. If the
//     session has none recorded yet, it is recorded now; a recorded one is
//     never overwritten (the owner may open another principal's session;
//     that turn is still the owner's, the session stays theirs).
//   - a turn without one (wakes, restart resumes) takes the session's
//     recorded principal, so a path that lost its context cannot become
//     the owner.
//   - neither, or a recorded value that does not parse: the system, which
//     passes no owner gate.
//
// A failed write is logged; the turn keeps its ingress principal and a later
// wake of that session falls back to the system (fail closed).
func (r *TurnRunner) turnPrincipal(session *sessions.Session, req TurnRequest) principal.Principal {
	stored, recorded := sessionPrincipal(session)
	if !req.Principal.Valid() {
		if !req.Principal.IsZero() {
			r.logger.Warn("turn: invalid ingress principal; running as system", "session_key", session.Key)
			return principal.System
		}
		if recorded {
			return stored
		}
		return principal.System
	}
	switch {
	case !recorded:
		got, err := r.sessions.StampSessionPrincipal(session.Key, req.Principal.ID)
		if err != nil {
			r.logger.Warn("turn: could not record the session principal", "session_key", session.Key, "error", err)
			break
		}
		// The stored value decides who the session belongs to: another
		// turn may have recorded a different principal first. Keep it on
		// the session the rest of this turn reads (admitPrincipal refuses
		// a turn that crosses principals when a member is involved).
		session.Context = withContextValue(session.Context, sessions.ContextPrincipal, got)
		if got != req.Principal.ID {
			r.logger.Warn("turn: session already recorded for another principal", "session_key", session.Key,
				"principal", req.Principal.ID, "session_principal", got)
		}
	case stored != req.Principal:
		r.logger.Info("turn: principal differs from the session's", "session_key", session.Key,
			"principal", req.Principal.ID, "session_principal", stored.ID)
	}
	return req.Principal
}

// sessionPrincipal reads the principal recorded on session. recorded is
// true when the key is present; an unparseable value is the system.
func sessionPrincipal(session *sessions.Session) (p principal.Principal, recorded bool) {
	if session == nil {
		return principal.System, false
	}
	id, ok := session.Context[sessions.ContextPrincipal]
	if !ok {
		return principal.System, false
	}
	p, err := principal.Parse(id)
	if err != nil {
		return principal.System, true
	}
	return p, true
}

// withContextValue returns a copy of ctx with key set (the session's map
// may be shared with a cache).
func withContextValue(ctx map[string]string, key, value string) map[string]string {
	out := make(map[string]string, len(ctx)+1)
	for k, v := range ctx {
		out[k] = v
	}
	out[key] = value
	return out
}
