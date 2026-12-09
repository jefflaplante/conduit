package entities

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Review F1: arm never clears the wrong-code count, and a code is used only
// with a token from a needs "code" step.

func disarmWith(t *testing.T, f *cmdFixture, conn, code string) Result {
	t.Helper()
	r := f.tap(conn, alarmID, ActionDisarm, nil, "", "")
	if r.Needs != NeedsCode {
		return r
	}
	return f.tap(conn, alarmID, ActionDisarm, nil, r.ConfirmToken, code)
}

// 4 wrong disarm codes, an arm with a code that succeeds, one more wrong
// disarm: locked out at the limit.
func TestArmNeverResetsTheWrongCodeCount(t *testing.T) {
	f := newArmFixture(t, true)
	for i := 0; i < codeFailLimit-1; i++ {
		if r := disarmWith(t, f, "c1", "0000"); r.Code != CodeDenied {
			t.Fatalf("wrong disarm %d: %+v", i, r)
		}
		f.clock.Add(time.Second)
	}
	r := confirmArm(t, f, away)
	if r.Needs != NeedsCode {
		t.Fatalf("arm: %+v", r)
	}
	if r = f.tap("c1", alarmID, ActionArm, away, r.ConfirmToken, "4321"); !r.OK {
		t.Fatalf("arm with the code: %+v", r)
	}
	// A confirmed arm on a panel that accepts any code, sent with a junk code.
	armPanel(f, false)
	if r := confirmArmWithCode(t, f, "junk"); !r.OK {
		t.Fatalf("plain arm: %+v", r)
	}
	armPanel(f, true)
	f.clock.Add(time.Second)
	if r := disarmWith(t, f, "c1", "0000"); r.Code != CodeDenied {
		t.Fatalf("fifth wrong disarm: %+v", r)
	}
	if r := disarmWith(t, f, "c1", "4321"); r.Code != CodeRateLimited {
		t.Fatalf("after the limit: %+v", r)
	}
	// Alternating forever does not help either.
	f.clock.Add(codeLockout)
	for round := 0; round < 3; round++ {
		for i := 0; i < codeFailLimit-1; i++ {
			disarmWith(t, f, "c1", "0000")
			f.clock.Add(time.Second)
		}
		armPanel(f, false)
		confirmArmWithCode(t, f, "junk")
		armPanel(f, true)
		if r := disarmWith(t, f, "c1", "0000"); r.Code != CodeDenied {
			t.Fatalf("round %d: %+v", round, r)
		}
		if r := disarmWith(t, f, "c1", "0000"); r.Code != CodeRateLimited {
			t.Fatalf("round %d: not locked out: %+v", round, r)
		}
		f.clock.Add(codeLockout)
	}
}

// confirmArmWithCode runs the confirm step and re-sends the confirm-step
// token together with a code.
func confirmArmWithCode(t *testing.T, f *cmdFixture, code string) Result {
	t.Helper()
	r := f.tap("c1", alarmID, ActionArm, away, "", "")
	if r.Needs != NeedsConfirm {
		t.Fatalf("first arm: %+v", r)
	}
	return f.tap("c1", alarmID, ActionArm, away, r.ConfirmToken, code)
}

// A code sent with a confirm-step token never reaches the source.
func TestArmCodeWithConfirmTokenIsIgnored(t *testing.T) {
	f := newArmFixture(t, false)
	if r := confirmArmWithCode(t, f, "4321"); !r.OK || f.src.lastCode() != "" {
		t.Fatalf("%+v, source saw %q", r, f.src.lastCode())
	}
	// On a panel that needs a code it is asked for, not taken from there.
	armPanel(f, true)
	if r := confirmArmWithCode(t, f, "4321"); r.Needs != NeedsCode || f.src.lastCode() != "" {
		t.Fatalf("%+v, source saw %q", r, f.src.lastCode())
	}
}

// Tokens are not interchangeable between steps or actions.
func TestStepTokensAreNotInterchangeable(t *testing.T) {
	f := newArmFixture(t, true)
	codeTok := confirmArm(t, f, away).ConfirmToken
	n := len(f.src.calls())
	// The arm's code token is no disarm token.
	if r := f.tap("c1", alarmID, ActionDisarm, nil, codeTok, "4321"); r.Needs != NeedsCode || len(f.src.calls()) != n {
		t.Errorf("arm code token used for disarm: %+v", r)
	}
	// A code-step token without a code is not a confirmation.
	codeTok = confirmArm(t, f, away).ConfirmToken
	n = len(f.src.calls())
	if r := f.tap("c1", alarmID, ActionArm, away, codeTok, ""); r.Needs != NeedsCode || len(f.src.calls()) != n {
		t.Errorf("code token redeemed as a confirmation: %+v", r)
	}
	// The token store keeps the kind.
	var s tokenStore
	now := time.Now()
	tok, _ := s.issue("c", "b", NeedsCode, now)
	if kind, ok := s.consume(tok, "b", now); !ok || kind != NeedsCode {
		t.Errorf("kind %q ok %v", kind, ok)
	}
}

// A code token obtained before a lockout cannot be used during it.
func TestCodeTokenDuringLockout(t *testing.T) {
	f := newArmFixture(t, true)
	codeTok := confirmArm(t, f, away).ConfirmToken
	for i := 0; i < codeFailLimit; i++ {
		disarmWith(t, f, "c2", "0000")
	}
	n := len(f.src.calls())
	if r := f.tap("c1", alarmID, ActionArm, away, codeTok, "4321"); r.Code != CodeRateLimited || len(f.src.calls()) != n {
		t.Errorf("%+v", r)
	}
}

// blockingPanel rejects every code after waiting for release.
type blockingPanel struct {
	release  chan struct{}
	inFlight atomic.Int32
	maxSeen  atomic.Int32
	wrong    atomic.Int32
}

func (b *blockingPanel) Name() string { return "panel" }

func (b *blockingPanel) Execute(ctx context.Context, _ Entity, c Command) error {
	n := b.inFlight.Add(1)
	defer b.inFlight.Add(-1)
	for {
		m := b.maxSeen.Load()
		if n <= m || b.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	<-b.release
	time.Sleep(100 * time.Microsecond) // keep executions long enough to overlap
	if _, ok := CodeFromContext(ctx); ok {
		b.wrong.Add(1)
		return ErrWrongCode
	}
	return nil
}

// Review F2: concurrent coded attempts from many connections: at most one
// runs at a time, and never more than the limit reach the panel inside
// the window.
func TestCodedAttemptsUnderConcurrency(t *testing.T) {
	pol, err := NewPolicy(ControlConfig{Allow: []string{alarmID}, Rate: RateConfig{PerEntityBurst: 1000, PerEntityPerMinute: 60000, GlobalBurst: 1000, GlobalPerMinute: 60000}})
	must(t, err)
	clock := newClock()
	reg := newReg(t, RegistryOptions{Policy: pol, Now: clock.Now})
	panel := &blockingPanel{release: make(chan struct{})}
	close(panel.release) // answer at once; the race is between attempts
	must(t, reg.Register(panel, 0))
	must(t, reg.Apply("panel", []Entity{{ID: alarmID, Name: "House alarm", State: "armed_away", Available: true,
		Controllable: true, Capabilities: []string{CapArm}, Identity: "p:1"}}, nil))
	cmd := NewCommander(reg, CommanderOptions{Now: clock.Now})
	const workers, rounds = 16, 20
	var wg sync.WaitGroup
	var limited atomic.Int32
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			conn := fmt.Sprintf("c%d", w)
			req := Request{Origin: OriginTap, Conn: conn, Shown: shownAll, Command: Command{Entity: alarmID, Action: ActionDisarm}}
			for i := 0; i < rounds; i++ {
				r := cmd.Do(context.Background(), req)
				if r.Needs != NeedsCode {
					limited.Add(1)
					continue
				}
				req2 := req
				req2.ConfirmToken, req2.Code = NewSecret(r.ConfirmToken), NewSecret("0000")
				if res := cmd.Do(context.Background(), req2); res.Code == CodeRateLimited {
					limited.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()
	if got := panel.wrong.Load(); got > codeFailLimit {
		t.Errorf("%d wrong codes reached the panel inside the window, limit %d", got, codeFailLimit)
	}
	if panel.maxSeen.Load() > 1 {
		t.Errorf("%d coded executions ran at once", panel.maxSeen.Load())
	}
	if limited.Load() == 0 {
		t.Error("nothing was refused")
	}
}

// While a slow coded execution runs, a second one is refused at once and
// spends no token.
func TestOneCodedExecutionInFlight(t *testing.T) {
	pol, err := NewPolicy(ControlConfig{Allow: []string{alarmID}})
	must(t, err)
	clock := newClock()
	reg := newReg(t, RegistryOptions{Policy: pol, Now: clock.Now})
	panel := &blockingPanel{release: make(chan struct{})}
	must(t, reg.Register(panel, 0))
	must(t, reg.Apply("panel", []Entity{{ID: alarmID, Name: "House alarm", State: "armed_away", Available: true,
		Controllable: true, Capabilities: []string{CapArm}, Identity: "p:1"}}, nil))
	cmd := NewCommander(reg, CommanderOptions{Now: clock.Now})
	tap := func(conn, tok, code string) Result {
		return cmd.Do(context.Background(), Request{Origin: OriginTap, Conn: conn, Shown: shownAll,
			ConfirmToken: NewSecret(tok), Code: NewSecret(code), Command: Command{Entity: alarmID, Action: ActionDisarm}})
	}
	t1, t2 := tap("a", "", "").ConfirmToken, tap("b", "", "").ConfirmToken
	done := make(chan Result)
	go func() { done <- tap("a", t1, "1111") }()
	for panel.inFlight.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if r := tap("b", t2, "2222"); r.Code != CodeRateLimited {
		t.Fatalf("second coded attempt: %+v", r)
	}
	if cmd.Confirmations("b") != 1 {
		t.Error("the refused attempt spent its token")
	}
	close(panel.release)
	if r := <-done; r.Code != CodeDenied {
		t.Fatalf("first: %+v", r)
	}
	if r := tap("b", t2, "2222"); r.Code != CodeDenied {
		t.Errorf("token kept for a retry: %+v", r)
	}
}

// A coded execution that fails for another reason (unavailable, timeout)
// gives its reserved attempt back.
func TestCodeAttemptRefundedOnOtherFailures(t *testing.T) {
	f := newArmFixture(t, true)
	f.src.mu.Lock()
	f.src.exec = func(string, Command) error { return &Error{Code: CodeUnavailable, Msg: "panel offline"} }
	f.src.mu.Unlock()
	for i := 0; i < 2*codeFailLimit; i++ {
		if r := disarmWith(t, f, "c1", "0000"); r.Code != CodeUnavailable {
			t.Fatalf("%d: %+v", i, r)
		}
		f.clock.Add(time.Second)
	}
	armPanel(f, true)
	if r := disarmWith(t, f, "c1", "4321"); !r.OK {
		t.Fatalf("locked out by failures that were not wrong codes: %+v", r)
	}
}

// A command whose context expired, or whose source says no answer in
// time, is unavailable for the client and timeout_unknown in the audit.
func TestNoAnswerInTime(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	f.src.setErr(fmt.Errorf("light: %w", ErrTimeout))
	r := f.tap("c1", "light.kitchen_ceiling", ActionTurnOn, nil, "", "")
	if r.Code != CodeUnavailable || r.Error != noAnswerText || !r.NoAnswer {
		t.Fatalf("%+v", r)
	}
	if a := f.auditLog(); a[len(a)-1].Result != "timeout_unknown" {
		t.Errorf("audit %+v", a[len(a)-1])
	}
	f.src.setErr(context.DeadlineExceeded)
	if r := f.agent("light.kitchen_ceiling", ActionTurnOn, nil, ""); r.Code != CodeUnavailable || r.Error != noAnswerText {
		t.Errorf("agent: %+v", r)
	}
	if a := f.auditLog(); a[len(a)-1].Result != "timeout_unknown" {
		t.Errorf("audit %+v", a[len(a)-1])
	}
}

// A source that panics during a coded disarm: the panic propagates, the
// entity is not left "already running", and the attempt is not counted.
func TestCodedExecutionPanicReleasesTheEntity(t *testing.T) {
	f := newArmFixture(t, true)
	for i := 0; i < codeFailLimit-1; i++ {
		disarmWith(t, f, "c1", "0000")
		f.clock.Add(time.Second)
	}
	f.src.mu.Lock()
	f.src.exec = func(string, Command) error { panic("panel driver bug") }
	f.src.mu.Unlock()
	r := f.tap("c1", alarmID, ActionDisarm, nil, "", "")
	func() {
		defer func() {
			if p := recover(); p != "panel driver bug" {
				t.Errorf("recovered %v", p)
			}
		}()
		f.tap("c1", alarmID, ActionDisarm, nil, r.ConfirmToken, "0000")
		t.Error("the panic did not propagate")
	}()
	if f.cmd.codes.running(alarmID) {
		t.Fatal("the entity is still marked running")
	}
	// Not stuck, and the count is unchanged: one more wrong code (the 5th)
	// locks out, the panicking one did not count.
	armPanel(f, true)
	f.clock.Add(time.Second)
	if r := disarmWith(t, f, "c1", "0000"); r.Code != CodeDenied {
		t.Fatalf("after the panic: %+v", r)
	}
	if r := disarmWith(t, f, "c1", "4321"); r.Code != CodeRateLimited {
		t.Fatalf("count changed by the panic: %+v", r)
	}
}

// A coded disarm refused by the per-entity command rate limit releases
// the entity.
func TestCodedDisarmRateLimitedReleasesTheEntity(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{alarmID}, Rate: RateConfig{PerEntityBurst: 1, PerEntityPerMinute: 1}})
	armPanel(f, true)
	if r := disarmWith(t, f, "c1", "4321"); !r.OK {
		t.Fatalf("first disarm: %+v", r)
	}
	r := disarmWith(t, f, "c1", "4321")
	if r.Code != CodeRateLimited || !strings.Contains(r.Internal.Error(), "command rate limit") {
		t.Fatalf("second disarm: %+v", r)
	}
	if f.cmd.codes.running(alarmID) {
		t.Fatal("stuck running after the rate-limit refusal")
	}
	f.clock.Add(2 * time.Minute)
	if r := disarmWith(t, f, "c1", "4321"); !r.OK {
		t.Fatalf("later disarm: %+v", r)
	}
}

// A confirm-kind token for the disarm binding is no code token: disarm
// asks for the code and nothing runs.
func TestDisarmRefusesConfirmKindToken(t *testing.T) {
	f := newArmFixture(t, true)
	e, _ := f.reg.Get(alarmID)
	binding, err := bindingOf("c1", e.Identity, Command{Entity: alarmID, Action: ActionDisarm})
	must(t, err)
	tok, err := f.cmd.tokens.issue("c1", binding, NeedsConfirm, f.clock.Now())
	must(t, err)
	n := len(f.src.calls())
	r := f.tap("c1", alarmID, ActionDisarm, nil, tok, "4321")
	if r.OK || r.Needs != NeedsCode || r.ConfirmToken == tok || len(f.src.calls()) != n {
		t.Fatalf("%+v (%d calls)", r, len(f.src.calls())-n)
	}
}
