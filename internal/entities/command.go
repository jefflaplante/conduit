package entities

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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
	// enforces controllability, validity, rate limits and the disarm code.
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

// Request is one command attempt.
type Request struct {
	Origin Origin
	// Conn identifies the client connection; confirmation tokens are bound
	// to it. Opaque to the commander.
	Conn string
	// Shown reports whether the entity is on a scene this client is shown.
	// Required for OriginTap (nil means nothing is shown); ignored for
	// OriginAgent.
	Shown        func(id string) bool
	Command      Command
	ConfirmToken string
	// Code is the alarm code for disarm. Used for that one execution only.
	Code string
}

// Result is the outcome, shaped like the contract's entity_result.
type Result struct {
	OK           bool
	Code         string // contract code when !OK and Needs == ""
	Error        string
	Needs        string // "", NeedsConfirm or NeedsCode
	Prompt       string
	ConfirmToken string
}

// AuditEvent records one decision. It never carries command values, so an
// alarm code cannot reach it.
type AuditEvent struct {
	Time   time.Time
	Entity string
	Domain string
	Action string
	Origin Origin
	Tier   Tier
	// Result is "ok", "needs_confirm", "needs_code" or a contract code.
	Result string
}

// CommanderOptions configures a Commander.
type CommanderOptions struct {
	Audit func(AuditEvent) // nil: no audit
	Now   func() time.Time // nil: time.Now
}

// Commander is the single entry point for entity commands, from a client
// tap or from the agent.
type Commander struct {
	reg    *Registry
	audit  func(AuditEvent)
	now    func() time.Time
	tokens tokenStore
	limits *limiter
}

// NewCommander returns a Commander over reg.
func NewCommander(reg *Registry, opts CommanderOptions) *Commander {
	c := &Commander{reg: reg, audit: opts.Audit, now: opts.Now, limits: newLimiter()}
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

// Do checks and, when everything passes, executes a command. For a tap the
// checks run in this order: entity known and available (unavailable),
// shown to this client (not_shown), controllable (not_controllable), action
// and value valid (invalid), rate limits (rate_limited), then confirmation.
// Confirmation applies to every confirm- and locked-tier command, to
// unlock, and to disarm, which also needs a code; without a valid token
// (and code) the result asks for them with a fresh token.
func (c *Commander) Do(ctx context.Context, r Request) Result {
	cmd := r.Command
	now := c.now()
	ev := AuditEvent{Time: now, Entity: cmd.Entity, Domain: DomainOf(cmd.Entity), Action: cmd.Action, Origin: r.Origin}
	fail := func(code, msg string) Result {
		ev.Result = code
		c.record(ev)
		return Result{Code: code, Error: msg}
	}
	if !ValidID(cmd.Entity) {
		ev.Entity, ev.Domain = clipForError(cmd.Entity), ""
		return fail(CodeInvalid, "invalid entity id")
	}
	e, src, ok := c.reg.commandTarget(cmd.Entity)
	if !ok {
		return fail(CodeUnavailable, cmd.Entity+" is not known")
	}
	ev.Tier = e.Tier
	if !e.Available {
		return fail(CodeUnavailable, displayName(e)+" is unavailable")
	}
	if r.Origin == OriginTap && (r.Shown == nil || !r.Shown(e.ID)) {
		return fail(CodeNotShown, e.ID+" is not shown to this client")
	}
	if !e.Controllable || src == nil {
		return fail(CodeNotControllable, displayName(e)+" cannot be controlled")
	}
	cmd, err := resolveToggle(e, cmd)
	if err == nil {
		err = validateCommand(e, cmd)
	}
	if err != nil {
		return fail(CodeInvalid, err.Error())
	}
	ev.Action = cmd.Action
	if !c.limits.allow(e.ID, c.reg.Policy().Rate(), now) {
		return fail(CodeRateLimited, "too many commands; try again shortly")
	}

	needsCode := cmd.Action == ActionDisarm
	if r.Origin == OriginTap && (e.Tier != TierDirect || cmd.Action == ActionUnlock || needsCode) {
		binding, err := bindingOf(r.Conn, cmd)
		if err != nil {
			return fail(CodeInvalid, "value cannot be encoded")
		}
		valid := c.tokens.consume(r.ConfirmToken, binding, now)
		if !valid || needsCode && r.Code == "" {
			tok, err := c.tokens.issue(binding, now)
			if err != nil {
				return fail(CodeFailed, "could not issue a confirmation")
			}
			res := Result{Needs: NeedsConfirm, Prompt: promptFor(e, cmd.Action), ConfirmToken: tok}
			ev.Result = "needs_confirm"
			if needsCode {
				res.Needs, ev.Result = NeedsCode, "needs_code"
			}
			c.record(ev)
			return res
		}
	}
	if needsCode && r.Code == "" { // agent path
		ev.Result = "needs_code"
		c.record(ev)
		return Result{Code: CodeInvalid, Needs: NeedsCode, Error: "disarm needs the alarm code"}
	}

	execCtx := ctx
	if needsCode {
		execCtx = withCode(ctx, r.Code)
	}
	if err := src.Execute(execCtx, e, cmd); err != nil {
		msg := err.Error()
		if r.Code != "" && strings.Contains(msg, r.Code) {
			msg = "the command failed" // never echo a code a source leaked
		}
		return fail(CodeOf(err), msg)
	}
	ev.Result = "ok"
	c.record(ev)
	return Result{OK: true}
}

func (c *Commander) record(ev AuditEvent) {
	if c.audit != nil {
		c.audit(ev)
	}
}

// bindingOf is the canonical form a token is bound to. encoding/json sorts
// map keys, so equal values give equal bindings.
func bindingOf(conn string, cmd Command) (string, error) {
	b, err := json.Marshal([]any{conn, cmd.Entity, cmd.Action, cmd.Value})
	return string(b), err
}

var verbs = map[string]string{
	ActionTurnOn: "Turn on", ActionTurnOff: "Turn off", ActionSet: "Change",
	ActionOpen: "Open", ActionClose: "Close", ActionStop: "Stop",
	ActionLock: "Lock", ActionUnlock: "Unlock", ActionArm: "Arm", ActionDisarm: "Disarm",
}

// promptFor is built only from the registry's name and a fixed verb, so a
// scene label can never put words in a confirmation.
func promptFor(e Entity, action string) string {
	if action == ActionDisarm {
		return "Enter the code to disarm " + displayName(e)
	}
	return verbs[action] + " " + displayName(e) + "?"
}

func displayName(e Entity) string {
	if e.Name != "" {
		return e.Name
	}
	return e.ID
}

// Describe validates cmd against the current registry and returns a
// one-line description for an approval prompt, with the entity's tier. It
// does not execute, rate-limit or audit. toggle is described as the
// explicit action it would resolve to now.
func (c *Commander) Describe(cmd Command) (string, Tier, error) {
	if !ValidID(cmd.Entity) {
		return "", "", errf(CodeInvalid, "invalid entity id")
	}
	e, ok := c.reg.Get(cmd.Entity)
	if !ok {
		return "", "", errf(CodeUnavailable, "%s is not known", cmd.Entity)
	}
	if !e.Controllable {
		return "", e.Tier, errf(CodeNotControllable, "%s cannot be controlled", displayName(e))
	}
	cmd, err := resolveToggle(e, cmd)
	if err == nil {
		err = validateCommand(e, cmd)
	}
	if err != nil {
		return "", e.Tier, err
	}
	s := fmt.Sprintf("%s %s (%s)", verbs[cmd.Action], displayName(e), e.ID)
	if len(cmd.Value) > 0 {
		keys := make([]string, 0, len(cmd.Value))
		for k := range cmd.Value {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			v := cmd.Value[k]
			if f, ok := toFloat(v); ok {
				v = shortNumber(f)
			}
			parts[i] = fmt.Sprintf("%s %v", k, v)
		}
		s += ", " + strings.Join(parts, ", ")
	}
	return s, e.Tier, nil
}
