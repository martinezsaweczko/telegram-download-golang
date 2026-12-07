package config

import (
	"fmt"
	"log/slog"
)

// redacted replaces a set secret in every textual form.
const redacted = "[REDACTED]"

// Secret holds a sensitive value (a DSN, a key). Every way of printing it,
// through fmt, slog, encoding/json or encoding.TextMarshaler, yields
// "[REDACTED]" (or "" when unset), so a Config can be logged or dumped by
// mistake without leaking it. Call Reveal or Bytes only where the value is
// used.
type Secret struct {
	v string
}

// NewSecret wraps v.
func NewSecret(v string) Secret { return Secret{v: v} }

// Reveal returns the secret value.
func (s Secret) Reveal() string { return s.v }

// Bytes returns a copy of the secret value, or nil when unset.
func (s Secret) Bytes() []byte {
	if s.v == "" {
		return nil
	}
	return []byte(s.v)
}

// IsSet reports whether the secret holds a non-empty value.
func (s Secret) IsSet() bool { return s.v != "" }

// String implements fmt.Stringer without revealing the value.
func (s Secret) String() string {
	if s.v == "" {
		return ""
	}
	return redacted
}

// Format implements fmt.Formatter, so every verb (including %x and %#v)
// prints the redacted form.
func (s Secret) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(s.String()))
}

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalText implements encoding.TextMarshaler (also used by encoding/json).
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }
