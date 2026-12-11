package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"conduit/internal/approval"
	"conduit/internal/database"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/shared"
	"conduit/internal/tools/types"
)

// Household sharing (multi-user design 6.1-6.3, phase 3): the gateway
// side of the household space (internal/shared, the Shared tool, the
// shared.v1 client frames), the owner's published household notes and
// Relay (household_relay.go). Everything here binds one principal per
// call and checks the registry on every call:
//
//   - the owner shares only while the registry lists members;
//   - a member shares only while registered, enabled, not expired and
//     with their sharing switch on (members.Limits.Sharing);
//   - the system never shares.
//
// The store is opened on the first write; reads before then return
// nothing and create nothing, so an install without members never gets
// members/shared/ (NULL-1). Every write is audited (metadata only) and
// announced to the shared.v1 connections of the people who can see the
// item, by id only.

// Household refusals. Their text is shown to the model and clients.
var (
	errNoSharing     = errors.New("the household space is not available for this account")
	errPublishedOnly = errors.New("only the owner can publish household notes")
	errHouseholdDown = errors.New("the household space could not be read or written right now")
	errNoPerson      = errors.New("that is not someone in the household you can reach")
	errNotLive       = errors.New("changes to the household need the person in this conversation; this turn can only read")
	errAmbiguous     = errors.New("more than one person has that name; use their id (see the people action)")
)

// liveTurn reports whether a person is in this turn now: an interactive
// origin that is neither a wake (sub-agent results, scheduled wakes) nor a
// turn resumed after a restart (review M1). Turns without one (cron,
// heartbeat, wakes, resumes) may read the household space but never
// change it, publish, send or unmute.
func liveTurn(ctx context.Context) bool {
	o, ok := approval.OriginFrom(ctx)
	if !ok || !o.Interactive || o.Source == types.WakeSourceRestartResume {
		return false
	}
	return types.WakeSource(ctx) == ""
}

type clientActionKey struct{}

// withClientAction marks ctx as a person's own tap in a shared.v1 client
// (shared_delete, relay_mute): a human action, though not a turn.
func withClientAction(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientActionKey{}, true)
}

// humanPresent reports whether a change in ctx was asked for by a person
// now: a live turn or a client tap.
func humanPresent(ctx context.Context) bool {
	if on, _ := ctx.Value(clientActionKey{}).(bool); on {
		return true
	}
	return liveTurn(ctx)
}

// householdCaller is who a household call acts for, with the registry
// view it was checked against.
type householdCaller struct {
	p      principal.Principal
	hh     members.HouseholdView
	member members.Member // zero for the owner
	key    []byte         // the household's sender-handle key (senderHandle)
}

type household struct {
	reg    *members.Store
	dir    string // <data_dir>/members/shared
	audit  func(members.Event)
	logger *slog.Logger
	now    func() time.Time

	// Hooks set by the gateway (wireHousehold); tests replace them.
	notify func(targets map[string]bool, all bool, itemID, change string)
	// mutesChanged is told after p muted or unmuted someone.
	mutesChanged func(p principal.Principal)
	deliver      func(ctx context.Context, to principal.Principal, n relayNotice) (int, error)
	reachable    func(to principal.Principal) bool
	approvals    approval.Requester
	agentName    func() string
	// handleKey keys the opaque sender handles (household_handles.go).
	// The gateway derives it from the token secret; until then it is a
	// random key of this process.
	handleKey []byte

	mu     sync.Mutex
	store  *shared.Store
	closed bool
}

func newHousehold(reg *members.Store, audit func(members.Event), logger *slog.Logger) *household {
	h := &household{reg: reg, audit: audit, logger: logger, now: time.Now}
	if reg != nil {
		h.dir = shared.Dir(reg.Root())
	}
	if h.audit == nil {
		h.audit = func(members.Event) {}
	}
	if h.logger == nil {
		h.logger = slog.Default()
	}
	h.notify = func(map[string]bool, bool, string, string) {}
	h.mutesChanged = func(principal.Principal) {}
	h.handleKey = randomHandleKey()
	h.agentName = func() string { return "the assistant" }
	return h
}

// caller returns p's household context when p may share now.
func (h *household) caller(p principal.Principal) (householdCaller, error) {
	if h == nil || h.reg == nil || !(p.IsOwner() || p.IsMember()) {
		return householdCaller{}, errNoSharing
	}
	view, err := h.reg.Household()
	if err != nil {
		return householdCaller{}, errNoSharing
	}
	c := householdCaller{p: p, hh: view, key: h.handleKey}
	if p.IsOwner() {
		return c, nil
	}
	m, err := h.reg.Check(p.ID)
	if err != nil || !m.Limits.Sharing {
		return householdCaller{}, errNoSharing
	}
	c.member = m
	return c, nil
}

// sharingOn reports whether p may share now (the turn's sharing switch).
func (h *household) sharingOn(p principal.Principal) bool {
	_, err := h.caller(p)
	return err == nil
}

func (c householdCaller) caps() shared.Caps {
	sc := members.OwnerSharedCaps()
	if c.p.IsMember() {
		sc = c.member.SharedCaps()
	}
	return shared.Caps{MaxItems: sc.MaxItems, MaxItemBytes: sc.MaxItemBytes, MaxBytes: sc.MaxBytes,
		MaxStoreBytes: members.MaxHouseholdBytes}
}

// sharer returns the registry entry of member id when they take part in
// the household space now (registered, active, sharing on).
func (c householdCaller) sharer(id string, now time.Time) (members.Member, bool) {
	for _, m := range c.hh.Members {
		if m.ID == id {
			return m, m.Active(now) && m.Limits.Sharing
		}
	}
	return members.Member{}, false
}

// seesNames reports whether the caller may see other members' names.
func (c householdCaller) seesNames() bool {
	return c.p.IsOwner() || c.hh.Settings.MemberNamesVisible
}

// nameOf is how the caller sees principal id.
func (c householdCaller) nameOf(id string) string {
	switch {
	case id == principal.OwnerID:
		return c.hh.Settings.OwnerName
	case id == shared.AudienceAll:
		return "everyone"
	case id == c.p.ID:
		if c.p.IsMember() {
			return c.member.DisplayName
		}
	case !c.seesNames():
		return "a household member"
	}
	for _, m := range c.hh.Members {
		if m.ID == id {
			return m.DisplayName
		}
	}
	return "a former member"
}

// idFor is how the caller sees principal id in an id field: another
// member's id is withheld when names are hidden (an id usually spells the
// name) and replaced by the caller's opaque handle for them, which Relay
// mute and unmute accept.
func (c householdCaller) idFor(id string) string {
	if id == "" || id == principal.OwnerID || id == c.p.ID || id == shared.AudienceAll || c.seesNames() {
		return id
	}
	return senderHandle(c.key, c.p.ID, id)
}

// view renders item for the caller. listAuthor is the real author of the
// list an entry belongs to ("" otherwise), for the entry's CanChange.
func (c householdCaller) view(it shared.Item, listAuthor string) types.SharedItemView {
	v := types.SharedItemView{AuthorName: c.nameOf(it.Author)}
	v.CanChange = c.p.IsOwner() || it.Author == c.p.ID || (it.Kind == shared.KindListItem && listAuthor == c.p.ID)
	if it.UpdatedBy != "" {
		v.UpdatedByName = c.nameOf(it.UpdatedBy)
	}
	realAuthor := it.Author
	entries := it.Entries
	it.Entries = nil
	if it.Audience != nil {
		full := c.p.IsOwner() || it.Author == c.p.ID || c.seesNames()
		aud := []string{}
		for _, a := range it.Audience {
			if full || a == shared.AudienceAll || a == principal.OwnerID || a == c.p.ID {
				aud = append(aud, a)
				v.AudienceNames = append(v.AudienceNames, c.nameOf(a))
			}
		}
		it.Audience = aud
	}
	it.Author, it.UpdatedBy = c.idFor(it.Author), c.idFor(it.UpdatedBy)
	v.Item = it
	for _, e := range entries {
		v.EntryViews = append(v.EntryViews, c.view(e, realAuthor))
	}
	return v
}

// checkAudience refuses an audience naming anyone the caller may not
// share with: someone outside the household, a removed (tombstoned) or
// disabled member, a member with sharing off, or, with names hidden,
// another member. All refusals read the same.
func (c householdCaller) checkAudience(aud []string, now time.Time) error {
	for _, raw := range aud {
		id := strings.TrimSpace(raw)
		if strings.EqualFold(id, shared.AudienceAll) || id == principal.OwnerID || id == c.p.ID {
			continue
		}
		if _, ok := c.sharer(id, now); !ok || !c.seesNames() {
			return fmt.Errorf("%w: %q is not someone you can share with (see the people action)", shared.ErrAudience, raw)
		}
	}
	return nil
}

// people lists whom the caller can name (and reach) now.
func (c householdCaller) people(now time.Time) []types.SharedPerson {
	s := c.hh.Settings
	out := []types.SharedPerson{{ID: principal.OwnerID, DisplayName: s.OwnerName, You: c.p.IsOwner(),
		Relay: c.p.IsMember() && s.RelayToOwner}}
	for _, m := range c.hh.Members {
		if !m.Active(now) || !m.Limits.Sharing {
			continue
		}
		self := m.ID == c.p.ID
		if !self && !c.seesNames() {
			continue
		}
		out = append(out, types.SharedPerson{ID: m.ID, DisplayName: m.DisplayName, You: self,
			Relay: !self && (c.p.IsOwner() || s.RelayBetweenMembers)})
	}
	return out
}

// openStore returns the store, opening it when it exists or when create
// is set. nil, nil means there is nothing to read yet.
func (h *household) openStore(create bool) (*shared.Store, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errHouseholdDown
	}
	if h.store != nil {
		return h.store, nil
	}
	if !create && !shared.Exists(h.dir) {
		return nil, nil
	}
	// shared.Open calls the DSN func once, after creating the directory
	// and right before opening: a new shared.db is created there with
	// auto_vacuum=INCREMENTAL (an existing one is never changed).
	s, err := shared.Open(h.dir, func(path string) string {
		if err := database.CreateIncremental(path); err != nil {
			slog.Warn("household space: created without incremental auto_vacuum", "error", err)
		}
		return database.BuildDSN(path)
	})
	if err != nil {
		return nil, err
	}
	h.store = s
	return s, nil
}

// Close closes the store (gateway shutdown).
func (h *household) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	if h.store != nil {
		if err := h.store.Close(); err != nil {
			h.logger.Warn("household: closing the household space failed", "component", "members", "error", err)
		}
		h.store = nil
	}
}

// safeErr passes errors whose text is meant for people (limits, refusals,
// bad input) and logs the rest for the owner, returning a generic error.
func (h *household) safeErr(p principal.Principal, op string, err error) error {
	if err == nil {
		return nil
	}
	for _, safe := range []error{shared.ErrNotFound, shared.ErrNotAllowed, shared.ErrAudienceOnly, shared.ErrAudience,
		shared.ErrKind, shared.ErrNotList, shared.ErrNotEntry, shared.ErrEmpty, shared.ErrText, shared.ErrTitleLong,
		shared.ErrItemTooLarge, shared.ErrTooManyItems, shared.ErrAuthorFull, shared.ErrStoreFull, shared.ErrListFull,
		shared.ErrPublishedTooLarge, errNoSharing, errPublishedOnly, errNoPerson, errRelayText, errRelayMuted,
		errRelayUnreachable, errRelayRate, errRelayNotAllowed, errRelayConfirm, errNotLive, errAmbiguous,
		errRelayCodeLike} {
		if errors.Is(err, safe) {
			return err
		}
	}
	h.logger.Warn("household: operation failed", "component", "members", "principal", p.ID, "op", op, "error", err)
	return errHouseholdDown
}

// For implements types.Household: p's bound services, or nils for anyone
// who is neither the owner nor a member. Whether p may share is checked
// on every call, not here.
func (h *household) For(p principal.Principal) (types.SharedService, types.RelayService) {
	if h == nil || !(p.IsOwner() || p.IsMember()) {
		return nil, nil
	}
	return &sharedView{h: h, p: p}, &relayView{h: h, p: p}
}

// PublishedNotes implements agent.HouseholdNotes: the published notes
// ("" when absent or unreadable). The agent asks only for members with
// sharing on.
func (h *household) PublishedNotes(context.Context) string {
	if h == nil || h.dir == "" {
		return ""
	}
	text, err := shared.ReadPublished(h.dir, members.MaxPublishedBytes)
	if err != nil {
		h.logger.Warn("household: published notes unreadable", "component", "members", "error", err)
		return ""
	}
	return text
}

// changeTargets returns who must hear about a change to an item with
// author and audience (the stored, full audience of the top-level item).
func changeTargets(author string, audience []string) (map[string]bool, bool) {
	t := map[string]bool{author: true}
	for _, a := range audience {
		if a == shared.AudienceAll {
			return t, true
		}
		t[a] = true
	}
	return t, false
}

// recordWrite audits a household write and announces it.
func (h *household) recordWrite(ctx context.Context, p principal.Principal, action, itemID string, bytes int,
	author string, audience []string, change string) {
	h.audit(members.Event{Event: members.EventSharedWrite, Principal: p.ID, Tool: "Shared", Action: action,
		Item: itemID, Bytes: bytes, SessionKey: types.RequestSessionKey(ctx)})
	targets, all := changeTargets(author, audience)
	targets[p.ID] = true
	h.notify(targets, all, itemID, change)
}
