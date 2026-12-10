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
	on := principal.WithSharing(off, true)
	for _, p := range []principal.Principal{principal.Owner, ana, principal.System} {
		if sh, rl := s.HouseholdFor(off, p); sh != nil || rl != nil {
			t.Fatalf("%s got household services with sharing off", p)
		}
	}
	if len(h.seen) != 0 {
		t.Fatalf("resolver asked with sharing off: %v", h.seen)
	}
	for _, p := range []principal.Principal{principal.Owner, ana} {
		sh, _ := s.HouseholdFor(on, p)
		if got, ok := sh.(stubShared); !ok || got.p != p {
			t.Fatalf("%s got %+v", p, sh)
		}
	}
	if sh, _ := s.HouseholdFor(on, principal.System); sh != nil {
		t.Fatal("system got the household space")
	}
	var nilSvc *ToolServices
	if sh, _ := nilSvc.HouseholdFor(on, principal.Owner); sh != nil {
		t.Fatal("nil services")
	}
}
