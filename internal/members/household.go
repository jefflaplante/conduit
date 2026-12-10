package members

import (
	"errors"
	"fmt"
	"sort"
)

// Household settings (multi-user design 6.1-6.3 and open questions 4 and
// 5, phase 3): the owner's choices about what members may see of each
// other and whom they may message. They live in the registry (File.
// Household), written only by `conduit member household`, so they change
// without code or a config approval, and the gateway re-reads them with
// the registry.
//
// The defaults are the design's recommendation for question 4: members
// see each other's display names and may Relay to each other and to the
// owner, nothing else. Question 5 (no memory across people) is not a
// setting: no code path reads one person's notes, Brain or conversations
// for another, and the household space and Relay are the only channels
// between people.

// Household is the on-disk form; a nil field means the default.
type Household struct {
	// MemberNamesVisible: members see other members' display names and can
	// name them (Shared audiences, Relay). Off, a member sees only the
	// owner and themselves, and other members' items show their author as
	// "a household member". Default on.
	MemberNamesVisible *bool `json:"member_names_visible,omitempty"`
	// RelayBetweenMembers: a member may Relay to another member (needs
	// MemberNamesVisible too). Default on.
	RelayBetweenMembers *bool `json:"relay_between_members,omitempty"`
	// RelayToOwner: a member may Relay to the owner. Default on. The owner
	// may always Relay to a member.
	RelayToOwner *bool `json:"relay_to_owner,omitempty"`
	// OwnerName is how members, shared items and relay notices name the
	// owner. Default "the owner".
	OwnerName string `json:"owner_name,omitempty"`
	// RelayPerHour bounds the messages one person may ask to send in an
	// hour (a confirmation prompt counts). Default DefaultRelayPerHour.
	RelayPerHour int `json:"relay_per_hour,omitempty"`
}

// HouseholdSettings are the resolved settings.
type HouseholdSettings struct {
	MemberNamesVisible  bool
	RelayBetweenMembers bool
	RelayToOwner        bool
	OwnerName           string
	RelayPerHour        int
}

// Household defaults and the owner's household caps (the owner has no
// Limits entry).
const (
	DefaultOwnerName    = "the owner"
	DefaultRelayPerHour = 10
	maxRelayPerHour     = 1000

	OwnerMaxSharedItems     = 1000
	OwnerMaxSharedItemBytes = 32 << 10
	OwnerMaxSharedBytes     = 16 << 20
	// MaxHouseholdBytes bounds the whole household space, whoever wrote
	// it: a write past it is refused.
	MaxHouseholdBytes = 64 << 20
	// MaxPublishedBytes bounds published.md (it goes into every member's
	// prompt, where it is cut again to a fixed size).
	MaxPublishedBytes = 8 << 10
)

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// Effective returns h with defaults filled in. A nil h is the defaults.
func (h *Household) Effective() HouseholdSettings {
	out := HouseholdSettings{MemberNamesVisible: true, RelayBetweenMembers: true, RelayToOwner: true,
		OwnerName: DefaultOwnerName, RelayPerHour: DefaultRelayPerHour}
	if h == nil {
		return out
	}
	out.MemberNamesVisible = boolOr(h.MemberNamesVisible, true)
	out.RelayBetweenMembers = boolOr(h.RelayBetweenMembers, true) && out.MemberNamesVisible
	out.RelayToOwner = boolOr(h.RelayToOwner, true)
	if h.OwnerName != "" {
		out.OwnerName = h.OwnerName
	}
	if h.RelayPerHour > 0 {
		out.RelayPerHour = h.RelayPerHour
	}
	return out
}

func (h *Household) validate() error {
	if h.OwnerName != "" {
		if _, err := cleanDisplayName(h.OwnerName); err != nil {
			return fmt.Errorf("owner_name: %w", err)
		}
	}
	if h.RelayPerHour < 0 || h.RelayPerHour > maxRelayPerHour {
		return fmt.Errorf("relay_per_hour must be 1-%d (0 = default %d)", maxRelayPerHour, DefaultRelayPerHour)
	}
	return nil
}

// SetOwnerName sets the owner's name in the household settings ("" = the
// default).
func (f *File) SetOwnerName(name string) error {
	if name != "" {
		clean, err := cleanDisplayName(name)
		if err != nil {
			return err
		}
		name = clean
	}
	f.household().OwnerName = name
	return nil
}

// SetHouseholdSwitch sets one boolean household setting by its JSON name.
func (f *File) SetHouseholdSwitch(name string, on bool) error {
	h := f.household()
	v := on
	switch name {
	case "member_names_visible":
		h.MemberNamesVisible = &v
	case "relay_between_members":
		h.RelayBetweenMembers = &v
	case "relay_to_owner":
		h.RelayToOwner = &v
	default:
		return fmt.Errorf("unknown household setting %q", name)
	}
	return nil
}

// SetRelayPerHour sets the relay rate (0 = the default).
func (f *File) SetRelayPerHour(n int) error {
	if n < 0 || n > maxRelayPerHour {
		return fmt.Errorf("relay per hour must be 0-%d", maxRelayPerHour)
	}
	f.household().RelayPerHour = n
	return nil
}

func (f *File) household() *Household {
	if f.Household == nil {
		f.Household = &Household{}
	}
	return f.Household
}

// SharedCaps are one principal's caps on the household space.
type SharedCaps struct {
	MaxItems     int
	MaxItemBytes int
	MaxBytes     int64
}

// SharedCaps returns m's household caps (defaults filled in).
func (m Member) SharedCaps() SharedCaps {
	l := m.Limits.Effective()
	return SharedCaps{MaxItems: l.MaxSharedItems, MaxItemBytes: l.MaxSharedItemBytes, MaxBytes: l.MaxSharedBytes}
}

// OwnerSharedCaps are the owner's household caps.
func OwnerSharedCaps() SharedCaps {
	return SharedCaps{MaxItems: OwnerMaxSharedItems, MaxItemBytes: OwnerMaxSharedItemBytes, MaxBytes: OwnerMaxSharedBytes}
}

// HouseholdView is what the gateway needs of the registry for sharing:
// the settings and the members. Members is sorted by ID.
type HouseholdView struct {
	Settings HouseholdSettings
	Members  []Member
}

// ErrNoHousehold is returned when the registry lists no member: there is
// no household to share with.
var ErrNoHousehold = errors.New("this gateway has no household members")

// Household returns the household settings and members. An install
// without members (or an unreadable registry) has no household.
func (s *Store) Household() (HouseholdView, error) {
	if s == nil {
		return HouseholdView{}, ErrNoHousehold
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.currentLocked()
	if err != nil {
		return HouseholdView{}, err
	}
	if len(f.Members) == 0 {
		return HouseholdView{}, ErrNoHousehold
	}
	ms := append([]Member(nil), f.Members...)
	sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
	return HouseholdView{Settings: f.Household.Effective(), Members: ms}, nil
}

// HasHousehold reports whether the registry lists at least one member
// (in any state). It is the owner's sharing switch: an install without
// members never shows the owner the household tools. An unreadable
// registry counts as no household (the tools hide; nothing is granted).
func (s *Store) HasHousehold() bool {
	_, err := s.Household()
	return err == nil
}
