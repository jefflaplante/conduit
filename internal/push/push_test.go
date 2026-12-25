package push

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"conduit/internal/database"
	"conduit/internal/push/apns"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	// The gateway's database waits for a lock too (database.dsnFor).
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "g.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	return NewStore(db)
}

func dev(principal, install, token string) Device {
	return Device{Principal: principal, DeviceID: install, Platform: "ios", Topic: "com.example.aegis.ios",
		Environment: apns.Sandbox, Token: token}
}

func TestStoreRegisterMovesTokenAndCaps(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	id1, err := s.Register(ctx, dev("owner", "i1", "aa"), 8)
	if err != nil {
		t.Fatal(err)
	}
	// Same install again: same row, token updated.
	id2, _ := s.Register(ctx, dev("owner", "i1", "bb"), 8)
	if id1 != id2 {
		t.Fatalf("upsert made a new row")
	}
	// The token now registers for a member: the owner's row goes.
	if _, err := s.Register(ctx, dev("m_alex", "i1", "bb"), 8); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.ForPrincipal(ctx, "owner"); len(list) != 0 {
		t.Fatalf("token kept under the owner: %+v", list)
	}
	if list, _ := s.ForPrincipal(ctx, "m_alex"); len(list) != 1 || list[0].Token != "bb" {
		t.Fatalf("member rows %+v", list)
	}
	// Cap.
	if _, err := s.Register(ctx, dev("m_alex", "i2", "cc"), 1); err != ErrTooManyDevices {
		t.Fatalf("cap: %v", err)
	}
	// Gone with a timestamp older than the registration keeps the row.
	d, _ := s.ByInstall(ctx, "m_alex", "i1")
	_ = s.DeleteGone(ctx, d.ID, d.UpdatedAt.Add(-time.Hour))
	if _, err := s.Get(ctx, d.ID); err != nil {
		t.Fatal("row deleted although it registered after the token died")
	}
	_ = s.DeleteGone(ctx, d.ID, d.UpdatedAt.Add(time.Hour))
	if _, err := s.Get(ctx, d.ID); err != ErrNotFound {
		t.Fatalf("dead row kept: %v", err)
	}
}

type fakeSender struct {
	env  apns.Environment
	mu   sync.Mutex
	reqs []apns.Request
	resp func(apns.Request) apns.Response
}

func (f *fakeSender) Send(_ context.Context, r apns.Request) (apns.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r)
	if f.resp != nil {
		return f.resp(r), nil
	}
	return apns.Response{Status: 200}, nil
}
func (f *fakeSender) Environment() apns.Environment { return f.env }
func (f *fakeSender) KeyID() string                 { return "KEY1234567" }
func (f *fakeSender) HoldToken()                    {}
func (f *fakeSender) Close()                        {}
func (f *fakeSender) count() int                    { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reqs) }
func (f *fakeSender) last() apns.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

type presence map[string]bool

func (p presence) Attentive(pr string) bool { return p[pr] }

func newDispatcher(t *testing.T, p Presence) (*Dispatcher, *fakeSender, *Store) {
	s := openStore(t)
	f := &fakeSender{env: apns.Sandbox}
	d := New(Options{Store: s, Senders: []Sender{f}, Presence: p, CollapseKey: []byte("k"), Escalate: 50 * time.Millisecond})
	d.retryGap = time.Millisecond
	t.Cleanup(d.Close)
	return d, f, s
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestDispatchScopeAndPayload(t *testing.T) {
	d, f, s := newDispatcher(t, presence{})
	ctx := context.Background()
	_, _ = s.Register(ctx, dev("owner", "o1", "aa"), 8)
	_, _ = s.Register(ctx, dev("m_alex", "m1", "bb"), 8)
	secret := "session telegram_123456789 thread title SECRET"
	d.Notify(Notification{Kind: KindQuestion, Principal: "owner", Group: "thread", Ref: secret, Target: Target{ThreadID: "t-1"}})
	waitFor(t, func() bool { return f.count() == 1 })
	time.Sleep(20 * time.Millisecond)
	if f.count() != 1 || f.last().Token != "aa" {
		t.Fatalf("owner event reached %d devices, last %q", f.count(), f.last().Token)
	}
	r := f.last()
	if strings.Contains(string(r.Payload), "SECRET") || strings.Contains(r.CollapseID, "telegram") || strings.Contains(string(r.Payload), "t-1") {
		t.Fatalf("payload leaks: %s %s", r.Payload, r.CollapseID)
	}
	var p payload
	if err := json.Unmarshal(r.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.APS.Alert.LocKey != "PUSH_QUESTION_BODY" || p.APS.Category != "REPLY" || p.C.K != KindQuestion || len(p.C.N) != 16 {
		t.Fatalf("payload %+v", p)
	}
	if tg, ok := d.Resolve("owner", p.C.N); !ok || tg.ThreadID != "t-1" || tg.Kind != KindQuestion {
		t.Fatalf("resolve %+v %v", tg, ok)
	}
	if _, ok := d.Resolve("m_alex", p.C.N); ok {
		t.Fatal("another principal resolved the owner's notification")
	}
}

func TestDispatchSuppression(t *testing.T) {
	pr := presence{"owner": true}
	d, f, s := newDispatcher(t, pr)
	ctx := context.Background()
	_, _ = s.Register(ctx, dev("owner", "o1", "aa"), 8)
	d.Notify(Notification{Kind: KindReply, Principal: "owner", Group: "thread", Ref: "s"})
	time.Sleep(30 * time.Millisecond)
	if f.count() != 0 {
		t.Fatal("reply pushed while the owner is looking")
	}
	// An approval waits for the escalation, then goes if still pending.
	pending := true
	var mu sync.Mutex
	d.Notify(Notification{Kind: KindApproval, Principal: "owner", Group: "approval", Ref: "K7Q2",
		Expires: time.Now().Add(time.Minute), Pending: func() bool { mu.Lock(); defer mu.Unlock(); return pending }})
	time.Sleep(20 * time.Millisecond)
	if f.count() != 0 {
		t.Fatal("approval pushed before the escalation")
	}
	waitFor(t, func() bool { return f.count() == 1 })
	if f.last().Priority != 10 {
		t.Fatal("approval not priority 10")
	}
	// Answered before the escalation: nothing.
	d.Notify(Notification{Kind: KindApproval, Principal: "owner", Group: "approval", Ref: "ZZZZ",
		Pending: func() bool { return false }})
	time.Sleep(100 * time.Millisecond)
	if f.count() != 1 {
		t.Fatal("answered approval pushed")
	}
	// The pushed one ends: a replacement under the same collapse id.
	cid := f.last().CollapseID
	d.ApprovalDone("owner", "K7Q2")
	waitFor(t, func() bool { return f.count() == 2 })
	if f.last().CollapseID != cid || !f.last().ExpireNow || f.last().Priority != 5 {
		t.Fatalf("replacement %+v", f.last())
	}
	d.ApprovalDone("owner", "ZZZZ")
	time.Sleep(20 * time.Millisecond)
	if f.count() != 2 {
		t.Fatal("replacement for an approval never pushed")
	}
}

func TestDispatchKindSwitchesAndDeadTokens(t *testing.T) {
	d, f, s := newDispatcher(t, presence{})
	ctx := context.Background()
	quiet := dev("owner", "o2", "bb")
	quiet.Kinds = map[string]bool{"reply": false}
	_, _ = s.Register(ctx, dev("owner", "o1", "aa"), 8)
	_, _ = s.Register(ctx, quiet, 8)
	d.Notify(Notification{Kind: KindReply, Principal: "owner", Group: "thread", Ref: "s"})
	waitFor(t, func() bool { return f.count() == 1 })
	time.Sleep(20 * time.Millisecond)
	if f.count() != 1 || f.last().Token != "aa" {
		t.Fatal("device switch ignored")
	}
	f.resp = func(r apns.Request) apns.Response {
		if r.Token == "aa" {
			return apns.Response{Status: 400, Reason: "BadDeviceToken"}
		}
		return apns.Response{Status: 200}
	}
	d.Notify(Notification{Kind: KindNotify, Principal: "owner", Group: "notify", Ref: "1"})
	waitFor(t, func() bool { return f.count() == 3 })
	time.Sleep(20 * time.Millisecond)
	if list, _ := s.ForPrincipal(ctx, "owner"); len(list) != 1 || list[0].Token != "bb" {
		t.Fatalf("bad token kept: %+v", list)
	}
}

func TestDispatchRateLimitAndRetry(t *testing.T) {
	d, f, s := newDispatcher(t, presence{})
	ctx := context.Background()
	_, _ = s.Register(ctx, dev("owner", "o1", "aa"), 8)
	for i := 0; i < 8; i++ {
		d.Notify(Notification{Kind: KindNotify, Principal: "owner", Group: "notify", Ref: string(rune('a' + i))})
	}
	time.Sleep(100 * time.Millisecond)
	if f.count() != 5 {
		t.Fatalf("burst of 8 sent %d, want 5", f.count())
	}
	calls := 0
	f.resp = func(apns.Request) apns.Response {
		calls++
		if calls == 1 {
			return apns.Response{Status: 503, Reason: "ServiceUnavailable"}
		}
		return apns.Response{Status: 200}
	}
	before := f.count()
	d.Notify(Notification{Kind: KindApproval, Principal: "owner", Group: "approval", Ref: "R", Expires: time.Now().Add(time.Minute)})
	waitFor(t, func() bool { return f.count() == before+2 })
}

func TestPayloadInvariant(t *testing.T) {
	// Every payload is made of constants, the kind, the level and ids: the
	// set of shapes is closed.
	for _, k := range append(SwitchKinds, KindApprovalDone, KindTest) {
		for _, lvl := range []string{LevelPassive, LevelActive, LevelTimeSensitive} {
			b := BuildPayload(k, lvl, "0123456789abcdef0123456789abcdef", "0123456789abcdef")
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if len(b) > 400 {
				t.Fatalf("%s payload %d bytes", k, len(b))
			}
		}
	}
}
