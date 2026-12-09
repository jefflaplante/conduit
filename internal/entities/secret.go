package entities

import (
	"encoding/json"
	"fmt"
	"log/slog"
)

// SecretPlaceholder is what every way of printing or encoding a Secret
// yields.
const SecretPlaceholder = "[redacted]"

// Secret holds a value that must never reach a log, an audit record or an
// encoded frame: an alarm code or a confirmation token. Printing it with
// any fmt verb, slog, encoding/json or encoding/text gives
// SecretPlaceholder, and so does printing a struct that holds it in an
// exported field. fmt does not call methods through unexported fields: a
// Secret in an unexported field is printed through reflection, which shows
// only a function pointer (see below), never the value; still, hold it in
// exported fields, or give the holding type its own String and LogValue,
// so it prints as the placeholder. The value is read only through Reveal.
// It decodes from a JSON string.
//
// The value is held inside a closure, not in a string field, so even
// printing through reflection (a Secret inside an unexported field, or a
// context.Context printed with %#v) shows a function pointer, not the
// value.
type Secret struct {
	v func() string
}

// NewSecret wraps s.
func NewSecret(s string) Secret {
	if s == "" {
		return Secret{}
	}
	return Secret{v: func() string { return s }}
}

// Reveal returns the value. Call it only where the value is used, never
// to log it.
func (s Secret) Reveal() string {
	if s.v == nil {
		return ""
	}
	return s.v()
}

// IsZero reports whether the secret is empty.
func (s Secret) IsZero() bool { return s.v == nil }

// Len is the value's length in bytes, for bounds checks.
func (s Secret) Len() int { return len(s.Reveal()) }

func (Secret) String() string   { return SecretPlaceholder }
func (Secret) GoString() string { return SecretPlaceholder }

// Format makes every fmt verb and flag print the placeholder.
func (Secret) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(SecretPlaceholder)) }

func (Secret) MarshalJSON() ([]byte, error) { return json.Marshal(SecretPlaceholder) }
func (Secret) MarshalText() ([]byte, error) { return []byte(SecretPlaceholder), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue(SecretPlaceholder) }

// UnmarshalJSON reads a JSON string (null leaves the secret empty).
func (s *Secret) UnmarshalJSON(b []byte) error {
	var v *string
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("secret must be a string")
	}
	*s = Secret{}
	if v != nil {
		*s = NewSecret(*v)
	}
	return nil
}
