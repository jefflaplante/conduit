package gateway

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/members"
	"conduit/internal/surface"
)

func refreshHarness(t *testing.T, answer func(string) *ai.GenerateResponse) *reminderHarness {
	t.Helper()
	h := newReminderHarness(t, answer)
	h.surface = surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	h.surface.SetMemberHomePersister(memberHomeStore{db: func() *sql.DB { return h.sessions.DB() }})
	h.surface.SetMemberHomeGate(h.memberHomeGate)
	h.surface.SetMemberHomeExtras(h.memberHomeExtras, h.memberRefreshCheck)
	return h
}

func (h *reminderHarness) edit(t *testing.T, id string, change func(m *members.Member)) {
	t.Helper()
	root := h.root
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.Members {
		if f.Members[i].ID == id {
			change(&f.Members[i])
		}
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
}

func (h *reminderHarness) putTile(id, every string) error {
	w := &surface.Widget{ID: id, Root: surface.Node{"type": "text", "value": "x"}}
	if every != "" {
		w.Refresh = &surface.Refresh{Every: every, Instructions: "count CANARY-" + id}
	}
	_, err := h.surface.ApplyMemberHome("m_ana", &surface.Op{Op: surface.OpWidgetPut, Widget: w})
	return err
}

// refreshAt looks at what is due at now and waits for it.
func (h *reminderHarness) refreshAt(now time.Time) {
	h.runDueTileRefreshes(context.Background(), now)
	h.memberReminderLoop.wg.Wait()
}

func TestMemberTileRefresh_Runs(t *testing.T) {
	var asked []string
	h := refreshHarness(t, func(p string) *ai.GenerateResponse {
		asked = append(asked, p)
		return &ai.GenerateResponse{Content: "ok"}
	})
	h.edit(t, "m_ana", func(m *members.Member) { m.Limits.Home = true })
	if err := h.putTile("one", "1h"); err != nil {
		t.Fatal(err)
	}
	asked = nil
	now := time.Now()
	h.refreshAt(now)
	if len(asked) != 0 {
		t.Fatal("ran before it was due")
	}
	h.refreshAt(now.Add(61 * time.Minute))
	if len(asked) != 1 || !strings.Contains(asked[0], "CANARY-one") {
		t.Fatalf("asked %q", asked)
	}
	var left int
	if err := h.sessions.DB().QueryRow(`SELECT COUNT(*) FROM sessions WHERE key LIKE 'cron\_%' ESCAPE '\'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d sessions left (%v)", left, err)
	}

	later := now.Add(48 * time.Hour)
	// Nothing runs for an account that may not have it any more.
	for name, change := range map[string]func(m *members.Member){
		"home off":      func(m *members.Member) { m.Limits.Home = false },
		"reminders off": func(m *members.Member) { m.Limits.MaxReminders = -1 },
		"disabled":      func(m *members.Member) { at := time.Now(); m.DisabledAt = &at },
		"guest":         func(m *members.Member) { m.Kind, m.ExpiresAt = members.KindGuest, &later },
	} {
		var was members.Member
		h.edit(t, "m_ana", func(m *members.Member) { was = *m; change(m) })
		asked = nil
		h.memberReminderLoop.tilesNext = time.Time{}
		h.refreshAt(now.Add(5 * time.Hour))
		h.memberReminderLoop.tilesNext = time.Time{}
		h.refreshAt(now.Add(7 * time.Hour))
		if len(asked) != 0 {
			t.Errorf("%s: ran", name)
		}
		h.edit(t, "m_ana", func(m *members.Member) { *m = was })
	}
}

func TestMemberTileRefresh_Bounds(t *testing.T) {
	h := refreshHarness(t, okAnswer)
	h.edit(t, "m_ana", func(m *members.Member) { m.Limits.Home = true })
	for _, every := range []string{"5m", "30m", "*/30 * * * *", "0,10 8 * * *"} {
		if err := h.putTile("fast", every); err == nil || !strings.Contains(err.Error(), "too often") {
			t.Errorf("%s: %v", every, err)
		}
	}
	for i := range members.MaxTileRefreshes {
		if err := h.putTile(string(rune('a'+i)), "1h"); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.putTile("more", "1d"); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatal(err)
	}
	// The schedule and a size are there after a restart.
	again := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	again.SetMemberHomePersister(memberHomeStore{db: func() *sql.DB { return h.sessions.DB() }})
	if n := len(again.MemberRefreshes("m_ana")); n != members.MaxTileRefreshes {
		t.Fatal(n)
	}
	later := time.Now().Add(48 * time.Hour)
	h.edit(t, "m_ana", func(m *members.Member) { m.Kind, m.ExpiresAt = members.KindGuest, &later })
	if err := h.putTile("a", "2h"); err == nil {
		t.Fatal("a guest set a refresh")
	}
}

// Of several that are due one starts at a time, and none while the member's
// own turn runs.
func TestMemberTileRefresh_GivesWay(t *testing.T) {
	n := 0
	h := refreshHarness(t, func(string) *ai.GenerateResponse { n++; return &ai.GenerateResponse{Content: "ok"} })
	h.edit(t, "m_ana", func(m *members.Member) { m.Limits.Home = true })
	for _, id := range []string{"a", "b"} {
		if err := h.putTile(id, "1h"); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	h.refreshAt(now)
	n = 0
	m, ok := h.refreshMember("m_ana")
	if !ok {
		t.Fatal("no member")
	}
	_, _, release, err := h.members.AdmitTurn(context.Background(), m.ID, func() (members.Member, members.Route, error) {
		return m, members.Route{Model: "testprov/m", Free: true}, nil
	}, members.TurnWait{})
	if err != nil {
		t.Fatal(err)
	}
	h.refreshAt(now.Add(2 * time.Hour))
	if n != 0 {
		t.Fatal("ran beside the member's own turn")
	}
	release()
	h.refreshAt(now.Add(2*time.Hour + time.Minute))
	if n != 1 {
		t.Fatalf("%d ran at once", n)
	}
	h.refreshAt(now.Add(2*time.Hour + 2*time.Minute))
	if n != 2 {
		t.Fatalf("%d ran", n)
	}
}
