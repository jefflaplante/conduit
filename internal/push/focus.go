package push

// The focus timer on a sleeping iPhone (docs/push.md "The focus timer"):
// its Live Activity is started, moved and ended through ActivityKit
// pushes, and the app is woken when an alarm it set has to go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"conduit/internal/database"
	"conduit/internal/focus"
	"conduit/internal/push/apns"
)

// Activity token kinds: one starts an activity, the other moves the one
// that is on the screen.
const (
	TokenStart  = "start"
	TokenUpdate = "update"
)

// activityTopic is what APNs wants after the bundle id for Live Activities.
const activityTopic = ".push-type.liveactivity"

// maxActivityTokens is how many are kept per person: two for each install.
const maxActivityTokens = 16

// startWait is how long a started activity may go without the app handing
// over its update token before another start is tried. The system ends an
// activity after eight hours itself.
const startWait = 8 * time.Hour

// ActivityToken is an ActivityKit push token (a push_activity_tokens row,
// migration 34). Never logged.
type ActivityToken struct {
	Principal   string
	DeviceID    string
	Kind        string
	AuthTokenID string
	Topic       string
	Environment apns.Environment
	Token       string
	ActivityID  string
	// StartedAt, of a start token: an activity was started with it and its
	// update token has not come yet.
	StartedAt time.Time
}

// SaveActivityToken keeps t in place of the install's token of that kind;
// an empty token forgets it. The app is awake to send it, so it has put its
// activities right itself: an activity waited for no longer is.
func (s *Store) SaveActivityToken(ctx context.Context, t ActivityToken) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM push_activity_tokens WHERE (principal = ? AND device_id = ? AND kind = ?)
		OR (environment = ? AND topic = ? AND token = ?)`,
		t.Principal, t.DeviceID, t.Kind, t.Environment, t.Topic, t.Token); err != nil {
		return err
	}
	if t.Token != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO push_activity_tokens (principal, device_id, kind, auth_token_id, topic,
			environment, token, activity_id, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.Principal, t.DeviceID, t.Kind, t.AuthTokenID, t.Topic, t.Environment, t.Token, t.ActivityID,
			database.FormatStoredTime(s.now())); err != nil {
			return err
		}
	}
	// Installs that are gone are not told apart from quiet ones: the
	// newest stay.
	if _, err := tx.ExecContext(ctx, `DELETE FROM push_activity_tokens WHERE principal = ? AND rowid NOT IN
		(SELECT rowid FROM push_activity_tokens WHERE principal = ? ORDER BY updated_at DESC LIMIT ?)`,
		t.Principal, t.Principal, maxActivityTokens); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE push_activity_tokens SET started_at = NULL WHERE principal = ? AND device_id = ?`,
		t.Principal, t.DeviceID); err != nil {
		return err
	}
	return tx.Commit()
}

// ActivityTokens lists the principal's tokens, or everyone's when empty.
func (s *Store) ActivityTokens(ctx context.Context, principal string) ([]ActivityToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT principal, device_id, kind, auth_token_id, topic, environment, token, activity_id, started_at
		FROM push_activity_tokens WHERE ? = '' OR principal = ? ORDER BY principal, device_id, kind`, principal, principal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActivityToken
	for rows.Next() {
		var t ActivityToken
		var env string
		var started sql.NullString
		if err := rows.Scan(&t.Principal, &t.DeviceID, &t.Kind, &t.AuthTokenID, &t.Topic, &env, &t.Token, &t.ActivityID, &started); err != nil {
			return nil, err
		}
		t.Environment = apns.Environment(env)
		if started.Valid {
			t.StartedAt, _ = database.ParseStoredTime(started.String)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) activityStarted(ctx context.Context, t ActivityToken) error {
	_, err := s.db.ExecContext(ctx, `UPDATE push_activity_tokens SET started_at = ? WHERE principal = ? AND device_id = ? AND kind = ? AND token = ?`,
		database.FormatStoredTime(s.now()), t.Principal, t.DeviceID, t.Kind, t.Token)
	return err
}

// dropActivityToken forgets exactly this token: one registered meanwhile
// in its place stays.
func (s *Store) dropActivityToken(ctx context.Context, t ActivityToken) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM push_activity_tokens WHERE principal = ? AND device_id = ? AND kind = ? AND token = ?`,
		t.Principal, t.DeviceID, t.Kind, t.Token)
	return err
}

// FocusChange is the timer before and after a change by the install By.
type FocusChange struct {
	Principal     string
	Rev           int64
	Before, After focus.State
	By            string
	// Rang is the install whose alarm was set for Before ("" for none): it
	// is woken when another device takes over.
	Rang string
	// InFront reports whether an install's app is connected and in front:
	// it has shown the change already.
	InFront func(deviceID string) bool
}

// FocusChanged brings the Live Activity on the person's other iPhones to
// the new state, in the background.
func (d *Dispatcher) FocusChanged(c FocusChange) {
	d.focusRun(func() {
		now := d.now()
		before, after := c.Before.Finished(now), c.After.Finished(now)
		for _, dev := range d.focusDevices(c.Principal) {
			if dev.id == c.By || (c.InFront != nil && c.InFront(dev.id)) {
				continue
			}
			// Its alarm waits, or rings if the run is over by now.
			wake := dev.id == c.Rang && (c.Before.State == focus.Running || c.Before.State == focus.Done)
			switch {
			case dev.update != nil && !after.Active():
				d.sendActivity(KindFocusEnd, *dev.update, "end", after, "")
			case dev.update != nil:
				d.sendActivity(KindFocusUpdate, *dev.update, "update", after, "")
			case dev.start == nil:
			case !dev.start.StartedAt.IsZero() && now.Sub(dev.start.StartedAt) < startWait:
				// It has one that cannot be reached: the app did not get to
				// hand over its token. Woken, it puts that right itself.
				wake = true
			case after.Active() && after.State != focus.Done && !(before.State == focus.Running || before.State == focus.Paused):
				d.sendActivity(KindFocusStart, *dev.start, "start", after, "PUSH_FOCUS_START")
			}
			if wake {
				d.wakeForFocus(c.Principal, dev.id, c.Rev)
			}
		}
	})
}

// FocusUnanswered tells the person's iPhones, other than By (which rang
// itself), that time is up, with an alert.
func (d *Dispatcher) FocusUnanswered(principal string, state focus.State, by string, inFront func(deviceID string) bool) {
	d.focusRun(func() {
		done := state.AtEnd()
		alert := "PUSH_FOCUS_DONE"
		if done.Phase != focus.Focus {
			alert = "PUSH_FOCUS_BREAK_DONE"
		}
		for _, dev := range d.focusDevices(principal) {
			switch {
			case dev.id == by || (inFront != nil && inFront(dev.id)):
			case dev.update != nil:
				d.sendActivity(KindFocusDone, *dev.update, "update", done, alert)
			case dev.start != nil && dev.start.StartedAt.IsZero():
				d.sendActivity(KindFocusDone, *dev.start, "start", done, alert)
			}
		}
	})
}

func (d *Dispatcher) focusRun(work func()) {
	if d.o.Draining != nil && d.o.Draining() {
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		// One at a time: a start is noted before the change after it looks.
		d.focusMu.Lock()
		defer d.focusMu.Unlock()
		work()
	}()
}

type focusDevice struct {
	id            string
	start, update *ActivityToken
}

func (d *Dispatcher) focusDevices(principal string) []focusDevice {
	if !d.allowed(principal) {
		return nil
	}
	tokens, err := d.o.Store.ActivityTokens(d.ctx, principal)
	if err != nil {
		d.logger.Warn("push: activity token lookup failed", "error", err)
		return nil
	}
	var out []focusDevice
	for i := range tokens { // ordered by device
		t := &tokens[i]
		if len(out) == 0 || out[len(out)-1].id != t.DeviceID {
			out = append(out, focusDevice{id: t.DeviceID})
		}
		if last := &out[len(out)-1]; t.Kind == TokenStart {
			last.start = t
		} else {
			last.update = t
		}
	}
	return out
}

// allowFocus takes one from the token bucket named key.
func (d *Dispatcher) allowFocus(key string, burst int, every time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	b := d.buckets[key]
	if b == nil {
		b = newBucket(burst, every, d.now())
		d.buckets[key] = b
	}
	return b.take(d.now())
}

func (d *Dispatcher) sendActivity(kind Kind, t ActivityToken, event string, state focus.State, alert string) {
	n := Notification{Kind: kind, Principal: t.Principal}
	id := d.focusDeviceID(t.Principal, t.DeviceID)
	if !d.allowFocus("focus\x00"+id, 60, time.Minute) {
		d.audit(n, id, "", "suppressed", "rate")
		return
	}
	now := d.now()
	// Apple keeps the push with the latest timestamp, in whole seconds: two
	// changes within one second still have an order.
	d.focusStamp = max(d.focusStamp+1, now.Unix())
	exp := now.Add(time.Hour)
	if state.State == focus.Running {
		exp = time.UnixMilli(state.EndsAt).Add(time.Hour)
	}
	req := apns.Request{Token: t.Token, Topic: t.Topic + activityTopic, PushType: "liveactivity", Priority: 10,
		Expiration: exp, Payload: ActivityPayload(event, state, alert, time.Unix(d.focusStamp, 0))}
	ok := d.deliver(n, t.Environment, id, req, "", func(string, bool) {}, func(time.Time) error {
		return d.o.Store.dropActivityToken(context.Background(), t)
	})
	var err error
	switch {
	case ok && event == "start":
		err = d.o.Store.activityStarted(context.Background(), t)
	case ok && event == "end":
		err = d.o.Store.dropActivityToken(context.Background(), t)
	}
	if err != nil {
		d.logger.Warn("push: activity token not updated", "error", err)
	}
}

// focusDeviceID is how the audit names an install: its push_devices row,
// or an opaque id of its own when notifications are off there.
func (d *Dispatcher) focusDeviceID(principal, deviceID string) string {
	if dev, err := d.o.Store.ByInstall(d.ctx, principal, deviceID); err == nil {
		return dev.ID
	}
	return "la_" + collapseID(d.o.CollapseKey, principal, "focus", deviceID)[:24]
}

// wakeForFocus asks iOS to run the app in the background for a moment, so
// it takes back the alarm it set. Apple allows two or three such pushes an
// hour and promises none of them.
func (d *Dispatcher) wakeForFocus(principal, deviceID string, rev int64) {
	dev, err := d.o.Store.ByInstall(d.ctx, principal, deviceID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			d.logger.Warn("push: device lookup failed", "error", err)
		}
		return
	}
	n := Notification{Kind: KindFocusWake, Principal: principal}
	if !d.allowFocus("focus_wake\x00"+dev.ID, 3, 20*time.Minute) {
		d.audit(n, dev.ID, "", "suppressed", "rate")
		return
	}
	d.send(n, dev, apns.Request{Token: dev.Token, Topic: dev.Topic, PushType: "background", Priority: 5,
		Expiration: d.now().Add(time.Hour), Payload: WakePayload(rev)}, "")
}

// WakePayload tells the app that the focus timer reached revision rev on
// another device.
func WakePayload(rev int64) []byte {
	b, _ := json.Marshal(map[string]any{
		"aps": map[string]int{"content-available": 1},
		"f":   map[string]int64{"r": rev},
	})
	return b
}

// activityState is FocusActivityAttributes.ContentState as the app decodes
// it: by the default JSONDecoder, so a date is a number of seconds since
// 2001. testdata/focus_activity.json pins it, and the app's tests read a
// copy of that file.
type activityState struct {
	Phase     string   `json:"phase"`
	Start     *float64 `json:"start,omitempty"`
	End       *float64 `json:"end,omitempty"`
	Remaining *float64 `json:"remaining,omitempty"`
	Fraction  float64  `json:"fraction"`
	Sessions  string   `json:"sessions"`
	Next      string   `json:"next"`
}

// appleEpoch is 2001-01-01 UTC, ms since 1970.
const appleEpoch = 978_307_200_000

// The phases' names in the app.
var activityPhase = map[string]string{focus.Focus: "focus", focus.ShortBreak: "shortBreak", focus.LongBreak: "longBreak"}

func newActivityState(s focus.State) activityState {
	seconds := func(ms int64) *float64 { v := float64(ms) / 1000; return &v }
	a := activityState{Phase: activityPhase[s.Phase], Next: activityPhase[s.AtEnd().Next()]}
	if n := s.Session(); n > 0 {
		a.Sessions = fmt.Sprintf("%d of %d", n, focus.Cycle)
	}
	switch s.State {
	case focus.Running:
		a.Start, a.End, a.Fraction = seconds(s.EndsAt-s.Span-appleEpoch), seconds(s.EndsAt-appleEpoch), 1
	case focus.Paused:
		a.Remaining, a.Fraction = seconds(s.Remaining), math.Min(1, float64(s.Remaining)/float64(s.Span))
	}
	return a
}

type locText struct {
	Key  string   `json:"loc-key"`
	Args []string `json:"loc-args"`
}

// ActivityPayload is an ActivityKit push: event is start, update or end,
// alert the stem of the app's strings ("" for none; a start must have one).
func ActivityPayload(event string, s focus.State, alert string, at time.Time) []byte {
	aps := map[string]any{"timestamp": at.Unix(), "event": event, "content-state": newActivityState(s)}
	if s.State == focus.Running {
		// The views then say that time is up.
		aps["stale-date"] = (s.EndsAt + 999) / 1000
	}
	if alert != "" {
		text := map[string]any{"title": locText{alert + "_TITLE", []string{}}, "body": locText{alert + "_BODY", []string{}}}
		if s.State == focus.Done {
			text["sound"] = "default"
		}
		aps["alert"] = text
	}
	switch event {
	case "start":
		aps["attributes-type"] = "FocusActivityAttributes"
		aps["attributes"] = map[string]any{}
		aps["input-push-token"] = 1
	case "end":
		aps["dismissal-date"] = at.Unix() - 1
	}
	b, _ := json.Marshal(map[string]any{"aps": aps})
	return b
}
