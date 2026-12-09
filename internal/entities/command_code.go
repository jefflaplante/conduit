package entities

import (
	"errors"
	"time"
)

// Alarm codes in Commander.Do (contract v1.2).
//
//   - disarm (taps only) always asks for a code: needs "code", then the
//     code executes with the token.
//   - arm asks for a confirmation like every locked-tier command and
//     executes without a code. When the source answers ErrCodeRequired
//     (the panel needs a code to arm), a tap gets needs "code" with a
//     fresh token bound to the same connection, device, entity, action and
//     value, and the re-sent request executes with the code. The agent is
//     refused: only a person can type a code.
//   - A wrong code (ErrWrongCode) on a coded execution counts toward one
//     per-entity lockout (codeGuard), shared by disarm and arm. While it
//     runs both are refused, but a plain arm without a code still executes:
//     only when that arm turns out to need a code is it refused too.
//   - The outcome of a coded execution is reported with a fixed text per
//     outcome, never the source's: it could echo the code.

// ask issues a token for binding and asks the client for a confirmation
// or a code. Issuing is rate-limited per connection.
func (c *Commander) ask(ev AuditEvent, conn, binding, needs, prompt string, now time.Time) Result {
	if !c.issues.allow(conn, RateConfig{PerEntityBurst: issueBurst, PerEntityPerMinute: issuePerMinute}, now) {
		return c.fail(ev, true, CodeRateLimited, errors.New("confirmation requests rate-limited for this connection"))
	}
	tok, err := c.tokens.issue(conn, binding, now)
	if err != nil {
		return c.fail(ev, true, CodeFailed, err)
	}
	ev.Result = "needs_confirm"
	if needs == NeedsCode {
		ev.Result = "needs_code"
	}
	c.record(ev)
	return Result{Needs: needs, Prompt: prompt, ConfirmToken: tok}
}

// armNeedsCode answers an arm the source refused for want of a code. A tap
// is asked for the code (unless the entity is locked out by wrong codes);
// the agent is told the user must arm it from the app.
func (c *Commander) armNeedsCode(ev AuditEvent, r Request, e Entity, binding string, now time.Time) Result {
	if r.Origin != OriginTap {
		return c.fail(ev, false, CodeDenied, errf(CodeDenied,
			"%s needs a code to arm, and only a person can enter one: ask the user to arm it from the app", target(e)))
	}
	if c.codes.locked(e.ID, now) {
		ev.Result = "code_lockout"
		return c.fail(ev, true, CodeRateLimited, errf(CodeRateLimited, "%s: needs a code to arm, and too many wrong codes", e.ID))
	}
	return c.ask(ev, r.Conn, binding, NeedsCode, codePrompt(e, ActionArm), now)
}

// codeFailed reports a failed execution that carried a code (disarm, or
// arm with a code). A wrong code counts toward the lockout. The text is
// fixed per outcome: a source's own words could echo the code.
func (c *Commander) codeFailed(ev AuditEvent, tap bool, id, action string, err error, now time.Time) Result {
	if errors.Is(err, ErrWrongCode) {
		c.codes.fail(id, now)
		ev.Result = "wrong_code"
		return c.fail(ev, tap, CodeDenied, errors.New(action+": the alarm rejected the code"))
	}
	code := CodeOf(err)
	return c.fail(ev, tap, code, errors.New(action+": the source reported "+code))
}

// codePrompt asks for the code for action, written from the registry's
// name and id only.
func codePrompt(e Entity, action string) string {
	return "Enter the code to " + action + " " + target(e)
}
