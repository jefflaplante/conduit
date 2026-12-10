package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"conduit/internal/entities"
)

// The home device index (phase 4): <data_dir>/members/home-index.json,
// written by the running gateway (mode 0600, only once the install has
// members and home devices run) so that `conduit member grant` and
// `conduit member grants`, which run in another process, can resolve area
// names to their stable ids, warn about ids that match no device and
// print what a member's grants cover now. It holds ids, domains, tiers and
// area ids and names, nothing else, and is never read by the gateway to
// decide anything: grants are always evaluated against the live registry.

// HomeIndexFile is the index's file name in the members directory.
const HomeIndexFile = "home-index.json"

// HomeIndex is the index.
type HomeIndex struct {
	WrittenAt time.Time         `json:"written_at"`
	Areas     []HomeIndexArea   `json:"areas"`
	Entities  []HomeIndexEntity `json:"entities"`
}

// HomeIndexArea is one area with a stable id.
type HomeIndexArea struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// HomeIndexEntity is one device.
type HomeIndexEntity struct {
	ID     string        `json:"id"`
	Domain string        `json:"domain"`
	Tier   entities.Tier `json:"tier"`
	AreaID string        `json:"area_id,omitempty"`
	// Security: entities.IsSecurity of the device (an area grant never
	// covers it).
	Security bool `json:"security,omitempty"`
}

// BuildHomeIndex makes the index of list (the registry's entities).
func BuildHomeIndex(list []entities.Entity, now time.Time) *HomeIndex {
	idx := &HomeIndex{WrittenAt: now.UTC(), Areas: []HomeIndexArea{}, Entities: []HomeIndexEntity{}}
	areas := map[string]string{}
	for _, e := range list {
		idx.Entities = append(idx.Entities, HomeIndexEntity{ID: e.ID, Domain: e.Domain, Tier: e.Tier, AreaID: e.AreaID,
			Security: entities.IsSecurity(e)})
		if e.AreaID != "" {
			areas[e.AreaID] = e.Area
		}
	}
	for id, name := range areas {
		idx.Areas = append(idx.Areas, HomeIndexArea{ID: id, Name: name})
	}
	sort.Slice(idx.Areas, func(i, j int) bool { return idx.Areas[i].ID < idx.Areas[j].ID })
	sort.Slice(idx.Entities, func(i, j int) bool { return idx.Entities[i].ID < idx.Entities[j].ID })
	return idx
}

// WriteHomeIndex writes idx under dataRoot atomically (0600 in a 0700
// directory).
func WriteHomeIndex(dataRoot string, idx *HomeIndex) error {
	dir := Dir(dataRoot)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".home-index-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, HomeIndexFile))
}

// ErrNoHomeIndex: the gateway has not written the index (not running with
// home devices, or no members yet).
var ErrNoHomeIndex = errors.New("no device index yet: the gateway writes it while it runs with home devices on")

// ReadHomeIndex reads the index under dataRoot.
func ReadHomeIndex(dataRoot string) (*HomeIndex, error) {
	raw, err := os.ReadFile(filepath.Join(Dir(dataRoot), HomeIndexFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoHomeIndex
	}
	if err != nil {
		return nil, err
	}
	var idx HomeIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, fmt.Errorf("device index is not valid: %w", err)
	}
	return &idx, nil
}

// ResolveArea turns what the owner typed into an area id: the id itself,
// or the exact (case-sensitive) current name of exactly one area.
func (idx *HomeIndex) ResolveArea(arg string) (string, error) {
	var byName []string
	for _, a := range idx.Areas {
		if a.ID == arg {
			return a.ID, nil
		}
		if a.Name == arg {
			byName = append(byName, a.ID)
		}
	}
	switch len(byName) {
	case 1:
		return byName[0], nil
	case 0:
		return "", fmt.Errorf("no area has the id or the exact name %q (areas: %s)", arg, idx.areaList())
	}
	return "", fmt.Errorf("more than one area is named %q; give its id (%v)", arg, byName)
}

func (idx *HomeIndex) areaList() string {
	if len(idx.Areas) == 0 {
		return "none with a stable id"
	}
	s := ""
	for i, a := range idx.Areas {
		if i > 0 {
			s += ", "
		}
		s += fmt.Sprintf("%s (%q)", a.ID, a.Name)
	}
	return s
}

// HasEntity reports whether id is a device in the index.
func (idx *HomeIndex) HasEntity(id string) bool {
	for _, e := range idx.Entities {
		if e.ID == id {
			return true
		}
	}
	return false
}

// ResolvedGrant is one device a member's grants concern now: covered, or
// granted by id or in a granted area and still not covered.
type ResolvedGrant struct {
	HomeIndexEntity
	// Decision says why it is or is not covered (members.Decision).
	Decision Decision
}

// Resolve lists every device g concerns in idx now (covered or not, with
// the reason), and the stored grants that match no device (entity ids that
// are no device, areas with no device).
func (idx *HomeIndex) Resolve(g *HomeGrants) (concerned []ResolvedGrant, unmatched []string) {
	if g.Empty() {
		return nil, nil
	}
	seenEntity, seenArea := map[string]bool{}, map[string]bool{}
	for _, e := range idx.Entities {
		d := g.DecideFor(e.ID, e.AreaID, e.Tier, e.Security)
		if d == DecisionNone {
			continue
		}
		seenEntity[e.ID] = true
		if e.AreaID != "" {
			seenArea[e.AreaID] = true
		}
		concerned = append(concerned, ResolvedGrant{HomeIndexEntity: e, Decision: d})
	}
	for _, id := range g.Entities {
		if !seenEntity[id] {
			unmatched = append(unmatched, "entity "+id)
		}
	}
	for _, a := range g.Areas {
		if !seenArea[a] {
			unmatched = append(unmatched, "area "+a)
		}
	}
	return concerned, unmatched
}
