package approval

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"conduit/internal/principal"
)

// Defaults for Config zero values.
const (
	DefaultTTL           = 5 * time.Minute
	DefaultExecTimeout   = 2 * time.Minute
	DefaultMaxBadReplies = 3
	// MaxTTL caps a per-action TTL (Action.TTL). An approval code is a
	// bearer credential for one frozen action; it should not outlive the
	// conversation it was asked in (conduit-enf0).
	MaxTTL     = time.Hour
	codeLength = 6
	// codeAlphabet omits look-alikes (0/O, 1/I/L) so codes are easy to type.
	codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
)

// ErrNonInteractive is returned (wrapped in *NonInteractiveError) when an
// approval is requested from a turn with no live human to ask.
var ErrNonInteractive = errors.New("human approval required, but this turn has no live human channel")

// ErrCannotPrompt is returned when the originating channel cannot deliver
// the approval prompt. The action is denied (fail closed).
var ErrCannotPrompt = errors.New("human approval required, but the originating channel cannot be prompted")

// ErrTurnStopped is returned when the turn asking for an approval was
// stopped (or its context is done). Nothing is registered.
var ErrTurnStopped = errors.New("human approval not requested: the turn that asked was stopped")

// NonInteractiveError carries the non-interactive source (heartbeat, cron,
// subagent, wake, unknown) for the model-facing error and the audit log.
type NonInteractiveError struct{ Source string }

func (e *NonInteractiveError) Error() string {
	src := e.Source
	if src == "" {
		src = "unknown"
	}
	return fmt.Sprintf("%s (origin: %s)", ErrNonInteractive.Error(), src)
}

func (e *NonInteractiveError) Unwrap() error { return ErrNonInteractive }

// Decision is the terminal state of an approval.
type Decision string

const (
	DecisionApproved Decision = "approved"
	DecisionDenied   Decision = "denied"
	DecisionExpired  Decision = "expired"
)

// Field is one labelled value shown to the human in the prompt. Fields are
// never logged; use Action.Audit for loggable metadata.
type Field struct {
	Name  string
	Value string
}

// Action describes the risky operation awaiting approval.
type Action struct {
	// Kind is a stable machine label, e.g. "email.send_as_owner".
	Kind string
	// Title is a one-line human description shown in the prompt.
	Title string
	// Fields are shown to the human (may include content previews).
	Fields []Field
	// Audit is logged on every event. Never put secrets or bodies here.
	Audit map[string]string
	// Fingerprint binds the approval to the exact parameters; see
	// Fingerprint(). ExecuteFuncs should re-verify it before acting.
	Fingerprint string
	// TTL optionally overrides the Manager's TTL for this action (e.g. the
	// SSH tool's security.approval_timeout). Zero or negative uses
	// Config.TTL; values above MaxTTL are capped (conduit-enf0).
	TTL time.Duration
	// Purpose is the agent's stated reason for the action, shown labelled as
	// the agent's words (conduit-25lt.2). Model-supplied: untrusted.
	Purpose string
}

// ttlFor returns the lifetime of a pending approval for action.
func (m *Manager) ttlFor(action Action) time.Duration {
	switch {
	case action.TTL <= 0:
		return m.cfg.TTL
	case action.TTL > MaxTTL:
		return MaxTTL
	default:
		return action.TTL
	}
}

// Ticket identifies one pending approval.
type Ticket struct {
	ID          string
	Code        string
	Kind        string
	Fingerprint string
	SessionKey  string
	ChannelID   string
	UserID      string
	// Principal is who the requesting turn acted for (principal.From on
	// the request context), recorded for the audit.
	Principal string
	// TurnID is the requesting turn (Origin.TurnID; "" for none).
	TurnID string
	// Source is the requesting turn's entry point (Origin.Source:
	// "websocket", "telegram", "tui", …).
	Source    string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Requester is the slice of *Manager a caller needs to gate an action
// (conduit-c8ct, conduit-w3l7). Tools receive it via types.ToolServices so
// they never import the gateway.
type Requester interface {
	Request(ctx context.Context, action Action, exec ExecuteFunc) (*Ticket, error)
}

var _ Requester = (*Manager)(nil)

// ExecuteFunc performs the approved action. It runs at most once, only after
// the bound human approves, with a fresh context bounded by ExecTimeout.
type ExecuteFunc func(ctx context.Context, t Ticket) (result string, err error)

// Resolution reports how an approval ended (for OnResolved hooks).
type Resolution struct {
	Ticket   Ticket
	Action   Action
	Decision Decision
	Result   string // ExecuteFunc result on approve
	Err      error  // ExecuteFunc error on approve
	// By is the answering client's name (Inbound.By of the reply that
	// bound the ticket); "" for an expiry, a revocation or an answer from
	// a client without a name.
	By string
	// Reason is why a ticket was denied without a human "no"
	// (ReasonTurnStopped, ReasonTooManyBadReplies); "" otherwise.
	Reason string
}

// Inbound is a human message offered to HandleReply by a channel inbound path.
type Inbound struct {
	ChannelID  string
	UserID     string
	SessionKey string
	Text       string
	// Notify replies to this human (used for "no such code" feedback).
	Notify Notifier
	// Principal is who sent the reply, resolved at ingress like a turn's
	// (multi-user design 5.5). Zero means the principal on the HandleReply
	// context, else the system. A reply approves only a ticket requested
	// by the same principal: a member cannot approve an owner's action and
	// the owner cannot approve a member's.
	Principal principal.Principal
	// By names the answering client (a rich client's hello name), for
	// the record of who resolved the ticket. Never used for binding.
	By string
}

// replyPrincipal is the principal ID a reply acts for.
func replyPrincipal(ctx context.Context, in Inbound) string {
	if in.Principal.Valid() {
		return in.Principal.ID
	}
	return ctxPrincipal(ctx)
}

// Config tunes a Manager. Zero values pick the defaults.
type Config struct {
	TTL           time.Duration
	ExecTimeout   time.Duration
	MaxBadReplies int
	Logger        *slog.Logger
	// Now is injectable for tests.
	Now func() time.Time
	// OnResolved, if set, is called once per terminal decision (after the
	// action ran, for approvals). Used by the gateway to note the outcome
	// in session history so the model learns what happened.
	OnResolved func(Resolution)
	// OnBound, if set, is called once when a human's "yes" binds a ticket,
	// before its action runs (Resolution.Decision approved, By set): the
	// ticket is no longer open, though its outcome is not known yet.
	// OnResolved follows once the action finished.
	OnBound func(Resolution)
}

type pending struct {
	ticket Ticket
	action Action
	origin Origin
	exec   ExecuteFunc
	timer  *time.Timer
	by     string // the answering client, set when a reply binds
}

// Manager tracks pending approvals. It is safe for concurrent use.
type Manager struct {
	cfg    Config
	log    *slog.Logger
	now    func() time.Time
	base   context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	pending map[string]*pending // by code
	bad     map[string]int      // wrong-code replies per session
	// recent: codes being carried out or resolved within RecentMemory
	// (manager_reply.go); stopped: turns whose approvals were revoked
	// (RevokeTurn), kept MaxTTL so a late request of theirs is refused.
	recent  map[string]*recentCode
	stopped map[string]time.Time
	closed  bool

	wg sync.WaitGroup
}

// NewManager creates a Manager.
func NewManager(cfg Config) *Manager {
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.ExecTimeout <= 0 {
		cfg.ExecTimeout = DefaultExecTimeout
	}
	if cfg.MaxBadReplies <= 0 {
		cfg.MaxBadReplies = DefaultMaxBadReplies
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	base, cancel := context.WithCancel(context.Background())
	return &Manager{
		cfg:     cfg,
		log:     logger.With("component", "approval"),
		now:     now,
		base:    base,
		cancel:  cancel,
		pending: make(map[string]*pending),
		bad:     make(map[string]int),
		recent:  make(map[string]*recentCode),
		stopped: make(map[string]time.Time),
	}
}

// TTL returns the configured default approval lifetime (see Action.TTL).
func (m *Manager) TTL() time.Duration { return m.cfg.TTL }

// Request registers a pending approval for action and prompts the human on
// the originating channel. It never blocks waiting for the answer: exec runs
// later, when the human approves (conduit-31jg.43). Non-interactive or
// unknown origins, and channels that cannot prompt, fail closed.
func (m *Manager) Request(ctx context.Context, action Action, exec ExecuteFunc) (*Ticket, error) {
	origin, ok := OriginFrom(ctx)
	if !ok || !origin.Interactive {
		src := origin.Source
		if !ok {
			src = "unknown"
		}
		m.audit("approval.refused_noninteractive", nil, action, "source", src, "principal", ctxPrincipal(ctx))
		return nil, &NonInteractiveError{Source: src}
	}
	if origin.Notify == nil || origin.SessionKey == "" || origin.UserID == "" {
		m.audit("approval.refused_cannot_prompt", nil, action, "source", origin.Source, "principal", ctxPrincipal(ctx))
		return nil, ErrCannotPrompt
	}
	if action.Fingerprint == "" || exec == nil {
		return nil, errors.New("approval: action fingerprint and execute func are required")
	}

	ttl := m.ttlFor(action)
	now := m.now()
	t := Ticket{
		ID:          "apr_" + randomHex(8),
		Kind:        action.Kind,
		Fingerprint: action.Fingerprint,
		SessionKey:  origin.SessionKey,
		ChannelID:   origin.ChannelID,
		UserID:      origin.UserID,
		Principal:   ctxPrincipal(ctx),
		TurnID:      origin.TurnID,
		Source:      origin.Source,
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
	}
	p := &pending{action: action, origin: origin, exec: exec}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("approval: manager closed")
	}
	// A stopped turn asks no one: its approvals were revoked when it was
	// stopped, and a tool that was still finishing must not add one.
	if _, stopped := m.stopped[t.TurnID]; (t.TurnID != "" && stopped) || ctx.Err() != nil {
		m.mu.Unlock()
		m.audit("approval.refused_turn_stopped", &t, action, "source", origin.Source)
		return nil, ErrTurnStopped
	}
	for {
		t.Code = randomCode()
		_, dup := m.pending[t.Code]
		_, recent := m.recent[t.Code]
		if !dup && !recent {
			break
		}
	}
	p.ticket = t
	m.pending[t.Code] = p
	code, id := t.Code, t.ID
	p.timer = time.AfterFunc(ttl, func() { m.expire(code, id) })
	m.mu.Unlock()

	m.audit("approval.requested", &t, action, "source", origin.Source)

	if err := origin.Notify(ctx, promptNotice(t, action, ttl, origin.RequestText)); err != nil {
		m.remove(code, id)
		m.audit("approval.prompt_failed", &t, action, "error", err.Error())
		return nil, fmt.Errorf("%w: %v", ErrCannotPrompt, err)
	}
	out := t
	return &out, nil
}

// replyRe matches "YES ABC123" / "no abc123" (optionally slash-prefixed, as
// Telegram users often type commands). Bare "yes" never matches: a code is
// required so a stray yes cannot approve the wrong thing.
var replyRe = regexp.MustCompile(`(?i)^\s*/?(yes|y|approve|no|n|deny|reject|cancel)[\s:_-]+([a-z0-9]{6})\s*[.!]?\s*$`)

// ParseReply extracts (approve, code) from an approval reply. ok is false for
// any text that is not an approval reply.
func ParseReply(text string) (approve bool, code string, ok bool) {
	m := replyRe.FindStringSubmatch(text)
	if m == nil {
		return false, "", false
	}
	// Codes always mix letters and digits, so ordinary replies such as
	// "no thanks" / "yes please" pass through to the model untouched.
	if !isCodeShaped(m[2]) {
		return false, "", false
	}
	verb := strings.ToLower(m[1])
	approve = verb == "yes" || verb == "y" || verb == "approve"
	return approve, strings.ToUpper(m[2]), true
}

func isCodeShaped(s string) bool {
	var letter, digit bool
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digit = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			letter = true
		}
	}
	return letter && digit
}

func (m *Manager) remove(code, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.pending[code]; p != nil && p.ticket.ID == id {
		p.timer.Stop()
		delete(m.pending, code)
	}
}

// Pending returns the pending tickets for a session (for status/tests).
func (m *Manager) Pending(sessionKey string) []Ticket {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Ticket
	for _, p := range m.pending {
		if p.ticket.SessionKey == sessionKey {
			out = append(out, p.ticket)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Wait blocks until all in-flight approved actions have finished.
func (m *Manager) Wait() { m.wg.Wait() }

// Close cancels pending approvals (without running them) and waits for
// in-flight approved actions.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for c, p := range m.pending {
		p.timer.Stop()
		delete(m.pending, c)
	}
	m.mu.Unlock()
	m.wg.Wait()
	m.cancel()
}

func (m *Manager) notify(ctx context.Context, n Notifier, notice Notice) {
	if n == nil {
		return
	}
	if err := n(ctx, notice); err != nil {
		m.log.Warn("approval notice delivery failed", "error", err)
	}
}

func (m *Manager) resolved(r Resolution) {
	if m.cfg.OnResolved != nil {
		m.cfg.OnResolved(r)
	}
}

// audit logs one approval event. Only ticket metadata and Action.Audit are
// logged, never Action.Fields (which may hold bodies).
func (m *Manager) audit(event string, t *Ticket, a Action, extra ...any) {
	attrs := []any{"event", event, "kind", a.Kind}
	if t != nil {
		attrs = append(attrs,
			"approval_id", t.ID,
			"session_key", t.SessionKey,
			"channel_id", t.ChannelID,
			"user_id", t.UserID,
			"principal", t.Principal,
			"expires_at", t.ExpiresAt.Format(time.RFC3339))
	}
	if len(a.Fingerprint) >= 12 {
		attrs = append(attrs, "fingerprint", a.Fingerprint[:12])
	}
	keys := make([]string, 0, len(a.Audit))
	for k := range a.Audit {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		attrs = append(attrs, k, a.Audit[k])
	}
	attrs = append(attrs, extra...)
	m.log.Info("approval audit", attrs...)
}

// ctxPrincipal is the principal ID the audit records for ctx ("system"
// when ctx carries none).
func ctxPrincipal(ctx context.Context) string {
	p, _ := principal.From(ctx)
	return p.ID
}

// promptRequestRunes and promptPurposeRunes bound the two context lines.
const (
	promptRequestRunes = 200
	promptPurposeRunes = 300
)

func promptNotice(t Ticket, a Action, ttl time.Duration, requestText string) Notice {
	var b strings.Builder
	fmt.Fprintf(&b, "APPROVAL NEEDED [%s]\n%s\n", t.Code, a.Title)
	// conduit-25lt.2: what the human asked (trusted, from the turn) next to
	// what the agent says it is doing (untrusted), before the details.
	if r := strings.TrimSpace(requestText); r != "" {
		writeField(&b, Field{Name: "You asked", Value: clipRunes(oneLine(r), promptRequestRunes)})
	}
	if p := strings.TrimSpace(a.Purpose); p != "" {
		writeField(&b, Field{Name: "Agent's stated purpose", Value: clipRunes(oneLine(p), promptPurposeRunes)})
	}
	for _, f := range a.Fields {
		writeField(&b, f)
	}
	fmt.Fprintf(&b, "\n\nReply \"YES %s\" to approve or \"NO %s\" to cancel. Expires in %s (%s).",
		t.Code, t.Code, ttl.Round(time.Second), t.ExpiresAt.Format("15:04:05"))
	b.WriteString("\nOnly you can approve this; the agent cannot.")
	return Notice{
		Text:      b.String(),
		Kind:      NoticePrompt,
		Code:      t.Code,
		ExpiresAt: t.ExpiresAt,
		Choices: []Choice{
			{Label: "Approve", Reply: "YES " + t.Code},
			{Label: "Deny", Reply: "NO " + t.Code},
		},
	}
}

// writeField renders one prompt field. Single-line values stay on the label
// line; multi-line values (commands, bodies) go on their own indented lines
// so the human can read exactly what will run.
func writeField(b *strings.Builder, f Field) {
	v := strings.TrimRight(f.Value, "\n")
	if !strings.Contains(v, "\n") {
		fmt.Fprintf(b, "\n%s: %s", f.Name, v)
		return
	}
	fmt.Fprintf(b, "\n%s:", f.Name)
	for _, line := range strings.Split(v, "\n") {
		b.WriteString("\n    ")
		b.WriteString(line)
	}
}

// Fingerprint returns a stable SHA-256 over kind and the exact parameters.
// Keys are sorted and every component is length-prefixed so distinct
// parameter sets can never collide by concatenation.
func Fingerprint(kind string, params map[string]string) string {
	h := sha256.New()
	writePart := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	writePart(kind)
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writePart(k)
		writePart(params[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// randomCode returns a code containing at least one letter and one digit
// (see isCodeShaped).
func randomCode() string {
	for {
		buf := make([]byte, codeLength)
		if _, err := rand.Read(buf); err != nil {
			panic("approval: crypto/rand failed: " + err.Error())
		}
		out := make([]byte, codeLength)
		for i, c := range buf {
			// len(codeAlphabet) is 31; modulo bias is negligible for a
			// single-use, session-bound, 5-minute code.
			out[i] = codeAlphabet[int(c)%len(codeAlphabet)]
		}
		if s := string(out); isCodeShaped(s) {
			return s
		}
	}
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic("approval: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(buf)
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// oneLine collapses whitespace runs (newlines included) to single spaces.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clipRunes shortens s to n runes, marking the cut.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
