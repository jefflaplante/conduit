package members

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/entities"
)

func testIndex() []entities.Entity {
	return []entities.Entity{
		{ID: "light.guest_lamp", Domain: "light", Tier: entities.TierDirect, AreaID: "guest_room", Area: "Guest room"},
		{ID: "fan.guest", Domain: "fan", Tier: entities.TierDirect, AreaID: "guest_room", Area: "Guest room"},
		{ID: "switch.guest_heater", Domain: "switch", Tier: entities.TierDirect, AreaID: "guest_room", Area: "Guest room"},
		{ID: "cover.guest_blind", Domain: "cover", Tier: entities.TierConfirm, AreaID: "guest_room", Area: "Guest room"},
		{ID: "binary_sensor.guest_motion", Domain: "binary_sensor", Tier: entities.TierDirect, AreaID: "guest_room", Area: "Guest room"},
		{ID: "light.kitchen", Domain: "light", Tier: entities.TierDirect, AreaID: "kitchen", Area: "Kitchen"},
		{ID: "light.k", Domain: "light", Tier: entities.TierDirect, AreaID: "kelvin", Area: "KitchenK"},
	}
}

func TestHomeIndexRoundTripAndResolve(t *testing.T) {
	root := t.TempDir()
	if _, err := ReadHomeIndex(root); !errors.Is(err, ErrNoHomeIndex) {
		t.Fatalf("missing index = %v", err)
	}
	if err := WriteHomeIndex(root, BuildHomeIndex(testIndex(), time.Now())); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(Dir(root), HomeIndexFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("index mode = %v %v", info, err)
	}
	idx, err := ReadHomeIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	// Areas resolve by id or exact current name only.
	for arg, want := range map[string]string{"guest_room": "guest_room", "Guest room": "guest_room", "Kitchen": "kitchen", "kelvin": "kelvin"} {
		if got, err := idx.ResolveArea(arg); err != nil || got != want {
			t.Errorf("ResolveArea(%q) = %q %v", arg, got, err)
		}
	}
	for _, bad := range []string{"guest room", "GUEST ROOM", "kitchenK", "KITCHEN", "Garage"} {
		if got, err := idx.ResolveArea(bad); err == nil {
			t.Errorf("ResolveArea(%q) = %q", bad, got)
		}
	}
	// What an area grant covers now: lights and fans of that area only;
	// the switch, cover and motion sensor need an entity grant.
	g := &HomeGrants{Entities: []string{"cover.guest_blind", "light.gone"}, Areas: []string{"guest_room", "attic"}, MaxTier: "confirm"}
	covered, unmatched := idx.Resolve(g)
	var got []string
	for _, c := range covered {
		got = append(got, c.ID+"="+c.Why)
	}
	want := "cover.guest_blind=entity,fan.guest=area:guest_room,light.guest_lamp=area:guest_room"
	if strings.Join(got, ",") != want {
		t.Fatalf("covered = %v, want %s", got, want)
	}
	if strings.Join(unmatched, ",") != "entity light.gone,area attic" {
		t.Fatalf("unmatched = %v", unmatched)
	}
	if !idx.HasEntity("light.kitchen") || idx.HasEntity("light.nope") {
		t.Fatal("HasEntity")
	}
}
