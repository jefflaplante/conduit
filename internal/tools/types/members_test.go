package types

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"conduit/internal/principal"
	"conduit/internal/sessions"
)

type stubMemberStores struct{ seen []string }

func (s *stubMemberStores) For(p principal.Principal) MemberView {
	s.seen = append(s.seen, p.ID)
	return MemberView{}
}

// For hands a member a value with none of the owner's services, and the
// owner and the system exactly what they had.
func TestServicesFor(t *testing.T) {
	stores := &stubMemberStores{}
	owner := &ToolServices{SessionStore: &sessions.Store{}, WebClient: &http.Client{}, Members: stores}
	if owner.For(principal.Owner) != owner || owner.For(principal.System) != owner || owner.ForContext(context.Background()) != owner {
		t.Fatal("owner/system view changed")
	}
	ana, _ := principal.Member("m_ana")
	v := owner.For(ana)
	if v == owner || v.SessionStore != nil || v.Members != nil || v.WebClient != owner.WebClient {
		t.Fatalf("member view = %+v", v)
	}
	// Every field but the member ones and the shared HTTP client/surface
	// is nil: a service added to ToolServices later stays nil for members.
	rv := reflect.ValueOf(*v)
	for i := 0; i < rv.NumField(); i++ {
		name := rv.Type().Field(i).Name
		switch name {
		case "WebClient", "Surface", "Brain", "Notes", "MemberMessages", "Shared", "Relay":
			continue
		}
		if !rv.Field(i).IsZero() {
			t.Errorf("member view carries %s", name)
		}
	}
	if len(stores.seen) != 1 || stores.seen[0] != "m_ana" {
		t.Fatalf("resolver asked for %v", stores.seen)
	}
	if (&ToolServices{}).For(ana).Brain != nil {
		t.Fatal("no resolver, yet a brain")
	}
	var nilSvc *ToolServices
	if nilSvc.For(ana) == nil {
		t.Fatal("nil services")
	}
}
