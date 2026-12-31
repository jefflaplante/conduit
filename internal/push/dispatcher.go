package push

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"conduit/internal/push/apns"
)

// Sender sends to one APNs environment (*apns.Client).
type Sender interface {
	Send(ctx context.Context, r apns.Request) (apns.Response, error)
	Environment() apns.Environment
	KeyID() string
	HoldToken()
	Close()
}

// Presence answers whether a person is looking at an app now.
type Presence interface {
	// Attentive: at least one of the principal's connections says its app
	// is in front.
	Attentive(principal string) bool
}

// Target is what a tap on a notification opens, kept on the gateway and
// handed to the app by push_resolve. Never sent to Apple.
type Target struct {
	Kind     Kind   `json:"kind"`
	ThreadID string `json:"thread_id,omitempty"`
}

// Notification is one event for one principal.
type Notification struct {
	Kind      Kind
	Principal string
	// Group and Ref make the collapse id: one conversation (Group
	// "thread", Ref the session key) or one ticket (Group "approval", Ref
	// the code). Never sent as such.
	Group, Ref string
	// Level overrides the kind's interruption level ("" = default).
	Level string
	// Expires is when the event stops mattering (zero = kind default).
	Expires time.Time
	Target  Target
	// Pending, for approvals, reports whether the ticket still waits; it
	// is asked before the escalation push.
	Pending func() bool
}

// Options configures a Dispatcher.
type Options struct {
	Store    *Store
	Senders  []Sender
	Presence Presence
	// Kinds turns kinds off gateway-wide (missing = on).
	Kinds map[Kind]bool
	// Allowed reports whether a principal may be sent anything now (nil =
	// always): a disabled member's phone stays quiet.
	Allowed func(principal string) bool
	// Escalate is how long an approval waits while the person is attentive
	// before devices that are not in front are pushed anyway.
	Escalate time.Duration
	// CollapseKey keys the opaque collapse ids.
	CollapseKey []byte
	// Audit receives one JSON line per send or suppression (no tokens, no
	// text).
	Audit    func(line []byte)
	Logger   *slog.Logger
	Draining func() bool
	Now      func() time.Time
}

// Dispatcher turns Notifications into APNs requests.
type Dispatcher struct {
	o        Options
	senders  map[apns.Environment]Sender
	logger   *slog.Logger
	now      func() time.Time
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	retryGap time.Duration

	mu        sync.Mutex
	targets   map[string]resolveEntry // nid -> target
	sentFor   map[string]bool         // principal|ref of approvals pushed
	buckets   map[string]*bucket      // device row id
	global    map[string]*bucket      // principal; one person cannot use up another's
	breakers  map[apns.Environment]*breaker
	lastReply map[string]time.Time // collapse id -> last reply push
	busyUntil map[string]time.Time // device row id -> 429 backoff

	focusMu    sync.Mutex // one focus change is sent at a time (focus.go)
	focusStamp int64      // the last ActivityKit timestamp; under focusMu
}

type resolveEntry struct {
	principal string
	target    Target
	at        time.Time
}

const (
	resolveTTL     = 24 * time.Hour
	resolveMax     = 1024
	replyCoalesce  = 10 * time.Second
	deviceBusyWait = time.Minute
)

// New makes a dispatcher; Close stops it.
func New(o Options) *Dispatcher {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Escalate <= 0 {
		o.Escalate = 20 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		o: o, logger: o.Logger.With("component", "push"), now: o.Now, ctx: ctx, cancel: cancel,
		retryGap:  2 * time.Second,
		senders:   map[apns.Environment]Sender{},
		targets:   map[string]resolveEntry{},
		sentFor:   map[string]bool{},
		buckets:   map[string]*bucket{},
		global:    map[string]*bucket{},
		breakers:  map[apns.Environment]*breaker{},
		lastReply: map[string]time.Time{},
		busyUntil: map[string]time.Time{},
	}
	for _, s := range o.Senders {
		d.senders[s.Environment()] = s
		d.breakers[s.Environment()] = &breaker{}
	}
	return d
}

// Environments lists the environments with a key.
func (d *Dispatcher) Environments() []apns.Environment {
	var out []apns.Environment
	for _, e := range []apns.Environment{apns.Sandbox, apns.Production} {
		if d.senders[e] != nil {
			out = append(out, e)
		}
	}
	return out
}

// HasEnvironment reports whether env has a key.
func (d *Dispatcher) HasEnvironment(env apns.Environment) bool { return d.senders[env] != nil }

// Store is the device store.
func (d *Dispatcher) Store() *Store { return d.o.Store }

// Close stops pending escalations and waits for sends in flight (at most
// 5 s), then drops connections.
func (d *Dispatcher) Close() {
	d.cancel()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	for _, s := range d.senders {
		s.Close()
	}
}

// Notify handles n in the background.
func (d *Dispatcher) Notify(n Notification) {
	if n.Principal == "" || n.Kind == "" {
		return
	}
	if on, set := d.o.Kinds[switchOf(n.Kind)]; set && !on {
		d.audit(n, "", "", "suppressed", "kind_off")
		return
	}
	if d.o.Draining != nil && d.o.Draining() {
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.handle(n)
	}()
}

// ApprovalDone sends the replacement for an approval prompt that was
// pushed; nothing when none was.
func (d *Dispatcher) ApprovalDone(principal, code string) {
	key := principal + "\x00" + code
	d.mu.Lock()
	sent := d.sentFor[key]
	delete(d.sentFor, key)
	d.mu.Unlock()
	if !sent {
		return
	}
	d.Notify(Notification{Kind: KindApprovalDone, Principal: principal, Group: "approval", Ref: code})
}

// Resolve returns what a notification id opens, for its own principal only.
func (d *Dispatcher) Resolve(principal, nid string) (Target, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.targets[nid]
	if !ok || e.principal != principal || d.now().Sub(e.at) > resolveTTL {
		return Target{}, false
	}
	return e.target, true
}

func (d *Dispatcher) handle(n Notification) {
	if n.Kind == KindApproval && d.attentive(n.Principal) {
		// Someone is looking at an app; the prompt is on its screen. Push
		// only if it is still waiting a little later.
		d.audit(n, "", "", "deferred", "attentive")
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(d.o.Escalate):
		}
		if n.Pending != nil && !n.Pending() {
			return
		}
		d.sendAll(n)
		return
	}
	if n.Kind != KindApproval && n.Kind != KindApprovalDone && n.Kind != KindTest && n.Kind != KindReminder && d.attentive(n.Principal) {
		d.audit(n, "", "", "suppressed", "attentive")
		return
	}
	d.sendAll(n)
}

func (d *Dispatcher) attentive(principal string) bool {
	return d.o.Presence != nil && d.o.Presence.Attentive(principal)
}

func (d *Dispatcher) allowed(principal string) bool {
	return d.o.Allowed == nil || d.o.Allowed(principal)
}

func (d *Dispatcher) sendAll(n Notification) {
	if !d.allowed(n.Principal) {
		d.audit(n, "", "", "suppressed", "not_allowed")
		return
	}
	devs, err := d.o.Store.ForPrincipal(d.ctx, n.Principal)
	if err != nil {
		d.logger.Warn("push: device lookup failed", "error", err)
		return
	}
	cid := collapseID(d.o.CollapseKey, n.Principal, n.Group, n.Ref)
	if n.Kind == KindReply || n.Kind == KindQuestion {
		d.mu.Lock()
		last := d.lastReply[cid]
		if n.Kind == KindReply && d.now().Sub(last) < replyCoalesce {
			d.mu.Unlock()
			d.audit(n, "", cid, "suppressed", "coalesced")
			return
		}
		d.lastReply[cid] = d.now()
		d.mu.Unlock()
	}
	nid := ""
	if n.Kind != KindApprovalDone {
		nid = newNID()
		d.remember(nid, n)
	}
	level, prio, exp, expireNow := d.shape(n)
	any := false
	for _, dev := range devs {
		if !dev.Wants(n.Kind) {
			continue
		}
		if !d.allow(n, dev) {
			continue
		}
		req := apns.Request{
			Token: dev.Token, Topic: dev.Topic, PushType: "alert", Priority: prio,
			Expiration: exp, ExpireNow: expireNow, CollapseID: cid, Payload: BuildPayload(dev.wording(n.Kind), level, cid, nid),
		}
		if d.send(n, dev, req, cid) {
			any = true
		}
	}
	if len(devs) == 0 {
		d.audit(n, "", cid, "suppressed", "no_device")
	}
	if any && n.Kind == KindApproval {
		d.mu.Lock()
		d.sentFor[n.Principal+"\x00"+n.Ref] = true
		d.mu.Unlock()
	}
}

// shape picks level, priority and expiry for n.
func (d *Dispatcher) shape(n Notification) (level string, prio int, exp time.Time, expireNow bool) {
	now := d.now()
	level, prio = LevelActive, 10
	switch n.Kind {
	case KindApproval:
		level = LevelTimeSensitive
		exp = n.Expires
	case KindApprovalDone:
		level, prio, expireNow = LevelPassive, 5, true
	case KindReply:
		exp = now.Add(15 * time.Minute)
	case KindQuestion, KindNotify, KindRelay, KindReminder:
		exp = now.Add(time.Hour)
	case KindTest:
		exp = now.Add(5 * time.Minute)
	}
	if n.Kind == KindReminder {
		// The person chose the time.
		level = LevelTimeSensitive
	}
	if n.Level != "" {
		level = n.Level
	}
	if level == LevelPassive {
		prio = 5
	}
	if !n.Expires.IsZero() && n.Kind != KindApprovalDone {
		exp = n.Expires
	}
	if exp.IsZero() && !expireNow {
		exp = now.Add(time.Hour)
	}
	return
}

func (d *Dispatcher) remember(nid string, n Notification) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if len(d.targets) >= resolveMax {
		for k, e := range d.targets {
			if now.Sub(e.at) > resolveTTL || len(d.targets) >= resolveMax {
				delete(d.targets, k)
			}
			if len(d.targets) < resolveMax/2 {
				break
			}
		}
	}
	t := n.Target
	t.Kind = n.Kind
	d.targets[nid] = resolveEntry{principal: n.Principal, target: t, at: now}
}

// allow applies the per-device and per-person rate limits. Approvals, their
// replacement and tests skip the per-device bucket; everything shares the
// person's (a runaway loop).
func (d *Dispatcher) allow(n Notification, dev Device) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if until := d.busyUntil[dev.ID]; now.Before(until) {
		d.auditLocked(n, dev.ID, "", "suppressed", "device_busy")
		return false
	}
	urgent := n.Kind == KindApproval || n.Kind == KindApprovalDone || n.Kind == KindTest || n.Kind == KindReminder || n.Level == LevelTimeSensitive
	if !urgent {
		b := d.buckets[dev.ID]
		if b == nil {
			b = newBucket(5, 2*time.Minute, now)
			d.buckets[dev.ID] = b
		}
		if !b.take(now) {
			d.auditLocked(n, dev.ID, "", "suppressed", "rate")
			return false
		}
	}
	all := d.global[n.Principal]
	if all == nil {
		all = newBucket(60, time.Hour/60, now)
		d.global[n.Principal] = all
	}
	if !all.take(now) {
		d.auditLocked(n, dev.ID, "", "suppressed", "rate_global")
		return false
	}
	return true
}

// errNoSender: the device's environment has no key.
var errNoSender = errors.New("no key for this environment")

// send makes one request to a registered device and notes the answer on its
// row. It reports acceptance.
func (d *Dispatcher) send(n Notification, dev Device, req apns.Request, cid string) bool {
	return d.deliver(n, dev.Environment, dev.ID, req, cid,
		func(status string, ok bool) { d.o.Store.RecordResult(context.Background(), dev.ID, status, ok) },
		func(at time.Time) error { return d.o.Store.DeleteGone(context.Background(), dev.ID, at) })
}

// deliver makes one request (and one bounded retry on a 5xx or a transport
// failure while the notification still matters) and reports acceptance. id
// names the device in the audit and for its back-off; record takes the
// outcome, gone a token Apple called dead (since when, if it said).
func (d *Dispatcher) deliver(n Notification, env apns.Environment, id string, req apns.Request, cid string,
	record func(status string, ok bool), gone func(at time.Time) error) bool {
	s := d.senders[env]
	if s == nil {
		d.audit(n, id, cid, "failed", errNoSender.Error())
		return false
	}
	br := d.breakers[env]
	if br.open(d.now()) {
		d.audit(n, id, cid, "suppressed", "breaker_open")
		return false
	}
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(d.ctx, 15*time.Second)
		res, err := s.Send(ctx, req)
		cancel()
		outcome := apns.Retry
		status := "transport_error"
		if err == nil {
			outcome = apns.Classify(res)
			status = statusText(res)
		}
		d.auditSend(n, id, cid, req.ID, res, outcome, err)
		switch outcome {
		case apns.Accepted:
			br.ok()
			record(status, true)
			return true
		case apns.DropDevice:
			br.ok()
			var at time.Time
			if res.Status == 410 {
				at = res.Timestamp
			}
			if err := gone(at); err != nil {
				d.logger.Warn("push: removing a dead device failed", "device", id, "error", err)
			}
			return false
		case apns.ProviderFault:
			if res.Reason == "TooManyProviderTokenUpdates" {
				s.HoldToken()
			}
			if br.fail(d.now()) {
				d.logger.Error("push: APNs refused the provider key; pushes paused 5 minutes", "environment", env, "reason", res.Reason)
			}
			record(status, false)
			return false
		case apns.DeviceBusy:
			d.mu.Lock()
			d.busyUntil[id] = d.now().Add(deviceBusyWait)
			d.mu.Unlock()
			record(status, false)
			return false
		case apns.Bug:
			d.logger.Error("push: APNs refused a request Conduit built", "status", res.Status, "reason", res.Reason)
			record(status, false)
			return false
		}
		// Retry: once, on a fresh connection, if it still matters.
		if attempt > 0 || d.ctx.Err() != nil || (!req.Expiration.IsZero() && d.now().Add(d.retryGap).After(req.Expiration)) || req.ExpireNow {
			record(status, false)
			return false
		}
		s.Close()
		select {
		case <-d.ctx.Done():
			return false
		case <-time.After(d.retryGap):
		}
	}
}

func statusText(r apns.Response) string {
	if r.Reason == "" {
		return itoa(r.Status)
	}
	return itoa(r.Status) + " " + r.Reason
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Test sends a test notification to one device row and reports APNs'
// answer.
func (d *Dispatcher) Test(ctx context.Context, rowID string) (apns.Response, error) {
	dev, err := d.o.Store.Get(ctx, rowID)
	if err != nil {
		return apns.Response{}, err
	}
	s := d.senders[dev.Environment]
	if s == nil {
		return apns.Response{}, errNoSender
	}
	n := Notification{Kind: KindTest, Principal: dev.Principal, Group: "test", Ref: dev.ID}
	cid := collapseID(d.o.CollapseKey, n.Principal, n.Group, n.Ref)
	level, prio, exp, _ := d.shape(n)
	req := apns.Request{Token: dev.Token, Topic: dev.Topic, PushType: "alert", Priority: prio, Expiration: exp,
		CollapseID: cid, ID: apns.NewUUID(), Payload: BuildPayload(KindTest, level, cid, "")}
	res, err := s.Send(ctx, req)
	outcome := apns.Retry
	if err == nil {
		outcome = apns.Classify(res)
	}
	d.auditSend(n, dev.ID, cid, req.ID, res, outcome, err)
	if err == nil {
		d.o.Store.RecordResult(ctx, dev.ID, statusText(res), outcome == apns.Accepted)
		if outcome == apns.Accepted {
			d.breakers[dev.Environment].ok()
		}
	}
	return res, err
}

// Status is the provider's state for /api/status and the CLI.
type Status struct {
	Environments []EnvStatus `json:"environments"`
}

// EnvStatus is one environment.
type EnvStatus struct {
	Environment apns.Environment `json:"environment"`
	KeyIDSuffix string           `json:"key_id_suffix"`
	BreakerOpen bool             `json:"breaker_open"`
	LastFault   string           `json:"last_fault,omitempty"`
}

// Status reports each environment.
func (d *Dispatcher) Status() Status {
	var st Status
	for _, e := range d.Environments() {
		s := d.senders[e]
		id := s.KeyID()
		if len(id) > 4 {
			id = id[len(id)-4:]
		}
		br := d.breakers[e]
		open, fault := br.state(d.now())
		st.Environments = append(st.Environments, EnvStatus{Environment: e, KeyIDSuffix: id, BreakerOpen: open, LastFault: fault})
	}
	return st
}

// Resume ends the pauses that Apple's refusals made, and says how many
// there were. The next notification finds out whether it takes them again.
func (d *Dispatcher) Resume() int {
	n := 0
	for _, b := range d.breakers {
		if b.open(d.now()) {
			b.ok()
			n++
		}
	}
	return n
}

// auditLine is one line of logs/push.jsonl.
type auditLine struct {
	Time      string `json:"time"`
	Kind      Kind   `json:"kind"`
	Principal string `json:"principal"`
	Device    string `json:"device,omitempty"`
	APNsID    string `json:"apns_id,omitempty"`
	Collapse  string `json:"collapse,omitempty"`
	Result    string `json:"result"`
	Status    int    `json:"status,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func (d *Dispatcher) audit(n Notification, dev, cid, result, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.auditLocked(n, dev, cid, result, reason)
}

func (d *Dispatcher) auditLocked(n Notification, dev, cid, result, reason string) {
	if d.o.Audit == nil {
		return
	}
	b, _ := json.Marshal(auditLine{Time: d.now().UTC().Format(time.RFC3339Nano), Kind: n.Kind, Principal: n.Principal,
		Device: dev, Collapse: cid, Result: result, Reason: reason})
	d.o.Audit(append(b, '\n'))
}

func (d *Dispatcher) auditSend(n Notification, dev, cid, apnsID string, res apns.Response, o apns.Outcome, err error) {
	line := auditLine{Time: d.now().UTC().Format(time.RFC3339Nano), Kind: n.Kind, Principal: n.Principal,
		Device: dev, APNsID: apnsID, Collapse: cid, Result: o.String(), Status: res.Status, Reason: res.Reason}
	if err != nil {
		line.Reason = "transport error"
	}
	if o != apns.Accepted {
		d.logger.Info("push send not accepted", "kind", n.Kind, "device", dev, "status", res.Status, "reason", line.Reason)
	}
	if d.o.Audit == nil {
		return
	}
	b, _ := json.Marshal(line)
	d.o.Audit(append(b, '\n'))
}

// bucket is a token bucket with an explicit clock.
type bucket struct {
	cap    float64
	tokens float64
	every  time.Duration
	at     time.Time
}

func newBucket(capacity int, every time.Duration, now time.Time) *bucket {
	return &bucket{cap: float64(capacity), tokens: float64(capacity), every: every, at: now}
}

func (b *bucket) take(now time.Time) bool {
	if el := now.Sub(b.at); el > 0 {
		b.tokens += float64(el) / float64(b.every)
		if b.tokens > b.cap {
			b.tokens = b.cap
		}
		b.at = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// breaker opens after 3 consecutive provider faults, for 5 minutes.
type breaker struct {
	mu        sync.Mutex
	fails     int
	openUntil time.Time
	fault     string
}

func (b *breaker) open(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return now.Before(b.openUntil)
}

func (b *breaker) state(now time.Time) (bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return now.Before(b.openUntil), b.fault
}

func (b *breaker) ok() {
	b.mu.Lock()
	b.fails, b.openUntil, b.fault = 0, time.Time{}, ""
	b.mu.Unlock()
}

// fail counts a provider fault; it reports true when the breaker opens.
func (b *breaker) fail(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fails++
	b.fault = "provider key refused"
	if b.fails >= 3 {
		b.fails = 0
		b.openUntil = now.Add(5 * time.Minute)
		return true
	}
	return false
}
