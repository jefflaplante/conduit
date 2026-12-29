package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/topics"
)

// A household member's topics. They are the member's own, the same ones in
// every chat of theirs, and nobody else's: the owner does not see them in
// /topic and cannot enter them, and a member learns nothing about topics
// that are not theirs, not even that a name is taken.
//
// A member's topic is a scoped topic (topics.Topic.Scoped) whose owner is
// the pair (memberTopicChannel, member id), and its stored slug carries the
// member's id: "m_alice/trip". NormalizeSlug never yields a slash, so no
// slug anyone types names a topic of another person, and everybody may have
// a topic called "trip". topicSlugRef shows the name without the prefix.

// memberTopicChannel is the OwnerChannel of a member's topic. No channel
// has this id.
const memberTopicChannel = "member"

// memberTopicsMax bounds the topics a member has open or parked.
const memberTopicsMax = 50

// topicMember returns the member tp belongs to, "" when it is not a
// member's.
func topicMember(tp *topics.Topic) string {
	if tp.OwnerChannel == memberTopicChannel {
		return tp.OwnerUser
	}
	return ""
}

// stored is the slug a topic of sc is kept under.
func (sc topicScope) stored(slug string) string {
	if sc.member == "" {
		return slug
	}
	return sc.member + "/" + slug
}

// shownSlug is a stored slug as people see and type it.
func shownSlug(stored string) string {
	if i := strings.LastIndexByte(stored, '/'); i >= 0 {
		return stored[i+1:]
	}
	return stored
}

// slugTaken words a slug clash of a member without the stored form.
func (sc topicScope) slugTaken(slug string, err error) error {
	if sc.member == "" || !errors.Is(err, topics.ErrExists) {
		return err
	}
	return &topicError{msg: fmt.Sprintf("You already have a topic %s.", topicSlugRef(slug)), err: topics.ErrExists}
}

// roomForTopic refuses a member's new topic beyond memberTopicsMax.
func (g *Gateway) roomForTopic(sc topicScope) error {
	if sc.member == "" {
		return nil
	}
	all, err := g.topicStore().List()
	if err != nil {
		return err
	}
	n := 0
	for _, tp := range all {
		if sc.owns(tp) && tp.Status != topics.StatusArchived {
			n++
		}
	}
	if n >= memberTopicsMax {
		return fmt.Errorf("you have %d topics; close one first with /topic close <slug>", n)
	}
	return nil
}

// memberTopicSession returns the session of tp, a topic of a member's,
// created for the given chat when there is none. A session recorded for
// anyone else is refused.
func (g *Gateway) memberTopicSession(tp *topics.Topic, channelID, userID string) (*sessions.Session, error) {
	id := topicMember(tp)
	s, err := g.sessions.GetSession(tp.SessionKey)
	if err != nil {
		if s, err = g.sessions.GetOrCreateSessionByKey(tp.SessionKey, userID, channelID); err != nil {
			return nil, err
		}
	}
	if p, rec := sessionPrincipal(s); rec {
		if p.ID != id {
			return nil, errForeignSession
		}
		return s, nil
	}
	if _, err := g.sessions.StampSessionPrincipal(s.Key, id); err != nil {
		return nil, err
	}
	return g.sessions.GetSession(s.Key)
}

// memberTopicFor returns the session of the topic member p's chat points
// at, or nil when the chat is at home. A pointer to a topic that is not
// active or not p's is reset; the notice names it only when it was p's.
func (g *Gateway) memberTopicFor(p principal.Principal, channelID, userID string) (*sessions.Session, string, error) {
	store := g.topicStore()
	if store == nil {
		return nil, "", nil
	}
	chat := topicChatKey(channelID, userID)
	tp, err := store.Active(chat)
	switch {
	case err == nil && tp == nil:
		return nil, "", nil
	case err == nil && topicMember(tp) == p.ID && tp.Status == topics.StatusActive && !g.memberIsGuest(p):
		s, err := g.memberTopicSession(tp, channelID, userID)
		if err != nil {
			return nil, "", fmt.Errorf("topic %s session: %w", topicSlugRef(tp.Slug), err)
		}
		return s, "", nil
	case err != nil && !errors.Is(err, topics.ErrNotFound):
		g.logger.Warn("topics: pointer lookup failed, using home", "chat", chat, "error", err)
		return nil, "", nil
	}
	slug, _ := store.Pointer(chat)
	if perr := store.SetPointer(chat, ""); perr != nil {
		g.logger.Warn("topics: failed to reset stale pointer", "chat", chat, "error", perr)
	}
	if !strings.HasPrefix(slug, p.ID+"/") {
		return nil, "", nil
	}
	return nil, fmt.Sprintf("ℹ️ Topic %s is no longer active — you're back home.", topicSlugRef(slug)), nil
}

// resolveWSChatSession is resolveSessionForChat for a WebSocket client: a
// member's chat follows only the member's own topics.
func (g *Gateway) resolveWSChatSession(client *Client, channelID, userID string) (*sessions.Session, string, error) {
	p := client.TurnPrincipal()
	if !p.IsMember() {
		return g.resolveSessionForChat(channelID, userID)
	}
	s, notice, err := g.memberTopicFor(p, channelID, userID)
	if err != nil || s != nil {
		return s, notice, err
	}
	// The chat's user is the member (wsUserID), so a session nobody is
	// recorded for yet is one they just opened.
	s, err = g.sessions.GetOrCreatePrincipalSession(userID, channelID, p.ID, true)
	return s, notice, err
}

// memberIsGuest reports whether p is a guest, or not known.
func (g *Gateway) memberIsGuest(p principal.Principal) bool {
	m, err := g.members.Lookup(p.ID)
	return err != nil || isGuest(m)
}

// memberTopicSummary asks for a topic's summary as the member: on their
// model, their budget and nothing but the prompt. "" when there is none.
func (g *Gateway) memberTopicSummary(ctx context.Context, p principal.Principal, prompt string) string {
	ctx, cancel := ai.WithQueueTimeout(principal.With(ctx, p), topicSummaryTimeout, topicSummaryTimeout)
	defer cancel()
	caller, err := g.memberCaller(ctx, p)
	if err != nil {
		g.logger.Info("topics: no summary for a member's topic, using template", "principal", p.ID, "error", err)
		return ""
	}
	ans, err := caller.memberCall(ctx, prompt)
	if err != nil {
		g.logger.Warn("topics: summary generation failed, using template", "principal", p.ID, "error", err)
		return ""
	}
	return strings.TrimSpace(ans.Text)
}
