package push

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"conduit/internal/focus"
	"conduit/internal/push/apns"
)

func focusState(kind string, now time.Time) focus.State {
	s := focus.State{Phase: focus.Focus, State: kind, Length: 1_500_000, Span: 1_500_000, Completed: 1, Day: "2026-01-06",
		FocusMin: 25, ShortBreakMin: 5, LongBreakMin: 15}
	switch kind {
	case focus.Running:
		s.EndsAt = now.Add(25 * time.Minute).UnixMilli()
	case focus.Paused:
		s.Remaining = 750_000
	case focus.Done:
		s.EndsAt = now.UnixMilli()
	}
	return s
}

// The payloads, byte for byte. Aegis decodes a copy of this file with the
// decoder ActivityKit uses: a change here is a change there
// (Packages/AegisShared/Tests/AegisFocusTests/Fixtures).
func TestActivityPayloadGolden(t *testing.T) {
	at := time.Date(2026, 1, 6, 15, 0, 0, 0, time.UTC)
	breakRun := focusState(focus.Running, at)
	breakRun.Phase, breakRun.Completed, breakRun.Counted = focus.LongBreak, 4, false
	got := map[string]json.RawMessage{
		"start_running":  ActivityPayload("start", focusState(focus.Running, at), "PUSH_FOCUS_START", at),
		"update_paused":  ActivityPayload("update", focusState(focus.Paused, at), "", at),
		"update_break":   ActivityPayload("update", breakRun, "", at),
		"update_time_up": ActivityPayload("update", focusState(focus.Running, at.Add(-25*time.Minute)).AtEnd(), "PUSH_FOCUS_DONE", at),
		"end":            ActivityPayload("end", focusState(focus.Ready, at), "", at),
		"wake":           WakePayload(7),
	}
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	const file = "testdata/focus_activity.json"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, want) {
		t.Fatalf("payloads changed (UPDATE_GOLDEN=1 writes them, and Aegis needs the new file):\n%s", b)
	}
}

func activityToken(device, kind, token string) ActivityToken {
	return ActivityToken{Principal: "owner", DeviceID: device, Kind: kind, AuthTokenID: "tok_1", Topic: "com.example.aegis.ios",
		Environment: apns.Sandbox, Token: token}
}

func saveTokens(t *testing.T, s *Store, tokens ...ActivityToken) {
	t.Helper()
	for _, tok := range tokens {
		if err := s.SaveActivityToken(context.Background(), tok); err != nil {
			t.Fatal(err)
		}
	}
}

func tokens(t *testing.T, s *Store) string {
	t.Helper()
	list, err := s.ActivityTokens(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tok := range list {
		out = append(out, tok.DeviceID+"/"+tok.Kind+"="+tok.Token)
	}
	return strings.Join(out, " ")
}

func TestActivityTokenLifecycle(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	saveTokens(t, s, activityToken("i1", TokenStart, "aa"), activityToken("i1", TokenUpdate, "bb"), activityToken("i2", TokenStart, "cc"))
	saveTokens(t, s, activityToken("i1", TokenUpdate, "dd")) // the next activity's
	if got := tokens(t, s); got != "i1/start=aa i1/update=dd i2/start=cc" {
		t.Fatal(got)
	}
	saveTokens(t, s, activityToken("i1", TokenUpdate, "")) // put away
	if got := tokens(t, s); got != "i1/start=aa i2/start=cc" {
		t.Fatal(got)
	}
	// A dead token goes; one that took its place meanwhile stays.
	if err := s.dropActivityToken(ctx, activityToken("i2", TokenStart, "old")); err != nil || !strings.Contains(tokens(t, s), "i2/start=cc") {
		t.Fatal(err, tokens(t, s))
	}
	// Notifications off keeps the timer's tokens; forgetting the install,
	// or its gateway token, does not.
	_, _ = s.Register(ctx, dev("owner", "i1", "ee"), 8)
	if ok, err := s.Mute(ctx, "owner", "i1"); !ok || err != nil || !strings.Contains(tokens(t, s), "i1/start") {
		t.Fatal(ok, err, tokens(t, s))
	}
	id, _ := s.Register(ctx, dev("owner", "i1", "ee"), 8)
	if _, err := s.Delete(ctx, id); err != nil || tokens(t, s) != "i2/start=cc" {
		t.Fatal(err, tokens(t, s))
	}
	if _, err := s.DeleteForAuthToken(ctx, "tok_1"); err != nil || tokens(t, s) != "" {
		t.Fatal(err, tokens(t, s))
	}
}

// changed sends one change made on the Mac and returns what went out.
func changed(d *Dispatcher, f *fakeSender, c FocusChange) []apns.Request {
	f.mu.Lock()
	n := len(f.reqs)
	f.mu.Unlock()
	if c.By == "" {
		c.By = "mac-1"
	}
	c.Principal = "owner"
	d.FocusChanged(c)
	d.wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apns.Request(nil), f.reqs[n:]...)
}

func event(r apns.Request) string {
	var p struct {
		APS struct{ Event string }
	}
	_ = json.Unmarshal(r.Payload, &p)
	return p.APS.Event
}

func TestFocusChangeStartsMovesAndEndsTheActivity(t *testing.T) {
	d, f, s := newDispatcher(t, presence{})
	now := time.Now()
	ready, run, pause := focusState(focus.Ready, now), focusState(focus.Running, now), focusState(focus.Paused, now)
	saveTokens(t, s, activityToken("i1", TokenStart, "aa"))

	got := changed(d, f, FocusChange{Before: ready, After: run})
	if len(got) != 1 || event(got[0]) != "start" || got[0].Token != "aa" || got[0].PushType != "liveactivity" ||
		got[0].Topic != "com.example.aegis.ios.push-type.liveactivity" || got[0].Priority != 10 {
		t.Fatalf("start: %+v", got)
	}
	// Its update token has not come: no second activity.
	if got := changed(d, f, FocusChange{Before: run, After: ready}); len(got) != 0 {
		t.Fatalf("%s", got[0].Payload)
	}
	if got := changed(d, f, FocusChange{Before: ready, After: run}); len(got) != 0 {
		t.Fatalf("a second start: %s", got[0].Payload)
	}
	saveTokens(t, s, activityToken("i1", TokenUpdate, "bb"))
	first := changed(d, f, FocusChange{Before: run, After: pause})
	second := changed(d, f, FocusChange{Before: pause, After: run})
	if len(first) != 1 || len(second) != 1 || event(second[0]) != "update" || second[0].Token != "bb" {
		t.Fatalf("updates: %v %v", first, second)
	}
	stamp := func(r apns.Request) int64 {
		var p struct {
			APS struct{ Timestamp int64 }
		}
		_ = json.Unmarshal(r.Payload, &p)
		return p.APS.Timestamp
	}
	if stamp(second[0]) <= stamp(first[0]) {
		t.Fatal("two changes in one second have no order")
	}
	if got := changed(d, f, FocusChange{Before: run, After: ready}); len(got) != 1 || event(got[0]) != "end" {
		t.Fatalf("end: %v", got)
	}
	if got := tokens(t, s); got != "i1/start=aa" {
		t.Fatalf("an ended activity's token stays: %s", got)
	}
	// And the next one starts again.
	if got := changed(d, f, FocusChange{Before: ready, After: run}); len(got) != 1 || event(got[0]) != "start" {
		t.Fatalf("next: %v", got)
	}
}

func TestFocusChangeSkipsWhoKnowsAndWakesWhoRings(t *testing.T) {
	d, f, s := newDispatcher(t, presence{})
	now := time.Now()
	run, pause := focusState(focus.Running, now), focusState(focus.Paused, now)
	saveTokens(t, s, activityToken("i1", TokenUpdate, "aa"))
	_, _ = s.Register(context.Background(), dev("owner", "i1", "bb"), 8)

	if got := changed(d, f, FocusChange{Before: run, After: pause, By: "i1"}); len(got) != 0 {
		t.Fatal("told the phone what it did itself")
	}
	if got := changed(d, f, FocusChange{Before: run, After: pause, InFront: func(id string) bool { return id == "i1" }}); len(got) != 0 {
		t.Fatal("told a phone that is in front")
	}
	// The phone's own alarm waits: it is woken to take it back.
	got := changed(d, f, FocusChange{Rev: 9, Before: run, After: pause, Rang: "i1"})
	if len(got) != 2 || got[1].PushType != "background" || got[1].Priority != 5 || got[1].Token != "bb" ||
		string(got[1].Payload) != `{"aps":{"content-available":1},"f":{"r":9}}` {
		t.Fatalf("%+v", got)
	}
	// Nothing rings from a pause.
	if got := changed(d, f, FocusChange{Before: pause, After: run, Rang: "i1"}); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	// Apple allows a few wakes an hour.
	for i := 0; i < 6; i++ {
		changed(d, f, FocusChange{Before: run, After: pause, Rang: "i1"})
	}
	wakes := 0
	f.mu.Lock()
	for _, r := range f.reqs {
		if r.PushType == "background" {
			wakes++
		}
	}
	f.mu.Unlock()
	if wakes != 3 {
		t.Fatalf("%d wakes", wakes)
	}
}

func TestFocusUnansweredAlertsAndDropsADeadToken(t *testing.T) {
	d, f, s := newDispatcher(t, presence{})
	saveTokens(t, s, activityToken("i1", TokenUpdate, "aa"), activityToken("i2", TokenStart, "bb"), activityToken("i3", TokenUpdate, "cc"))
	f.resp = func(r apns.Request) apns.Response {
		if r.Token == "aa" {
			return apns.Response{Status: 410, Reason: "Unregistered"}
		}
		return apns.Response{Status: 200}
	}
	d.FocusUnanswered("owner", focusState(focus.Running, time.Now().Add(-25*time.Minute)), "i3", nil)
	d.wg.Wait()
	if f.count() != 2 { // i3 rang itself
		t.Fatalf("%d pushes", f.count())
	}
	for _, r := range f.reqs {
		if !strings.Contains(string(r.Payload), "PUSH_FOCUS_DONE_TITLE") || !strings.Contains(string(r.Payload), `"sound":"default"`) {
			t.Fatalf("%s", r.Payload)
		}
	}
	if got := tokens(t, s); strings.Contains(got, "aa") {
		t.Fatalf("dead token kept: %s", got)
	}
}
