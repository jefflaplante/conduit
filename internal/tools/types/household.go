package types

import (
	"context"

	"conduit/internal/principal"
	"conduit/internal/shared"
)

// Household sharing (multi-user design 6.1-6.3, phase 3). The Shared and
// Relay tools reach the household space and other people only through the
// services below, which the gateway binds to one principal: every call
// acts for, and is filtered for, that principal, whatever the arguments
// say. The owner's view comes from Household.For(principal.Owner); a
// member's is put on their ToolServices by For. The system has none.

// SharedPerson is someone the caller may name in an audience or Relay to.
type SharedPerson struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	// Relay reports whether the caller may send them a message now.
	Relay bool `json:"relay"`
	// You marks the caller.
	You bool `json:"you,omitempty"`
}

// SharedItemView is a shared item as one caller sees it: author and
// audience names resolved (and hidden where the household settings say).
type SharedItemView struct {
	shared.Item
	AuthorName    string   `json:"author_name"`
	UpdatedByName string   `json:"updated_by_name,omitempty"`
	AudienceNames []string `json:"audience_names,omitempty"`
	// CanChange: the caller may edit or delete it.
	CanChange bool `json:"can_change"`
	// Entries with names resolved (a list, Get only).
	EntryViews []SharedItemView `json:"entries,omitempty"`
}

// SharedService is the household space for one principal.
type SharedService interface {
	People(ctx context.Context) ([]SharedPerson, error)
	List(ctx context.Context, kind string, limit int) ([]SharedItemView, error)
	Get(ctx context.Context, id string) (SharedItemView, error)
	Search(ctx context.Context, query string, limit int) ([]SharedItemView, error)
	Create(ctx context.Context, in shared.NewItem) (SharedItemView, error)
	Update(ctx context.Context, id string, u shared.Update) (SharedItemView, error)
	AppendItem(ctx context.Context, listID, text string) (SharedItemView, error)
	CheckItem(ctx context.Context, id string, checked bool) (SharedItemView, error)
	Delete(ctx context.Context, id string) error
	// Published and SetPublished are the owner's published household
	// notes; a member's view refuses both. SetPublished writes nothing: it
	// asks the owner to confirm the exact text and returns the code.
	Published(ctx context.Context) (string, error)
	SetPublished(ctx context.Context, text string) (string, error)
}

// RelayMessage is one received relay as its recipient's agent sees it.
type RelayMessage struct {
	From     string `json:"from"`
	FromName string `json:"from_name"`
	Text     string `json:"text"`
	At       string `json:"at"`
}

// RelayResult is the answer to a send: the confirmation the sender must
// give in their own channel.
type RelayResult struct {
	To     string `json:"to"`
	ToName string `json:"to_name"`
	Code   string `json:"code"`
	Text   string `json:"text"`
}

// RelayService sends and receives relays for one principal.
type RelayService interface {
	People(ctx context.Context) ([]SharedPerson, error)
	// Send asks the sender to confirm text for recipient to; it is
	// delivered only when the sender answers the confirmation.
	Send(ctx context.Context, to, text string) (RelayResult, error)
	Inbox(ctx context.Context, limit int) ([]RelayMessage, error)
	Mute(ctx context.Context, sender string, on bool) error
	Mutes(ctx context.Context) ([]SharedPerson, error)
}

// Household resolves the household services of a principal. The gateway
// implements it; both are nil for the system and for a principal who may
// not share now (no household, member disabled, sharing off).
type Household interface {
	For(p principal.Principal) (SharedService, RelayService)
}

// HouseholdFor returns p's household services when the turn in ctx may
// use them (principal.ToolAllowedIn: the owner with members, a member
// with sharing on), else nils.
func (s *ToolServices) HouseholdFor(ctx context.Context, p principal.Principal) (SharedService, RelayService) {
	if s == nil || !principal.SharingEnabled(ctx, p) {
		return nil, nil
	}
	switch {
	case p.IsMember():
		v := s.For(p)
		return v.Shared, v.Relay
	case p.IsOwner() && s.Household != nil:
		return s.Household.For(p)
	}
	return nil, nil
}
