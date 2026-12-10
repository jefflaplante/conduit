package ai

import (
	"context"
	"testing"

	"conduit/internal/principal"
)

// Phase 4: Home is in a member's catalog only with the member's home
// switch, and a tool's home variant replaces its member description only
// then; with home off the member catalog is the phase 3 one. The owner's
// catalog never changes.
func TestMemberCatalog_Home(t *testing.T) {
	all := []Tool{{Name: "Home", Description: "owner home", MemberDescription: "member home"},
		{Name: "Widget", Description: "owner widget", MemberDescription: "member widget", MemberHomeDescription: "member widget with home"},
		{Name: "Bash"}}
	ana, _ := principal.Member("m_ana")
	base := principal.With(context.Background(), ana)

	off := memberCatalog(base, nil, all)
	if len(off) != 1 || off[0].Name != "Widget" || off[0].Description != "member widget" || off[0].MemberHomeDescription != "" {
		t.Fatalf("home off = %+v", off)
	}
	on := memberCatalog(principal.WithHome(base, true), nil, all)
	if len(on) != 2 || on[0].Name != "Home" || on[0].Description != "member home" || on[1].Description != "member widget with home" {
		t.Fatalf("home on = %+v", on)
	}
	// Another member's switch is not this member's.
	bo, _ := principal.Member("m_bo")
	if got := memberCatalog(principal.WithHome(principal.With(context.Background(), bo), true), nil, all); len(got) != 2 {
		t.Fatalf("bo = %+v", got)
	}
	if got := memberCatalog(principal.WithHome(base, true), nil, all); got[0].Name != "Home" {
		t.Fatal("unexpected order")
	}
	owner := memberCatalog(principal.WithHome(principal.With(context.Background(), principal.Owner), true), nil, all)
	if len(owner) != 3 || owner[0].Description != "owner home" || owner[1].Description != "owner widget" {
		t.Fatalf("owner = %+v", owner)
	}
	if all[1].Description != "owner widget" {
		t.Fatal("the shared catalog was modified")
	}
}

// Review Low(5): the owner's catalog takes a tool's household variant
// only once the household has members (the owner's sharing switch);
// without, the tool is exactly as registered, and the shared slice is
// never changed.
func TestOwnerCatalog_HouseholdVariant(t *testing.T) {
	all := []Tool{{Name: "Widget", Description: "base", Parameters: map[string]interface{}{"base": true},
		HouseholdDescription: "base + share", HouseholdParameters: map[string]interface{}{"share": true}}, {Name: "Bash"}}
	owner := principal.With(context.Background(), principal.Owner)
	off := memberCatalog(owner, nil, all)
	if off[0].Description != "base" || off[0].Parameters["base"] != true {
		t.Fatalf("no members: %+v", off[0])
	}
	on := memberCatalog(principal.WithSharing(owner, true), nil, all)
	if on[0].Description != "base + share" || on[0].Parameters["share"] != true || on[0].HouseholdDescription != "" {
		t.Fatalf("with members: %+v", on[0])
	}
	if all[0].Description != "base" {
		t.Fatal("shared catalog modified")
	}
	// The system never gets it; a member never gets it.
	if sys := memberCatalog(principal.WithSharing(context.Background(), true), nil, all); sys[0].Description != "base" {
		t.Fatal("system got the household variant")
	}
	ana, _ := principal.Member("m_ana")
	for _, tl := range memberCatalog(principal.WithSharing(principal.With(context.Background(), ana), true), nil, all) {
		if tl.Description == "base + share" {
			t.Fatal("member got the owner's household variant")
		}
	}
}
