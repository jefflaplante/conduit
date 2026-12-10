package types

import (
	"context"
	"testing"

	"conduit/internal/principal"
)

type stubShared struct {
	SharedService
	p principal.Principal
}

type stubHousehold struct{ seen []string }

func (h *stubHousehold) For(p principal.Principal) (SharedService, RelayService) {
	h.seen = append(h.seen, p.ID)
	return stubShared{p: p}, nil
}

// The household services exist only with the turn's sharing switch on,
// for the owner and members, each bound to the caller; never the system.
func TestHouseholdFor(t *testing.T) {
	h := &stubHousehold{}
	s := &ToolServices{Household: h}
	ana, _ := principal.Member("m_ana")
	off := context.Background()
	on := func(p principal.Principal) context.Context {
		return principal.WithSharing(principal.With(off, p), true)
	}
	for _, p := range []principal.Principal{principal.Owner, ana, principal.System} {
		if sh, rl := s.HouseholdFor(principal.With(off, p), p); sh != nil || rl != nil {
			t.Fatalf("%s got household services with sharing off", p)
		}
	}
	if len(h.seen) != 0 {
		t.Fatalf("resolver asked with sharing off: %v", h.seen)
	}
	for _, p := range []principal.Principal{principal.Owner, ana} {
		sh, _ := s.HouseholdFor(on(p), p)
		if got, ok := sh.(stubShared); !ok || got.p != p {
			t.Fatalf("%s got %+v", p, sh)
		}
	}
	if sh, _ := s.HouseholdFor(on(principal.System), principal.System); sh != nil {
		t.Fatal("system got the household space")
	}
	// The owner's switch does not open a member's services.
	if sh, _ := s.HouseholdFor(on(principal.Owner), ana); sh != nil {
		t.Fatal("the owner's switch opened a member's household services")
	}
	var nilSvc *ToolServices
	if sh, _ := nilSvc.HouseholdFor(on(principal.Owner), principal.Owner); sh != nil {
		t.Fatal("nil services")
	}
}

func TestUntrustedSources(t *testing.T) {
	NoteUntrustedSource(context.Background(), "x") // no collector: no-op
	ctx, u := WithUntrustedSources(context.Background())
	if len(u.List()) != 0 {
		t.Fatal("fresh collector not empty")
	}
	NoteUntrustedSource(ctx, UntrustedHousehold)
	NoteUntrustedSource(ctx, UntrustedHousehold)
	if got := u.List(); len(got) != 1 || got[0] != "household" {
		t.Fatalf("sources %v", got)
	}
	var none *UntrustedSources
	if none.List() != nil {
		t.Fatal("nil collector")
	}
}
