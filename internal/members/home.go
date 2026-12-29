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
// Assistant's area_id), never a display name, and covers every device in
// it except security devices (entities.IsSecurity: cameras, sirens,
// trackers, door/gate/garage covers, door/window/motion sensors, and
// anything whose class is unknown), which are granted by id only. Locks,
// alarm panels, scenes and scripts are never grantable
// (entities.NeverGrantable): an entry naming one is refused when it is
// written (Grant) and when the registry is loaded, and Decide refuses such
// an entity whatever a grant says. A deny list (Deny) always wins. MaxTier
// caps the tier of what is granted: direct (the default) or confirm; the
// locked tier is never available to a member.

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
	// Deny are entity ids this member never gets, whatever an area or
	// entity grant says (a relay that opens a door looks like any switch).
	Deny []string `json:"deny,omitempty"`
}

// Empty reports whether g grants nothing (a deny list alone grants
// nothing).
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

// Decision is what a member's grants say about one device.
type Decision string

// Decisions. Covered: DecisionEntity, DecisionArea. Not covered although
// the device is granted by id or is in a granted area: the other reasons.
const (
	DecisionNone     Decision = ""         // neither granted by id nor in a granted area
	DecisionEntity   Decision = "entity"   // granted by its id
	DecisionArea     Decision = "area"     // in a granted area
	DecisionDenied   Decision = "denied"   // on the member's deny list
	DecisionNever    Decision = "never"    // a lock, alarm panel, scene or script
	DecisionTier     Decision = "tier"     // its tier is above max_tier (or locked)
	DecisionSecurity Decision = "security" // in a granted area, but a security device (entities.IsSecurity)
)

// Covered reports whether d grants the device.
func (d Decision) Covered() bool { return d == DecisionEntity || d == DecisionArea }

// Decide says whether e (as the registry has it now) is granted, and why
// or why not. An area grant covers every device in that area (matched by
// its stable area id, exactly) except security devices
// (entities.IsSecurity), which are granted only by their own id. In every
// case: the deny list wins, a lock, alarm panel, scene or script is never
// granted, and the tier must be direct, or confirm with max_tier confirm.
func (g *HomeGrants) Decide(e entities.Entity) Decision {
	return g.DecideFor(e.ID, e.AreaID, e.Tier, entities.IsSecurity(e))
}

// DecideFor is Decide from the facts alone (security: entities.IsSecurity
// of the device), for a caller that only has those (the device index).
func (g *HomeGrants) DecideFor(id, areaID string, tier entities.Tier, security bool) Decision {
	if g.Empty() || !entities.ValidID(id) {
		return DecisionNone
	}
	listed, inArea := contains(g.Entities, id), areaID != "" && contains(g.Areas, areaID)
	switch {
	case !listed && !inArea:
		return DecisionNone
	case contains(g.Deny, id):
		return DecisionDenied
	case entities.NeverGrantable(entities.DomainOf(id)):
		return DecisionNever
	}
	switch tier {
	case entities.TierDirect:
	case entities.TierConfirm:
		if g.maxTier() != entities.TierConfirm {
			return DecisionTier
		}
	default:
		return DecisionTier
	}
	if listed {
		return DecisionEntity
	}
	if security {
		return DecisionSecurity
	}
	return DecisionArea
}

// Match reports whether e is granted and whether by an area.
func (g *HomeGrants) Match(e entities.Entity) (ok, byArea bool) {
	d := g.Decide(e)
	return d.Covered(), d == DecisionArea
}

// Allows reports whether e is granted.
func (g *HomeGrants) Allows(e entities.Entity) bool { return g.Decide(e).Covered() }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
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
	if len(g.Deny) > maxGrantEntities {
		return fmt.Errorf("more than %d denied entities", maxGrantEntities)
	}
	for _, id := range g.Deny {
		if !entities.ValidID(id) {
			return fmt.Errorf("deny: %q is not an entity id", id)
		}
	}
	return nil
}

// ErrNotGrantable refuses a grant of a lock, alarm panel, scene or script.
var ErrNotGrantable = errors.New("locks, alarm panels, scenes, scripts and automations can never be granted to a member")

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

// CamerasOn reports whether the member may see the owner's cameras: the
// switch, and never for a guest whatever the file says.
func (m Member) CamerasOn() bool { return m.Limits.Cameras && m.Kind != KindGuest }

// RecordingsOn reports whether the member may look back at what the cameras
// saw: its own switch, on top of the cameras one.
func (m Member) RecordingsOn() bool { return m.CamerasOn() && m.Limits.Recordings }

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
	g.Deny = append([]string(nil), g.Deny...)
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
	if m.HomeGrants == nil {
		return nil
	}
	g := *m.HomeGrants
	if all {
		// Every grant goes; the deny list stays.
		g.Entities, g.Areas, g.MaxTier = nil, nil, ""
	}
	g.Entities = without(g.Entities, ids, false)
	g.Areas = without(g.Areas, areas, false)
	if g.Empty() && g.MaxTier == "" && len(g.Deny) == 0 {
		m.HomeGrants = nil
		return nil
	}
	m.HomeGrants = &g
	return nil
}

// DenyEntities adds entity ids to member id's deny list (they always win
// over area and entity grants), or removes them when undeny.
func (f *File) DenyEntities(id string, ids []string, undeny bool) error {
	m, err := f.member(id)
	if err != nil {
		return err
	}
	next := HomeGrants{}
	if m.HomeGrants != nil {
		next = *m.HomeGrants
	}
	if undeny {
		next.Deny = without(next.Deny, ids, false)
	} else {
		next.Deny = mergeSorted(next.Deny, ids)
	}
	if err := next.validate(); err != nil {
		return err
	}
	if next.Empty() && next.MaxTier == "" && len(next.Deny) == 0 {
		m.HomeGrants = nil
		return nil
	}
	m.HomeGrants = &next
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
