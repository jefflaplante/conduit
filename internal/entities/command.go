package entities

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Origin says who asked for a command.
type Origin int

// Origins.
const (
	// OriginTap is a client control. The commander runs the whole check
	// chain, including two-step confirmation.
	OriginTap Origin = iota
	// OriginAgent is the agent's tool call. The caller's approval gate does
	// the confirming (use Describe for its prompt); the commander still
	// enforces controllability, validity and rate limits, and refuses
	// disarm.
	OriginAgent
)

func (o Origin) String() string {
	if o == OriginAgent {
		return "agent"
	}
	return "tap"
}

// Needs values of a Result.
const (
	NeedsConfirm = "confirm"
	NeedsCode    = "code"
)

// Confirmation issuing is rate-limited per connection.
const (
	issueBurst     = 10
	issuePerMinute = 30
)

// Request is one command attempt.
type Request struct {
	Origin Origin
	// Conn identifies the client connection; confirmation tokens are bound
	// to it. Required for OriginTap. Opaque to the commander.
	Conn string
	// Shown reports whether the entity is on a scene this client is shown.
	// Required for OriginTap (nil means nothing is shown); ignored for
	// OriginAgent.
	Shown   func(id string) bool
	Command Command
	// ConfirmToken and Code are Secrets so no way of printing a Request
	// shows them.
	ConfirmToken Secret
	// Code is the alarm code. It is read only for a tap's disarm and arm
	// (an arm with a code is the second step after needs "code"), and only
	// for that one execution; on any other action, and from the agent, it
	// is ignored.
	Code Secret
	// Identity is the Entity.Identity the command was approved for (from
	// Prepare). If the id now names a different device, or the entity is
	// gone, the command is refused as unavailable: an approval given for
	// one device never switches another. Required for OriginAgent (an
	// agent request without it is refused); optional for taps, which bind
	// their confirmation tokens to the identity instead.
	Identity string
	// Admit, when set, is asked once right before the per-entity and
	// global command limits are charged, that is only for a command that
	// is about to execute (never for a confirmation that is asked or a
	// refusal). An error refuses the command: with its own code when it is
	// an *Error, else as rate_limited. The gateway
	// sets it for household members, whose own hourly command limit comes
	// on top of the entity and global limits.
	Admit func() error
	// MemberLimits draws the command from a separate set of per-entity and
	// global buckets (same rates): a household member's commands never use
	// up the owner's, so a member can never get the owner's taps or agent
	// refused as rate_limited. The gateway sets it for members.
	MemberLimits bool
	// Caller says who asked, for the audit (the agent's turn: session,
	// origin). Opaque to the commander: it is copied into the audit event
	// and otherwise unused. Set by the gateway, never by the model.
	Caller any
}

// Result is the outcome, shaped like the contract's entity_result.
type Result struct {
	OK    bool
	Code  string // contract code when !OK and Needs == ""
	Error string // safe to send: generic per code for taps
	Needs string // "", NeedsConfirm or NeedsCode
	// Prompt is written by the gateway from the registry's name and id.
	Prompt       string
	ConfirmToken string
	// NoAnswer: the source did not answer in time, so the command may
	// still have been carried out (Code is unavailable).
	NoAnswer bool
	// Internal is the underlying error, for the gateway's log only. Never
	// send it to a client. For disarm it is a fixed text per outcome, so
	// it cannot contain the alarm code.
	Internal error
}

// AuditEvent records one decision. It never carries command values, so an
// alarm code cannot reach it.
type AuditEvent struct {
	Time   time.Time
	Entity string
	Domain string
	Action string
	Origin Origin
	// Conn is the request's connection key (taps; empty for the agent),
	// so the caller can name the client in its own audit record.
	Conn string
	// Caller is the request's Caller, as given.
	Caller any
	Tier   Tier
	// Result is "ok", "needs_confirm", "needs_code", "wrong_code",
	// "code_lockout" or a contract code.
	Result string
	// Detail is the underlying error text, if any. For disarm it is a fixed
	// text per outcome and never source text, so it cannot hold the code.
	Detail string
}

// CommanderOptions configures a Commander.
type CommanderOptions struct {
	Audit func(AuditEvent) // nil: no audit; called synchronously from Do
	Now   func() time.Time // nil: time.Now
}

// Commander is the single entry point for entity commands, from a client
// tap or from the agent.
type Commander struct {
	reg    *Registry
	audit  func(AuditEvent)
	now    func() time.Time
	tokens tokenStore
	limits *limiter // commands, per entity and global
	// memberLimits are the buckets of members' commands (MemberLimits).
	memberLimits *limiter
	issues       *limiter // confirmation tokens, per connection
	codes        codeGuard
}

// NewCommander returns a Commander over reg.
func NewCommander(reg *Registry, opts CommanderOptions) *Commander {
	c := &Commander{reg: reg, audit: opts.Audit, now: opts.Now, limits: newLimiter(), memberLimits: newLimiter(), issues: newLimiter()}
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

// Do checks and, when everything passes, executes a command.
//
// For a tap the checks run in this order: valid id and a connection key
// (invalid), shown to this client (not_shown, checked before the registry
// is consulted so a client learns nothing about entities it is not
// shown), known and available (unavailable), controllable
// (not_controllable), action and value (invalid), then confirmation.
// Confirmation applies to every confirm- and locked-tier command, to
// unlock, and to disarm, which also needs a code; without a valid token
// (and code) the result asks for them with a fresh token. Issuing tokens is
// rate-limited per connection; the per-entity and global command limits
// are charged only when a command is about to execute (a token spent on a
// rate-limited execution is gone; the client asks again).
//
// Error text in a tap's Result is generic per code and never names an
// entity; the detail is in Result.Internal and the audit event.
func (c *Commander) Do(ctx context.Context, r Request) Result {
	cmd := r.Command
	if len(cmd.Value) == 0 {
		cmd.Value = nil // {} and absent bind the same
	}
	now := c.now()
	tap := r.Origin == OriginTap
	ev := AuditEvent{Time: now, Entity: cmd.Entity, Domain: DomainOf(cmd.Entity), Action: clipForError(cmd.Action), Origin: r.Origin, Conn: r.Conn, Caller: r.Caller}
	fail := func(code string, detail error) Result {
		return c.fail(ev, tap, code, detail)
	}
	if !ValidID(cmd.Entity) {
		ev.Entity, ev.Domain = clipForError(cmd.Entity), ""
		return fail(CodeInvalid, errors.New("invalid entity id"))
	}
	if tap && r.Conn == "" {
		return fail(CodeInvalid, errors.New("tap request without a connection key"))
	}
	if tap && (r.Shown == nil || !r.Shown(cmd.Entity)) {
		return fail(CodeNotShown, errors.New("entity not shown to this connection"))
	}
	e, src, ok := c.reg.commandTarget(cmd.Entity)
	if !ok {
		return fail(CodeUnavailable, errf(CodeUnavailable, "%s is not known", cmd.Entity))
	}
	ev.Tier = e.Tier
	if r.Origin == OriginAgent && r.Identity == "" {
		// The agent's commands are always prepared and approved for one
		// device; without its identity there is nothing to hold the
		// command to.
		return fail(CodeUnavailable, errf(CodeUnavailable, "%s: the command does not name the device it was approved for", e.ID))
	}
	if r.Identity != "" && e.Identity != r.Identity {
		return fail(CodeUnavailable, errf(CodeUnavailable, "%s now refers to a different device than the one approved", e.ID))
	}
	if !e.Available {
		return fail(CodeUnavailable, errf(CodeUnavailable, "%s is unavailable", e.ID))
	}
	if !e.Controllable || src == nil {
		return fail(CodeNotControllable, errf(CodeNotControllable, "%s cannot be controlled", e.ID))
	}
	cmd, err := resolveToggle(e, cmd)
	if err == nil {
		err = validateCommand(e, cmd)
	}
	if err != nil {
		return fail(CodeInvalid, err)
	}
	ev.Action = cmd.Action

	disarm := cmd.Action == ActionDisarm
	arm := cmd.Action == ActionArm
	if disarm && !tap {
		// A code typed into a chat would be kept in the transcript.
		return fail(CodeDenied, errf(CodeDenied, "disarm is only possible from a device, with the code"))
	}
	// Refusals that need no token: nothing is spent.
	if disarm && c.codes.locked(e.ID, now) {
		ev.Result = "code_lockout"
		return fail(CodeRateLimited, errf(CodeRateLimited, "%s: too many wrong codes", e.ID))
	}
	if (disarm || arm && !r.Code.IsZero()) && c.codes.running(e.ID) {
		return fail(CodeRateLimited, errf(CodeRateLimited, "%s: a command with a code is already running", e.ID))
	}
	// coded: the code is used, which only a token issued by a needs
	// "code" step allows (command_code.go).
	coded := false
	var binding string
	if tap && (e.Tier != TierDirect || cmd.Action == ActionUnlock || disarm || arm) {
		binding, err = bindingOf(r.Conn, e.Identity, cmd)
		if err != nil {
			return fail(CodeInvalid, err)
		}
		kind, valid := c.tokens.consume(r.ConfirmToken.Reveal(), binding, now)
		switch {
		case disarm:
			if !valid || kind != NeedsCode || r.Code.IsZero() {
				return c.ask(ev, r.Conn, binding, NeedsCode, promptFor(e, cmd.Action), now)
			}
			coded = true
		case arm && valid && kind == NeedsCode:
			if r.Code.IsZero() {
				return c.ask(ev, r.Conn, binding, NeedsCode, codePrompt(e, ActionArm), now)
			}
			coded = true
		case !valid || kind != NeedsConfirm:
			return c.ask(ev, r.Conn, binding, NeedsConfirm, promptFor(e, cmd.Action), now)
		}
		// A confirmed arm (confirm-step token) runs without a code, even
		// when the request carries one.
	}
	if coded {
		reserved, why := c.codes.begin(e.ID, now)
		if why != "" {
			if why == codeLocked {
				ev.Result = "code_lockout"
				return fail(CodeRateLimited, errf(CodeRateLimited, "%s: too many wrong codes", e.ID))
			}
			return fail(CodeRateLimited, errf(CodeRateLimited, "%s: a command with a code is already running", e.ID))
		}
		// end runs exactly once on every exit after begin, a panic in the
		// source included (err is then still nil: the attempt is refunded
		// and the panic goes on). Only a wrong code from Execute keeps the
		// reserved attempt; err holds Execute's result on every path that
		// reaches it, and nil on the rate-limit refusal below.
		defer func() { c.codes.end(e.ID, reserved, err != nil && errors.Is(err, ErrWrongCode), c.now()) }()
	}
	if r.Admit != nil {
		if aerr := r.Admit(); aerr != nil {
			// An *Error keeps its code (not_shown for a grant taken back
			// since the shown set was computed); anything else is a limit.
			var coded *Error
			if errors.As(aerr, &coded) {
				ev.Result = "admit_" + coded.Code
				return fail(coded.Code, aerr)
			}
			ev.Result = "principal_rate_limited"
			return fail(CodeRateLimited, errf(CodeRateLimited, "%s: %v", e.ID, aerr))
		}
	}
	limits := c.limits
	if r.MemberLimits {
		limits = c.memberLimits
	}
	if !limits.allow(e.ID, c.reg.Policy().Rate(), now) {
		return fail(CodeRateLimited, errf(CodeRateLimited, "%s: command rate limit", e.ID))
	}

	execCtx := ctx
	if coded {
		execCtx = withCode(ctx, r.Code)
	}
	err = src.Execute(execCtx, e, cmd)
	if err != nil {
		if timedOut(execCtx, err) {
			return c.noAnswer(ev, tap, cmd.Action, coded, err)
		}
		if coded {
			return c.codeFailed(ev, tap, cmd.Action, err)
		}
		if arm && errors.Is(err, ErrCodeRequired) {
			return c.armNeedsCode(ev, r, e, binding, now)
		}
		return fail(CodeOf(err), err)
	}
	if coded && disarm {
		// Only a disarm proves the code: a panel may accept any code on
		// arm, so an arm never clears the wrong-code count.
		c.codes.reset(e.ID)
	}
	ev.Result = "ok"
	c.record(ev)
	return Result{OK: true}
}

// ForgetConn drops the confirmation tokens issued to a connection. Call it
// when the connection closes: its tokens can never be used again, and they
// would otherwise hold places in the store until they expire.
func (c *Commander) ForgetConn(conn string) {
	c.tokens.forget(conn)
}

// Confirmations is how many unexpired confirmation tokens conn holds (for
// status and for checking that a closed connection holds none).
func (c *Commander) Confirmations(conn string) int {
	return c.tokens.countConn(conn, c.now())
}

// fail builds a failed Result and records it. ev.Result, when already set,
// is kept (it is more specific than the code).
func (c *Commander) fail(ev AuditEvent, tap bool, code string, detail error) Result {
	text := detail.Error()
	if ev.Result == "" {
		ev.Result = code
	}
	ev.Detail = text
	c.record(ev)
	res := Result{Code: code, Error: genericMessage(code), Internal: errors.New(text)}
	var e *Error
	if !tap && errors.As(detail, &e) {
		res.Error = e.Msg // the agent gets the source's own words (never for disarm: the agent cannot disarm)
	}
	return res
}

func (c *Commander) record(ev AuditEvent) {
	if c.audit != nil {
		c.audit(ev)
	}
}

// bindingOf is the canonical form a token is bound to: connection, the
// identity of the device behind the id, entity, resolved action and value.
// encoding/json sorts map keys, so equal values give equal bindings.
func bindingOf(conn, identity string, cmd Command) (string, error) {
	b, err := json.Marshal([]any{conn, identity, cmd.Entity, cmd.Action, cmd.Value})
	return string(b), err
}
