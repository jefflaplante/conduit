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
// returns an *Error to pick the result code; any other error is reported as
// "failed".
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
// only on that context; the commander never stores it.
func withCode(ctx context.Context, code string) context.Context {
	return context.WithValue(ctx, codeKey{}, code)
}

// CodeFromContext returns the user-entered code for the command being
// executed (alarm disarm). Sources must not log or return it.
func CodeFromContext(ctx context.Context) (string, bool) {
	c, ok := ctx.Value(codeKey{}).(string)
	return c, ok && c != ""
}
