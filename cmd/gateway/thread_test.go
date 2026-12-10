package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/sessions"
	"conduit/internal/threads"
)

func threadCLIDB(t *testing.T) (*sessions.Store, *threads.Store) {
	t.Helper()
	ss, err := sessions.NewStore(t.TempDir() + "/gateway.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	return ss, threads.NewStore(ss.DB())
}

func cliThread(t *testing.T, ss *sessions.Store, st *threads.Store, p, id, title string, archive bool) string {
	t.Helper()
	s, err := ss.GetOrCreateSession("u_"+id, "tui_u_"+id+"_1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.Create(context.Background(), p, id, title, false, s.Key); err != nil {
		t.Fatal(err)
	}
	if archive {
		if _, _, _, err := st.Archive(context.Background(), p, id, threads.ArchivedByUser); err != nil {
			t.Fatal(err)
		}
	}
	return s.Key
}

// The owner's list shows only the owner's titles; members are counted, and
// a member's titles need --titles.
func TestThreadList_MemberTitlesArePrivate(t *testing.T) {
	ss, st := threadCLIDB(t)
	cliThread(t, ss, st, "owner", "t-own", "Owner plan", false)
	cliThread(t, ss, st, "m_ana", "t-ana", "CANARY-MEMBER-TITLE", false)
	policy := threads.RetentionPolicy{DefaultDays: 90}
	var out bytes.Buffer
	if err := threadList(context.Background(), &out, ss.DB(), policy, "owner", false, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "CANARY-MEMBER-TITLE") || !strings.Contains(out.String(), "Owner plan") ||
		!strings.Contains(out.String(), "m_ana: 1 thread(s)") {
		t.Fatalf("owner list:\n%s", out.String())
	}
	if err := threadList(context.Background(), &out, ss.DB(), policy, "m_ana", false, false, time.Now()); err == nil {
		t.Fatal("a member's titles printed without --titles")
	}
	out.Reset()
	if err := threadList(context.Background(), &out, ss.DB(), policy, "m_ana", true, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "CANARY-MEMBER-TITLE") || !strings.Contains(out.String(), "private data") {
		t.Fatalf("member list:\n%s", out.String())
	}
}

func TestThreadDelete_RefusalsAndAuditOrder(t *testing.T) {
	ss, st := threadCLIDB(t)
	ctx := context.Background()
	cliThread(t, ss, st, "owner", "t-open", "Open", false)
	key := cliThread(t, ss, st, "owner", "t-old", "Old", true)
	if _, err := ss.AddMessage(key, "user", "hello", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := threadDelete(ctx, ss.DB(), nil, "owner", "t-open", time.Now(), nil); err == nil {
		t.Fatal("an open thread was deleted")
	}
	// Active a minute ago: refused.
	if _, err := threadDelete(ctx, ss.DB(), nil, "owner", "t-old", time.Now(), nil); err == nil || !strings.Contains(err.Error(), "active") {
		t.Fatalf("recent thread: %v", err)
	}
	var audited []string
	res, err := threadDelete(ctx, ss.DB(), nil, "owner", "t-old", time.Now().Add(time.Hour), func(d threadDeletion) {
		// The rows are gone when the audit line is written, the search
		// purge comes after it.
		if _, gErr := ss.GetSession(d.SessionKey); gErr == nil {
			t.Error("audit before the database deletion")
		}
		audited = append(audited, d.ID)
	})
	if err != nil || res.ID != "t-old" || len(audited) != 1 {
		t.Fatalf("delete: %+v %v audited=%v", res, err, audited)
	}
	if _, err := threadDelete(ctx, ss.DB(), nil, "owner", threads.MainID, time.Now(), nil); err == nil {
		t.Fatal("main deleted")
	}
}

func TestThreadDelete_RefusedWhileGatewayRuns(t *testing.T) {
	old := gatewayRunning
	gatewayRunning = func() bool { return true }
	t.Cleanup(func() { gatewayRunning = old })
	cmd := threadDeleteCmd()
	cmd.SetArgs([]string{"t-x", "--yes"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "gateway is running") {
		t.Fatalf("delete with a running gateway: %v", err)
	}
}
