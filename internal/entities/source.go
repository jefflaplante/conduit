package entities

import (
	"context"
	"errors"
	"fmt"
)

// Source owns a set of entities and carries commands for them. Each source
// holds its own transport: the zigbee2mqtt source publishes through an
// injected Publisher, a Home Assistant source would hold a service-call
// client. The registry and the commander never see the transport.
//
// Execute is only called by the Commander, after the command has been
// checked against the entity's capabilities, the policy and the rate
// limits, and with toggle already resolved to turn_on or turn_off. A source
// returns an *Error to pick the result code (ErrWrongCode for a rejected
// alarm code); any other error is reported as "failed" with generic text.
//
// Execute must refuse with CodeUnavailable when the id no longer refers to
// the device e.Identity names: the registry may have changed between the
// commander's checks and the call.
type Source interface {
	Name() string
	Execute(ctx context.Context, e Entity, c Command) error
}

// Publisher sends one MQTT message. The caller guarantees it is published
// with retain=false (a retained command would replay on every reconnect).
type Publisher interface {
	Publish(ctx context.Context, topic string, payload []byte) error
}

// MQTTPublish is a compiled command for an MQTT transport.
type MQTTPublish struct {
	Topic   string
	Payload []byte
}

// Result codes from the wire contract.
const (
	CodeNotShown        = "not_shown"
	CodeDenied          = "denied"
	CodeRateLimited     = "rate_limited"
	CodeUnavailable     = "unavailable"
	CodeNotControllable = "not_controllable"
	CodeInvalid         = "invalid"
	CodeFailed          = "failed"
)

// Error is a command error that carries its contract result code.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// ErrWrongCode is what a source returns (directly or wrapped) when the
// alarm rejected the code. It reaches the client as "denied"; the
// commander counts it (for disarm and for an arm with a code) and, after
// repeated failures, locks out every coded command to that entity.
var ErrWrongCode = &Error{Code: CodeDenied, Msg: "wrong code"}

// ErrCodeRequired is what a source returns (directly or wrapped) when the
// device refused an action because it needs a code that was not given
// (an alarm panel that requires a code to arm). For a tap's arm the
// commander asks for the code (needs "code") and executes again with it;
// for the agent's arm it is a refusal (only a person can enter a code);
// after any other action it reaches the client as "invalid".
var ErrCodeRequired = &Error{Code: CodeInvalid, Msg: "a code is required"}

// CodeOf returns the contract code for err: the code of an *Error in its
// chain, or "failed".
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return CodeFailed
}

type codeKey struct{}

// withCode puts an alarm code on the context for one Execute call. It lives
// only on that context, as a Secret, so printing the context (its String
// method shows values through their own String) shows the placeholder; the
// commander never stores it.
func withCode(ctx context.Context, code Secret) context.Context {
	return context.WithValue(ctx, codeKey{}, code)
}

// CodeFromContext returns the user-entered code for the command being
// executed (alarm disarm). Sources call Reveal only where the code is
// used, and must not log or return it.
func CodeFromContext(ctx context.Context) (Secret, bool) {
	c, ok := ctx.Value(codeKey{}).(Secret)
	return c, ok && !c.IsZero()
}
