package ai

import (
	"context"
	"fmt"

	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// applyMemberSummary puts a member's summary of the older messages of
// their session in the place of those messages: it returns the summary as a
// history message and the messages after the last one it covers. Without a
// summary, for anybody but the member whose session it is, and with the
// member's memory off, it returns nil and messages as they are. complete
// says messages is the session's whole history.
//
// A summary whose last covered message is gone is not used: the
// conversation it was made from no longer exists.
func (r *Router) applyMemberSummary(ctx context.Context, session *sessions.Session, messages []sessions.Message, complete bool) (*sessions.Message, []sessions.Message) {
	p, ok := principal.From(ctx)
	if !ok || !principal.MemoryEnabled(ctx, p) || session.Context[sessions.ContextPrincipal] != p.ID {
		return nil, messages
	}
	sum, ok := sessions.MemberSummaryOf(session)
	if !ok {
		return nil, messages
	}
	rest := messages
	found := false
	for i := range messages {
		if messages[i].ID == sum.Upto {
			rest, found = messages[i+1:], true
			break
		}
	}
	if !found {
		if complete {
			return nil, messages
		}
		// Older than what was read: still good if it is still stored.
		if has, err := r.sessionStore.HasMessage(session.Key, sum.Upto); err != nil || !has {
			return nil, messages
		}
	}
	if len(rest) == 0 {
		return nil, messages
	}
	return &sessions.Message{Role: "assistant", SessionKey: session.Key,
		Content: fmt.Sprintf("[Summary of the %d earlier messages of this conversation, for reference]\n\n%s", sum.Count, sum.Text)}, rest
}
