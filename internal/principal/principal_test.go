package principal

import (
	"context"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		in   string
		want Principal
		ok   bool
	}{
		{"owner", Owner, true},
		{" owner ", Owner, true},
		{"system", System, true},
		{"m_ana", Principal{ID: "m_ana", Kind: KindMember}, true},
		{"m_a-b_9", Principal{ID: "m_a-b_9", Kind: KindMember}, true},
		{"m_" + strings.Repeat("a", 32), Principal{ID: "m_" + strings.Repeat("a", 32), Kind: KindMember}, true},
		{"m_" + strings.Repeat("a", 33), Principal{}, false},
		{"", Principal{}, false},
		{"Owner", Principal{}, false},
		{"OWNER", Principal{}, false},
		{"m_", Principal{}, false},
		{"m_Ana", Principal{}, false},
		{"m__ana", Principal{}, false},
		{"m_-ana", Principal{}, false},
		{"ana", Principal{}, false},
		{"m_ana/../owner", Principal{}, false},
		{"m_ana\n", Principal{ID: "m_ana", Kind: KindMember}, true}, // trimmed
		{"m_an a", Principal{}, false},
	}
	for _, c := range cases {
		got, err := Parse(c.in)
		if c.ok != (err == nil) {
			t.Errorf("Parse(%q) err = %v, want ok=%v", c.in, err, c.ok)
			continue
		}
		if got != c.want {
			t.Errorf("Parse(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestValidAndIsOwner(t *testing.T) {
	member, err := Member("m_ana")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name           string
		p              Principal
		valid, owner   bool
		member, isZero bool
	}{
		{"owner", Owner, true, true, false, false},
		{"system", System, true, false, false, false},
		{"member", member, true, false, true, false},
		{"zero", Principal{}, false, false, false, true},
		{"owner kind, member id", Principal{ID: "m_ana", Kind: KindOwner}, false, false, false, false},
		{"member kind, owner id", Principal{ID: "owner", Kind: KindMember}, false, false, false, false},
		{"system kind, owner id", Principal{ID: "owner", Kind: KindSystem}, false, false, false, false},
		{"unknown kind", Principal{ID: "owner", Kind: "admin"}, false, false, false, false},
		{"owner id, no kind", Principal{ID: "owner"}, false, false, false, false},
	}
	for _, c := range cases {
		if got := c.p.Valid(); got != c.valid {
			t.Errorf("%s: Valid = %v, want %v", c.name, got, c.valid)
		}
		if got := c.p.IsOwner(); got != c.owner {
			t.Errorf("%s: IsOwner = %v, want %v", c.name, got, c.owner)
		}
		if got := c.p.IsMember(); got != c.member {
			t.Errorf("%s: IsMember = %v, want %v", c.name, got, c.member)
		}
		if got := c.p.IsZero(); got != c.isZero {
			t.Errorf("%s: IsZero = %v, want %v", c.name, got, c.isZero)
		}
	}
}

func TestFromMissingIsSystemNotOwner(t *testing.T) {
	for name, ctx := range map[string]context.Context{"background": context.Background(), "nil": nil} {
		p, ok := From(ctx)
		if ok || p != System {
			t.Errorf("%s: From = %+v, %v; want System, false", name, p, ok)
		}
		if IsOwner(ctx) {
			t.Errorf("%s: IsOwner(ctx without principal) = true", name)
		}
	}
}

func TestWithRoundTrip(t *testing.T) {
	member, _ := Member("m_ana")
	for _, p := range []Principal{Owner, System, member} {
		got, ok := From(With(context.Background(), p))
		if !ok || got != p {
			t.Errorf("From(With(%v)) = %+v, %v", p, got, ok)
		}
	}
	if !IsOwner(With(context.Background(), Owner)) {
		t.Error("IsOwner(With(Owner)) = false")
	}
	if IsOwner(With(context.Background(), member)) {
		t.Error("a member context is owner")
	}
}

func TestWithInvalidFailsClosed(t *testing.T) {
	for _, p := range []Principal{{}, {ID: "owner"}, {ID: "m_ana", Kind: KindOwner}, {ID: "x", Kind: KindMember}} {
		ctx := With(context.Background(), p)
		got, ok := From(ctx)
		if !ok || got != System {
			t.Errorf("With(%+v) then From = %+v, %v; want System, true", p, got, ok)
		}
		if IsOwner(ctx) {
			t.Errorf("With(%+v) produced an owner context", p)
		}
	}
	// An invalid value smuggled under the key some other way is still
	// not owner.
	ctx := context.WithValue(context.Background(), ctxKey{}, Principal{ID: "m_x", Kind: KindOwner})
	if got, ok := From(ctx); ok || got != System {
		t.Errorf("From(invalid stored) = %+v, %v; want System, false", got, ok)
	}
}

func TestInnerWithOverrides(t *testing.T) {
	member, _ := Member("m_ana")
	ctx := With(With(context.Background(), Owner), member)
	if IsOwner(ctx) {
		t.Error("an inner member principal did not override the outer owner")
	}
}

func TestString(t *testing.T) {
	if Owner.String() != "owner" || System.String() != "system" {
		t.Errorf("String: %q %q", Owner.String(), System.String())
	}
}
