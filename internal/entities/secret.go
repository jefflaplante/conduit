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
// SecretPlaceholder, however the struct holding it is printed; the value
// is read only through Reveal. It decodes from a JSON string.
type Secret struct {
	v string
}

// NewSecret wraps s.
func NewSecret(s string) Secret { return Secret{v: s} }

// Reveal returns the value. Call it only where the value is used, never
// to log it.
func (s Secret) Reveal() string { return s.v }

// IsZero reports whether the secret is empty.
func (s Secret) IsZero() bool { return s.v == "" }

// Len is the value's length in bytes, for bounds checks.
func (s Secret) Len() int { return len(s.v) }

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
	s.v = ""
	if v != nil {
		s.v = *v
	}
	return nil
}
