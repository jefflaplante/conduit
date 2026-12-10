package approval

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"conduit/internal/principal"
)

// auditManager returns a manager and a reader of its audit log.
func auditManager(t *testing.T) (*Manager, func() string) {
	t.Helper()
	var buf strings.Builder
	var mu sync.Mutex
	w := writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) })
	m := newTestManager(t, Config{Logger: slog.New(slog.NewTextHandler(w, nil))})
	return m, func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
}

func TestTicketAndAuditCarryPrincipal(t *testing.T) {
	m, out := auditManager(t)
	ch := &fakeChannel{}
	ctx := principal.With(interactiveCtx(ch), principal.Owner)
	tk, err := m.Request(ctx, testAction("a@x"), newCounter().exec("A"))
	if err != nil {
		t.Fatal(err)
	}
	if tk.Principal != "owner" {
		t.Fatalf("ticket principal = %q, want owner", tk.Principal)
	}
	// The reply comes from the owner (phase 1: a reply answers only a
	// ticket of the same principal).
	m.HandleReply(principal.With(context.Background(), principal.Owner), inbound(ch, "NO "+tk.Code))
	for _, ev := range []string{"approval.requested", "approval.denied"} {
		line := lineWith(out(), ev)
		if !strings.Contains(line, "principal=owner") {
			t.Errorf("%s line has no principal=owner: %q", ev, line)
		}
	}
}

func TestAuditPrincipalMissingIsSystem(t *testing.T) {
	m, out := auditManager(t)
	ch := &fakeChannel{}
	tk, err := m.Request(interactiveCtx(ch), testAction("a@x"), newCounter().exec("A"))
	if err != nil {
		t.Fatal(err)
	}
	if tk.Principal != "system" {
		t.Fatalf("ticket principal without one on ctx = %q, want system", tk.Principal)
	}
	if line := lineWith(out(), "approval.requested"); !strings.Contains(line, "principal=system") {
		t.Errorf("requested line: %q", line)
	}
}

func TestRefusedAuditCarriesPrincipal(t *testing.T) {
	m, out := auditManager(t)
	member, _ := principal.Member("m_rex")
	ctx := principal.With(WithNonInteractive(context.Background(), "cron"), member)
	if _, err := m.Request(ctx, testAction("a@x"), newCounter().exec("A")); err == nil {
		t.Fatal("non-interactive request was not refused")
	}
	if line := lineWith(out(), "approval.refused_noninteractive"); !strings.Contains(line, "principal=m_rex") {
		t.Errorf("refused line: %q", line)
	}
}

func lineWith(s, sub string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			return l
		}
	}
	return ""
}

// Multi-user phase 1: a reply approves only a ticket requested by the same
// principal, even from the same session, user and channel.
func TestReplyMustComeFromTheTicketsPrincipal(t *testing.T) {
	member, _ := principal.Member("m_rex")
	other, _ := principal.Member("m_ana")
	for _, tc := range []struct {
		name      string
		requester principal.Principal
		replier   principal.Principal
		viaField  bool
	}{
		{"member approves owner action", principal.Owner, member, false},
		{"owner approves member action", member, principal.Owner, false},
		{"system approves owner action", principal.Owner, principal.System, true},
		{"member via Inbound field", principal.Owner, member, true},
		// Phase 4: one member's Home act (or any action) is never approved
		// by another member.
		{"member approves another member's action", member, other, false},
		{"member approves another member's action via Inbound", member, other, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t, Config{})
			ch := &fakeChannel{}
			c := newCounter()
			tk, err := m.Request(principal.With(interactiveCtx(ch), tc.requester), testAction("a@x"), c.exec("A"))
			if err != nil {
				t.Fatal(err)
			}
			in := inbound(ch, "YES "+tk.Code)
			ctx := context.Background()
			if tc.viaField {
				in.Principal = tc.replier
			} else {
				ctx = principal.With(ctx, tc.replier)
			}
			if !m.HandleReply(ctx, in) {
				t.Fatal("reply was not consumed")
			}
			m.Close()
			if len(c.get()) != 0 {
				t.Fatalf("%s: the action ran", tc.name)
			}
		})
	}
	// The same principal still approves.
	m := newTestManager(t, Config{})
	ch := &fakeChannel{}
	c := newCounter()
	tk, err := m.Request(principal.With(interactiveCtx(ch), member), testAction("a@x"), c.exec("A"))
	if err != nil {
		t.Fatal(err)
	}
	in := inbound(ch, "YES "+tk.Code)
	in.Principal = member
	m.HandleReply(context.Background(), in)
	m.Close()
	if len(c.get()) != 1 {
		t.Fatalf("the member's own approval did not run (%d)", len(c.get()))
	}
}
