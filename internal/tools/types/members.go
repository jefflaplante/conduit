package types

import (
	"context"
	"time"

	"conduit/internal/members"
	"conduit/internal/principal"
)

// Member memory (multi-user design 5.2 and 7, phase 2). A household
// member's notes, profile, Brain and conversations are their own stores,
// files under <data_dir>/members/<id>/ plus the sessions recorded for
// their principal. Tools reach them only through ToolServices.For, which
// builds a services value holding nothing but those stores: a member's
// turn cannot be handed the owner's Brain, search index, session store,
// workspace or configuration, because the value it gets has none of them.

// NotesService is one member's notes and profile (members.Notes behind the
// gateway's audit and limits).
type NotesService interface {
	List(ctx context.Context) ([]members.NoteInfo, error)
	Read(ctx context.Context, name string) (string, error)
	Write(ctx context.Context, name, content string) (int, error)
	Append(ctx context.Context, name, content string) (int, error)
	Delete(ctx context.Context, name string) error
	Search(ctx context.Context, query string, limit int) ([]members.NoteHit, error)
	Profile(ctx context.Context) (string, error)
	SetProfile(ctx context.Context, content string) (int, error)
}

// MemberMessage is one hit from a member's own conversations.
type MemberMessage struct {
	SessionKey string  `json:"session_key"`
	Role       string  `json:"role"`
	Content    string  `json:"content"`
	Timestamp  string  `json:"timestamp"`
	Score      float64 `json:"score"`
}

// MemberMessageSearcher searches the messages of the sessions recorded for
// one member, filtered in SQL before ranking and LIMIT.
type MemberMessageSearcher interface {
	SearchOwnMessages(ctx context.Context, query string, limit int) ([]MemberMessage, error)
}

// MemberView is what MemberStores returns for one member. A nil field is a
// store the member does not have (Brain off in the config).
type MemberView struct {
	Brain    BrainService
	Notes    NotesService
	Messages MemberMessageSearcher
	Meaning  MemberMeaningSearcher
	// Reminders are the member's own (nil: none for this account).
	Reminders ReminderService
	// Photos are the pictures the member sent (nil: none for this account).
	Photos PhotoService
	// Skills are the ones the owner shares (nil: none for this account).
	Skills SkillService
}

// SkillService reads the skills the owner shares with a member.
type SkillService interface {
	// Skill returns the instructions of the skill called name.
	Skill(ctx context.Context, name string) (string, error)
}

// PhotoService reads the pictures one member sent.
type PhotoService interface {
	// Photo takes the id, or its first 12 digits.
	Photo(ctx context.Context, id string) (data []byte, mediaType string, err error)
}

// ReminderService is one member's reminders and scheduled tasks.
type ReminderService interface {
	List(ctx context.Context) ([]Reminder, error)
	Set(ctx context.Context, r NewReminder) (Reminder, error)
	// Delete returns the text of the one it removed.
	Delete(ctx context.Context, id string) (string, error)
}

// NewReminder is a reminder to make; the time as the caller wrote it.
type NewReminder struct {
	Text       string
	Task       bool
	InMinutes  int
	At, Repeat string
	Zone       string
}

// Reminder is one that is set.
type Reminder struct {
	ID, Text string
	Task     bool
	Schedule string // cron expression; "" = once
	At       time.Time
}

// MemberMeaningSearcher searches one member's own notes, facts and messages
// by meaning. Nil when the gateway does not offer it.
type MemberMeaningSearcher interface {
	SearchByMeaning(ctx context.Context, query string, limit int) (MemberMeaningHits, error)
}

// MemberMeaningHits are the nearest things of each kind, best first, and
// the configured weights for merging them with those of the word search.
type MemberMeaningHits struct {
	WordWeight, MeaningWeight float64

	Notes    []MemberMeaningNote
	Facts    []*BrainEntry
	Messages []MemberMessage
}

// MemberMeaningNote is the passage of a note that is near the query.
type MemberMeaningNote struct{ Name, Text string }

// MemberStores resolves member stores. The gateway implements it; it
// refuses (nil fields) a member who is not registered and active.
type MemberStores interface {
	For(p principal.Principal) MemberView
}

// For returns the services a tool may use for p. The owner and the system
// get s unchanged (what they had before members existed). A member gets a
// new value holding only the member's own stores, the household space and
// Relay bound to the member (phase 3), the HTTP client and the session
// surface; every other
// service is nil, so a tool that reaches for one fails closed. With no
// Members resolver a member gets no stores.
func (s *ToolServices) For(p principal.Principal) *ToolServices {
	if s == nil {
		return &ToolServices{}
	}
	if !p.IsMember() {
		return s
	}
	out := &ToolServices{WebClient: s.WebClient, Surface: s.Surface}
	// Phase 4: the member's own view of home devices (grants only), or
	// none.
	if hp, ok := s.Home.(MemberHomeProvider); ok {
		out.Home = hp.HomeFor(p)
	}
	if s.Household != nil {
		out.Shared, out.Relay = s.Household.For(p)
	}
	if s.Members == nil {
		return out
	}
	v := s.Members.For(p)
	out.Brain, out.Notes, out.MemberMessages = v.Brain, v.Notes, v.Messages
	out.MemberMeaning = v.Meaning
	out.Reminders = v.Reminders
	out.Photos = v.Photos
	out.Skills = v.Skills
	return out
}

// ForContext is For with the principal of ctx (none = system).
func (s *ToolServices) ForContext(ctx context.Context) *ToolServices {
	p, _ := principal.From(ctx)
	return s.For(p)
}

// MemberToolDefinition is implemented by tools whose member variant has
// its own description or parameters (a member's Brain has no REM cycle;
// a member's Canvas lists no owner-declared node types). The member
// catalog uses these instead of Description and Parameters.
type MemberToolDefinition interface {
	MemberDescription() string
	MemberParameters() map[string]interface{}
}

// MemberHomeToolDefinition is implemented by tools whose member variant
// describes more when the member's home is on (phase 4: the Widget tool's
// home tiles). Without the home switch the member catalog keeps
// MemberDescription, so it stays exactly as before.
type MemberHomeToolDefinition interface {
	MemberHomeDescription() string
}

// HouseholdToolDefinition is implemented by tools whose owner variant
// does more once the household has members (phase 4: the Widget tool's
// share action). The owner's catalog uses it only with the owner's
// sharing switch on (principal.SharingEnabled); without members the
// tool's own Description and Parameters are used, unchanged.
type HouseholdToolDefinition interface {
	HouseholdDescription() string
	HouseholdParameters() map[string]interface{}
}
