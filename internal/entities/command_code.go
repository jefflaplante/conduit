package entities

import (
	"context"
	"errors"
	"time"
)

// Alarm codes in Commander.Do (contract v1.2).
//
//   - Every token records the step that issued it (NeedsConfirm or
//     NeedsCode). A code is used only with a token from a needs "code" step
//     for the same connection, device, entity, action and value; a code
//     sent with a confirm-step token, or with no token, is ignored (arm runs
//     as a plain confirmed arm) or asked for again (disarm).
//   - disarm (taps only) always answers needs "code" first.
//   - arm asks for a confirmation like every locked-tier command and
//     executes without a code. When the source answers ErrCodeRequired
//     (the panel needs a code to arm), a tap gets needs "code" with a
//     fresh code-step token, and the re-sent request executes with the
//     code. The agent is refused: only a person can type a code.
//   - At most one coded execution per entity runs at a time (others are
//     rate_limited), and each reserves an attempt in the wrong-code count
//     before it runs, given back unless the code was wrong (codeGuard). 5
//     wrong codes in 10 minutes lock every coded command to that entity
//     out for 5 minutes; a plain arm still executes, and an arm that turns
//     out to need a code is refused. Only a successful disarm clears the
//     count: a panel may accept any code on arm.
//   - The outcome of a coded execution is reported with a fixed text per
//     outcome, never the source's: it could echo the code.

// ErrTimeout is what a source returns (directly or wrapped) when the
// device or its service did not answer in time: the command may still
// have been carried out. The commander reports it, and an expired context,
// as unavailable with the audit result "timeout_unknown".
var ErrTimeout = &Error{Code: CodeUnavailable, Msg: "no answer in time"}

// noAnswerText is the fixed text for a command whose outcome is unknown.
const noAnswerText = "No answer in time; it may still have gone through."

// timedOut reports whether err means the outcome is unknown: the source's
// ErrTimeout, or the execution context's deadline.
func timedOut(ctx context.Context, err error) bool {
	return errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// noAnswer reports a command that got no answer in time: unavailable for
// the client, "timeout_unknown" in the audit (the device may have acted).
func (c *Commander) noAnswer(ev AuditEvent, tap bool, action string, coded bool, err error) Result {
	ev.Result = "timeout_unknown"
	detail := err
	if coded {
		detail = errors.New(action + ": no answer in time")
	}
	res := c.fail(ev, tap, CodeUnavailable, detail)
	res.Error, res.NoAnswer = noAnswerText, true
	return res
}

// ask issues a token for binding and asks the client for a confirmation
// or a code. Issuing is rate-limited per connection.
func (c *Commander) ask(ev AuditEvent, conn, binding, needs, prompt string, now time.Time) Result {
	// needs is also the token's step kind.
	if !c.issues.allow(conn, RateConfig{PerEntityBurst: issueBurst, PerEntityPerMinute: issuePerMinute}, now) {
		return c.fail(ev, true, CodeRateLimited, errors.New("confirmation requests rate-limited for this connection"))
	}
	tok, err := c.tokens.issue(conn, binding, needs, now)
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
// arm with a code). The wrong-code count was settled by codeGuard.end. The
// text is fixed per outcome: a source's own words could echo the code.
func (c *Commander) codeFailed(ev AuditEvent, tap bool, action string, err error) Result {
	if errors.Is(err, ErrWrongCode) {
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
