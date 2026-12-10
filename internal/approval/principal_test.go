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
	m.HandleReply(context.Background(), inbound(ch, "NO "+tk.Code))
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
