package members

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"conduit/internal/entities"
)

// Member home (multi-user design 6.4, phase 4): the member's own home
// screen (Limits.Home) and the home devices the owner granted them
// (Member.HomeGrants). Grants are default deny: a member with home on but
// no grants has a home screen of their own and sees no device at all.
//
// A grant names entity ids and areas. An area is its stable id (Home
// Assistant's area_id), never a display name, and covers only lights and
// fans (AreaDomains); every other device is granted by id. Locks, alarm
// panels, scenes and scripts are never grantable (entities.NeverGrantable): an entry naming
// one is refused when it is written (Grant) and when the registry is
// loaded, and Allows refuses such an entity whatever an area grant says.
// MaxTier caps the tier of what is granted: direct (the default) or
// confirm; the locked tier is never available to a member.

// Bounds on a member's grants.
const (
	maxGrantEntities = 256
	maxGrantAreas    = 32
	maxAreaName      = 64
)

// HomeGrants are the home devices one member may see and control.
type HomeGrants struct {
	Entities []string `json:"entities,omitempty"`
	Areas    []string `json:"areas,omitempty"`
	// MaxTier is "direct" (default when empty) or "confirm".
	MaxTier string `json:"max_tier,omitempty"`
}

// Empty reports whether g grants nothing.
func (g *HomeGrants) Empty() bool {
	return g == nil || (len(g.Entities) == 0 && len(g.Areas) == 0)
}

// maxTier is g's cap as an entities.Tier.
func (g *HomeGrants) maxTier() entities.Tier {
	if g == nil || g.MaxTier == "" {
		return entities.TierDirect
	}
	return entities.Tier(g.MaxTier)
}

// AreaDomains are the only domains an area grant covers: lights and fans.
// A switch can power anything, a cover is a door or a gate, a sensor
// reports presence; those are granted by entity id only, whatever
// max_tier says.
var AreaDomains = map[string]bool{entities.DomainLight: true, entities.DomainFan: true}

// Allows reports whether the entity id, in the area with the stable id
// areaID ("" when the source has none) and at tier (the registry's tier
// now), is granted. See Match.
func (g *HomeGrants) Allows(id, areaID string, tier entities.Tier) bool {
	ok, _ := g.Match(id, areaID, tier)
	return ok
}

// Match is Allows that also says whether the grant came from an area: never
// for a never-grantable domain or the locked tier, a confirm-tier entity
// only when MaxTier is confirm, and otherwise when the id is listed or, for
// a light or a fan only, its area id is (compared exactly: area grants
// store ids, never display names). A nil g matches nothing.
func (g *HomeGrants) Match(id, areaID string, tier entities.Tier) (ok, byArea bool) {
	if g.Empty() || !entities.ValidID(id) || entities.NeverGrantable(entities.DomainOf(id)) {
		return false, false
	}
	switch tier {
	case entities.TierDirect:
	case entities.TierConfirm:
		if g.maxTier() != entities.TierConfirm {
			return false, false
		}
	default:
		return false, false
	}
	for _, e := range g.Entities {
		if e == id {
			return true, false
		}
	}
	if areaID == "" || !AreaDomains[entities.DomainOf(id)] {
		return false, false
	}
	for _, a := range g.Areas {
		if a == areaID {
			return true, true
		}
	}
	return false, false
}

// validate checks g as stored in the registry.
func (g *HomeGrants) validate() error {
	if g == nil {
		return nil
	}
	switch g.MaxTier {
	case "", string(entities.TierDirect), string(entities.TierConfirm):
	default:
		return fmt.Errorf("max_tier %q (want %q or %q; the locked tier is never available to a member)", g.MaxTier, entities.TierDirect, entities.TierConfirm)
	}
	if len(g.Entities) > maxGrantEntities {
		return fmt.Errorf("more than %d granted entities", maxGrantEntities)
	}
	if len(g.Areas) > maxGrantAreas {
		return fmt.Errorf("more than %d granted areas", maxGrantAreas)
	}
	for _, id := range g.Entities {
		if err := grantableEntity(id); err != nil {
			return err
		}
	}
	for _, a := range g.Areas {
		if err := validArea(a); err != nil {
			return err
		}
	}
	return nil
}

// ErrNotGrantable refuses a grant of a lock, alarm panel, scene or script.
var ErrNotGrantable = errors.New("locks, alarm panels, scenes and scripts can never be granted to a member")

func grantableEntity(id string) error {
	if !entities.ValidID(id) {
		return fmt.Errorf("%q is not an entity id (domain.object, e.g. light.guest_room)", id)
	}
	if entities.NeverGrantable(entities.DomainOf(id)) {
		return fmt.Errorf("%w: %s", ErrNotGrantable, id)
	}
	return nil
}

func validArea(a string) error {
	if !entities.ValidAreaID(a) {
		return fmt.Errorf("area %q is not an area id (1-64 of A-Z, a-z, 0-9, '_', '-'; an area without a stable id cannot be granted)", a)
	}
	return nil
}

// HomeOn reports whether the member's home screen and granted devices
// are turned on.
func (m Member) HomeOn() bool { return m.Limits.Home }

// MemoryOn reports whether the member's own memory is on. A guest never
// has memory (design 6.4), whatever the entry says.
func (m Member) MemoryOn() bool { return m.Limits.Memory && m.Kind != KindGuest }

// Grants returns the member's grants, nil when none.
func (m Member) Grants() *HomeGrants {
	if m.HomeGrants.Empty() {
		return nil
	}
	g := *m.HomeGrants
	g.Entities = append([]string(nil), g.Entities...)
	g.Areas = append([]string(nil), g.Areas...)
	return &g
}

func (f *File) member(id string) (*Member, error) {
	for i := range f.Members {
		if f.Members[i].ID == id {
			return &f.Members[i], nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
}

// SetHome turns member id's home on or off (Limits.Home). Off keeps the
// grants and the member's tiles; they are simply not used.
func (f *File) SetHome(id string, on bool) error {
	m, err := f.member(id)
	if err != nil {
		return err
	}
	m.Limits.Home = on
	return nil
}

// Grant adds entity ids and areas to member id's grants. Nothing is
// changed when any of them is refused.
func (f *File) Grant(id string, ids, areas []string) error {
	m, err := f.member(id)
	if err != nil {
		return err
	}
	next := HomeGrants{}
	if m.HomeGrants != nil {
		next = *m.HomeGrants
	}
	next.Entities = mergeSorted(next.Entities, ids)
	next.Areas = mergeSorted(next.Areas, areas)
	if err := next.validate(); err != nil {
		return err
	}
	m.HomeGrants = &next
	return nil
}

// Ungrant removes entity ids and areas from member id's grants, or every
// grant when all is set.
func (f *File) Ungrant(id string, ids, areas []string, all bool) error {
	m, err := f.member(id)
	if err != nil {
		return err
	}
	if all || m.HomeGrants == nil {
		m.HomeGrants = nil
		return nil
	}
	g := *m.HomeGrants
	g.Entities = without(g.Entities, ids, false)
	g.Areas = without(g.Areas, areas, false)
	if g.Empty() && g.MaxTier == "" {
		m.HomeGrants = nil
		return nil
	}
	m.HomeGrants = &g
	return nil
}

// SetMaxTier sets the highest tier member id may control: "direct" or
// "confirm".
func (f *File) SetMaxTier(id, tier string) error {
	m, err := f.member(id)
	if err != nil {
		return err
	}
	next := HomeGrants{}
	if m.HomeGrants != nil {
		next = *m.HomeGrants
	}
	next.MaxTier = tier
	if tier == string(entities.TierDirect) {
		next.MaxTier = ""
	}
	if err := next.validate(); err != nil {
		return err
	}
	m.HomeGrants = &next
	return nil
}

func mergeSorted(have, add []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range [][]string{have, add} {
		for _, s := range list {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}

func without(have, drop []string, fold bool) []string {
	var out []string
	for _, s := range have {
		keep := true
		for _, d := range drop {
			if s == d || (fold && strings.EqualFold(s, d)) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, s)
		}
	}
	return out
}
