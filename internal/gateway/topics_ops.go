package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
	"conduit/internal/topics"
)

// Topic operations shared by the /topic command and the topic_* tools
// (conduit-43vk). Each returns the reply body; callers append the chat's
// current topic state (topicStateLine).

// topicError is a user-facing topic error that still matches its sentinel
// (topics.ErrNotFound, ...) with errors.Is.
type topicError struct {
	msg string
	err error
}

func (e *topicError) Error() string { return e.msg }
func (e *topicError) Unwrap() error { return e.err }

func errNoTopic(slug string) error {
	return &topicError{msg: fmt.Sprintf("No topic %s — /topic lists them.", topicSlugRef(slug)), err: topics.ErrNotFound}
}

var errNoTopicStore = errors.New("topics are not available")

// topicScope is who a topic operation acts for (H1). Slugs are global, so
// without it any WS token or non-interactive turn could rewrite the owner's
// personas (which reach the owner's prompts), read summaries via park/close,
// or route chats into sessions it can read. The owner (owner-role WS
// clients, channel ingress, interactive turns) sees every topic; everyone
// else only topics scoped to its own chat, and creates scoped topics. A
// member's own topics are out of everybody else's scope, the owner's
// included (topics_members.go).
type topicScope struct {
	owner     bool
	member    string // the member's id, when it acts for one
	channelID string
	userID    string
}

// topicOwnerAccessKey marks a /topic command issued by the owner (channel
// ingress, owner-role WS clients). Tool calls use the turn's origin instead.
type topicOwnerAccessKey struct{}

// withTopicOwnerAccess marks ctx's /topic command as the owner's.
func withTopicOwnerAccess(ctx context.Context) context.Context {
	return context.WithValue(ctx, topicOwnerAccessKey{}, true)
}

// commandTopicScope is the scope of a /topic command from the chat
// channelID/userID: the owner's only when ctx is marked so.
func commandTopicScope(ctx context.Context, channelID, userID string) topicScope {
	if p, _ := principal.From(ctx); p.IsMember() {
		return topicScope{member: p.ID, channelID: channelID, userID: userID}
	}
	owner, _ := ctx.Value(topicOwnerAccessKey{}).(bool)
	return topicScope{owner: owner, channelID: channelID, userID: userID}
}

// toolTopicScope is the scope of a topic_* tool call: the request chat, as
// the owner only in a live turn of the owner principal (isOwnerTurn; an
// unknown origin or principal is not one).
func toolTopicScope(ctx context.Context) topicScope {
	if p, _ := principal.From(ctx); p.IsMember() {
		return topicScope{member: p.ID, channelID: types.RequestChannelID(ctx), userID: types.RequestUserID(ctx)}
	}
	return topicScope{owner: isOwnerTurn(ctx), channelID: types.RequestChannelID(ctx), userID: types.RequestUserID(ctx)}
}

func (sc topicScope) chat() string { return topicChatKey(sc.channelID, sc.userID) }

// owns reports whether tp is scoped to sc's chat, or is sc's member's.
func (sc topicScope) owns(tp *topics.Topic) bool {
	if sc.member != "" || topicMember(tp) != "" {
		return topicMember(tp) == sc.member
	}
	return tp.Scoped() && sc.chat() != "" && tp.OwnerChannel == sc.channelID && tp.OwnerUser == sc.userID
}

// canSee reports whether sc may list, read or change tp.
func (sc topicScope) canSee(tp *topics.Topic) bool {
	return sc.owns(tp) || (sc.owner && topicMember(tp) == "")
}

// canEnter reports whether sc's chat may be pointed at tp. A scoped topic
// takes only its own chat's messages, even the owner's: otherwise a bot
// could create a slug first and collect the owner's messages in a session
// it can read.
func (sc topicScope) canEnter(tp *topics.Topic) bool {
	if tp.Scoped() {
		return sc.owns(tp)
	}
	return sc.owner
}

func (g *Gateway) requireTopicStore() (*topics.Store, error) {
	if s := g.topicStore(); s != nil {
		return s, nil
	}
	return nil, errNoTopicStore
}

// lookupTopic normalizes slug and loads the topic. A topic sc may not see
// reads as missing.
func (g *Gateway) lookupTopic(sc topicScope, slug string) (*topics.Topic, error) {
	store, err := g.requireTopicStore()
	if err != nil {
		return nil, err
	}
	norm, err := topics.NormalizeSlug(slug)
	if err != nil {
		return nil, errNoTopic(slug)
	}
	tp, err := store.Get(sc.stored(norm))
	if errors.Is(err, topics.ErrNotFound) || (err == nil && !sc.canSee(tp)) {
		return nil, errNoTopic(norm)
	}
	return tp, err
}

// topicSession returns tp's session, creating it if missing: for a scoped
// topic always under its owning chat, otherwise for the caller's chat
// (only the owner reaches unscoped topics).
func (g *Gateway) topicSession(tp *topics.Topic, channelID, userID string) (*sessions.Session, error) {
	if topicMember(tp) != "" {
		return g.memberTopicSession(tp, channelID, userID)
	}
	if s, err := g.sessions.GetSession(tp.SessionKey); err == nil {
		return s, nil
	}
	if tp.Scoped() {
		channelID, userID = tp.OwnerChannel, tp.OwnerUser
	}
	if channelID == "" || userID == "" {
		return nil, fmt.Errorf("topic %s has no session yet and no chat to create it for", tp.Slug)
	}
	return g.sessions.GetOrCreateSessionByKey(tp.SessionKey, userID, channelID)
}

// topicStateLine echoes where the chat is now.
func (g *Gateway) topicStateLine(sc topicScope) string {
	cur := "home"
	if store := g.topicStore(); store != nil {
		if tp, err := store.Active(sc.chat()); err == nil && tp != nil && tp.Status == topics.StatusActive && sc.canSee(tp) {
			cur = tp.Slug
		}
	}
	return "📍 Current: " + topicSlugRef(cur)
}

// topicCreate creates a topic without switching to it. Its session is
// created lazily on first use. Outside the owner's scope the topic is
// scoped to the caller's chat.
func (g *Gateway) topicCreate(sc topicScope, slugIn, name, persona string) (*topics.Topic, error) {
	store, err := g.requireTopicStore()
	if err != nil {
		return nil, err
	}
	slug, err := topics.NormalizeSlug(slugIn)
	if err != nil {
		return nil, err
	}
	var ownerChannel, ownerUser string
	if !sc.owner {
		if sc.chat() == "" {
			return nil, errors.New("no chat in context to own the topic")
		}
		ownerChannel, ownerUser = sc.channelID, sc.userID
		if sc.member != "" {
			ownerChannel, ownerUser = memberTopicChannel, sc.member
		}
	}
	if err := g.roomForTopic(sc); err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		name = slug
	}
	key := sessions.TopicSessionKeyPrefix + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
	tp, err := store.CreateOwned(sc.stored(slug), strings.TrimSpace(name), key, ownerChannel, ownerUser)
	if err != nil {
		return nil, sc.slugTaken(slug, err)
	}
	if persona = strings.TrimSpace(persona); persona != "" {
		if err := store.SetPersona(tp.Slug, persona); err != nil {
			return nil, err
		}
		tp.Persona = persona
	}
	return tp, nil
}

// topicSwitch points the chat at slug, creating the topic when unknown and
// unparking (or reopening) it otherwise. The topic being left gets its
// summary refreshed.
func (g *Gateway) topicSwitch(ctx context.Context, sc topicScope, slugIn string) (string, error) {
	if strings.EqualFold(strings.TrimSpace(slugIn), "home") {
		return g.topicGoHome(ctx, sc)
	}
	store, err := g.requireTopicStore()
	if err != nil {
		return "", err
	}
	channelID, userID := sc.channelID, sc.userID
	chat := sc.chat()
	if chat == "" {
		return "", errors.New("no chat in context to switch")
	}
	slug, err := topics.NormalizeSlug(slugIn)
	if err != nil {
		return "", err
	}

	tp, err := store.Get(sc.stored(slug))
	created := false
	if errors.Is(err, topics.ErrNotFound) {
		if tp, err = g.topicCreate(sc, slug, "", ""); err != nil {
			return "", err
		}
		created = true
	} else if err != nil {
		return "", err
	}
	if !sc.canSee(tp) {
		return "", &topicError{msg: fmt.Sprintf("Topic %s is taken by another chat — pick another slug.", topicSlugRef(tp.Slug)), err: topics.ErrExists}
	}
	if !sc.canEnter(tp) {
		return "", fmt.Errorf("topic %s belongs to another chat; this chat cannot switch into it", topicSlugRef(tp.Slug))
	}

	if prev, _ := store.Active(chat); prev != nil && prev.Slug != tp.Slug && prev.Status == topics.StatusActive && sc.canSee(prev) {
		g.summarizeTopic(ctx, prev)
	}

	note := ""
	switch tp.Status {
	case topics.StatusParked:
		note = " (unparked)"
	case topics.StatusArchived:
		note = " (reopened)"
	}
	if tp.Status != topics.StatusActive {
		if err := store.SetStatus(tp.Slug, topics.StatusActive); err != nil {
			return "", err
		}
	}
	sess, err := g.topicSession(tp, channelID, userID)
	if err != nil {
		return "", err
	}
	if err := store.SetPointer(chat, tp.Slug); err != nil {
		return "", err
	}
	g.threadsPointerMoved(ctx)

	if created {
		return fmt.Sprintf("🧵 Topic: %s — new", topicSlugRef(tp.Slug)), nil
	}
	summary := strings.TrimRight(strings.TrimSpace(tp.Summary), ". ")
	if summary == "" {
		summary = "no summary yet"
	}
	return fmt.Sprintf("🧵 Topic: %s — %s. Last activity: %s.%s", topicSlugRef(tp.Slug), summary, relativeTime(sess.UpdatedAt), note), nil
}

// topicGoHome clears the chat's pointer.
func (g *Gateway) topicGoHome(ctx context.Context, sc topicScope) (string, error) {
	store, err := g.requireTopicStore()
	if err != nil {
		return "", err
	}
	chat := sc.chat()
	if chat == "" {
		return "", errors.New("no chat in context to switch")
	}
	if prev, _ := store.Active(chat); prev != nil && prev.Status == topics.StatusActive && sc.canSee(prev) {
		g.summarizeTopic(ctx, prev)
	}
	if err := store.SetPointer(chat, ""); err != nil {
		return "", err
	}
	g.threadsPointerMoved(ctx)
	return "🏠 Back home.", nil
}

// topicPark summarizes slug, marks it parked and sends chats pointing at it
// home.
func (g *Gateway) topicPark(ctx context.Context, sc topicScope, slug string) (string, error) {
	tp, err := g.lookupTopic(sc, slug)
	if err != nil {
		return "", err
	}
	summary := g.summarizeTopic(ctx, tp)
	if err := g.topicStore().SetStatus(tp.Slug, topics.StatusParked); err != nil {
		return "", err
	}
	if _, err := g.topicStore().ClearPointersTo(tp.Slug); err != nil {
		return "", err
	}
	g.threadsPointerMoved(ctx)
	return fmt.Sprintf("🅿️ Parked %s. Summary: %s", topicSlugRef(tp.Slug), summary), nil
}

// topicClose writes a final summary to the topic and its session context,
// archives it and sends chats pointing at it home.
func (g *Gateway) topicClose(ctx context.Context, sc topicScope, slug string) (string, error) {
	tp, err := g.lookupTopic(sc, slug)
	if err != nil {
		return "", err
	}
	summary := g.summarizeTopic(ctx, tp)
	if _, err := g.sessions.GetSession(tp.SessionKey); err == nil {
		if err := g.sessions.SetSessionContext(tp.SessionKey, topicCtxSummary, summary); err != nil {
			return "", err
		}
	}
	if err := g.topicStore().SetStatus(tp.Slug, topics.StatusArchived); err != nil {
		return "", err
	}
	if _, err := g.topicStore().ClearPointersTo(tp.Slug); err != nil {
		return "", err
	}
	g.threadsPointerMoved(ctx)
	return fmt.Sprintf("📦 Closed %s. Final summary: %s", topicSlugRef(tp.Slug), summary), nil
}

// topicRename changes slug's display name and/or slug. Without newSlugIn the
// slug is derived from newName; without newName a default name (equal to
// the slug) follows the new slug and a custom one is kept. The store moves
// chat pointers in the same transaction; nothing else references the slug.
func (g *Gateway) topicRename(sc topicScope, slug, newName, newSlugIn string) (string, error) {
	tp, err := g.lookupTopic(sc, slug)
	if err != nil {
		return "", err
	}
	newName = strings.TrimSpace(newName)
	src := newSlugIn
	if strings.TrimSpace(src) == "" {
		src = newName
	}
	if strings.TrimSpace(src) == "" {
		return "", errors.New("rename needs a new name or slug")
	}
	newSlug, err := topics.NormalizeSlug(src)
	if err != nil {
		return "", err
	}
	if newName == "" {
		newName = tp.Name
		if tp.Name == shownSlug(tp.Slug) {
			newName = newSlug
		}
	}
	if err := g.topicStore().Rename(tp.Slug, sc.stored(newSlug), newName); err != nil {
		return "", sc.slugTaken(newSlug, err)
	}
	if sc.stored(newSlug) == tp.Slug {
		return fmt.Sprintf("✏️ Renamed %s: name is now %q.", topicSlugRef(tp.Slug), newName), nil
	}
	return fmt.Sprintf("✏️ Renamed %s → %s (%s). The old slug no longer resolves.", topicSlugRef(tp.Slug), topicSlugRef(newSlug), newName), nil
}

// topicPersona sets or (with empty text) clears slug's persona.
func (g *Gateway) topicPersona(sc topicScope, slug, persona string) (string, error) {
	tp, err := g.lookupTopic(sc, slug)
	if err != nil {
		return "", err
	}
	persona = strings.TrimSpace(persona)
	if err := g.topicStore().SetPersona(tp.Slug, persona); err != nil {
		return "", err
	}
	if persona == "" {
		return fmt.Sprintf("🎭 Persona cleared for %s.", topicSlugRef(tp.Slug)), nil
	}
	return fmt.Sprintf("🎭 Persona set for %s.", topicSlugRef(tp.Slug)), nil
}

// topicProfile validates and stores (or, with an empty/null/{} profile,
// clears) slug's prompt profile (conduit-331g). Malformed JSON is rejected
// here, so a stored profile always parses.
func (g *Gateway) topicProfile(sc topicScope, slug, raw string) (string, error) {
	tp, err := g.lookupTopic(sc, slug)
	if err != nil {
		return "", err
	}
	p, err := topics.ParseProfile(raw)
	if err != nil {
		return "", err
	}
	if err := g.topicStore().SetProfile(tp.Slug, p); err != nil {
		return "", err
	}
	if p == nil {
		return fmt.Sprintf("🎛️ Prompt profile cleared for %s: full prompt.", topicSlugRef(tp.Slug)), nil
	}
	skills, skip := "all", "none"
	if len(p.Skills) > 0 {
		skills = strings.Join(p.Skills, ", ")
	}
	if len(p.SkipContext) > 0 {
		skip = strings.Join(p.SkipContext, ", ")
	}
	return fmt.Sprintf("🎛️ Prompt profile set for %s. Skills: %s. Skipped context: %s (%s is always loaded).",
		topicSlugRef(tp.Slug), skills, skip, topics.PinnedContextFile), nil
}

// topicStitch prepends from's summary to to's prompt prefix (stored in to's
// session context, replacing an earlier stitch from the same topic and
// keeping the newest within topicStitchMaxChars). from is unchanged apart
// from a summary refresh.
func (g *Gateway) topicStitch(ctx context.Context, sc topicScope, fromSlug, toSlug string) (string, error) {
	from, err := g.lookupTopic(sc, fromSlug)
	if err != nil {
		return "", err
	}
	to, err := g.lookupTopic(sc, toSlug)
	if err != nil {
		return "", err
	}
	if from.Slug == to.Slug {
		return "", errors.New("cannot stitch a topic into itself")
	}
	summary := g.summarizeTopic(ctx, from)
	sess, err := g.topicSession(to, sc.channelID, sc.userID)
	if err != nil {
		return "", err
	}

	marker := fmt.Sprintf("From topic %s ", topicSlugRef(from.Slug))
	lines := []string{fmt.Sprintf("%s(%s): %s", marker, from.Name, summary)}
	for _, l := range strings.Split(sess.Context[topicCtxStitched], "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, marker) {
			lines = append(lines, l)
		}
	}
	// Newest first; drop the oldest beyond the bound.
	for len(lines) > 1 && len(strings.Join(lines, "\n")) > topicStitchMaxChars {
		lines = lines[:len(lines)-1]
	}
	// Prepend order: oldest stitch first, newest right before the topic line.
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	if err := g.sessions.SetSessionContext(sess.Key, topicCtxStitched, strings.Join(lines, "\n")); err != nil {
		return "", err
	}
	return fmt.Sprintf("🪡 Stitched %s → %s.", topicSlugRef(from.Slug), topicSlugRef(to.Slug)), nil
}

// topicList renders the topics sc may see with ★ on the chat's current one.
func (g *Gateway) topicList(sc topicScope) (string, error) {
	store, err := g.requireTopicStore()
	if err != nil {
		return "", err
	}
	all, err := store.List()
	if err != nil {
		return "", err
	}
	var list []*topics.Topic
	for _, tp := range all {
		if sc.canSee(tp) {
			list = append(list, tp)
		}
	}
	if len(list) == 0 {
		return "No topics yet. Start one with /topic <slug>.", nil
	}
	current, _ := store.Pointer(sc.chat())
	var b strings.Builder
	b.WriteString("🧵 *Topics*\n")
	for _, tp := range list {
		mark := "  "
		if tp.Slug == current && tp.Status == topics.StatusActive {
			mark = "★ "
		}
		last, tokens := tp.UpdatedAt, ""
		if s, err := g.sessions.GetSession(tp.SessionKey); err == nil {
			last = s.UpdatedAt
			if t := s.Context["last_prompt_tokens"]; t != "" {
				tokens = " · ~" + t + " tokens"
			}
		}
		stale := ""
		if tp.Status == topics.StatusActive && !last.IsZero() && time.Since(last) > topicStaleAfter {
			stale = " · stale"
		}
		fmt.Fprintf(&b, "%s%s — %s [%s] · %s%s%s\n", mark, topicSlugRef(tp.Slug), tp.Name, tp.Status, relativeTime(last), tokens, stale)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
