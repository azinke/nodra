// Package secret defines explicit secret references and non-printing values.
package secret

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	ErrNotFound    = errors.New("secret not found")
	ErrAccess      = errors.New("secret access denied")
	ErrUnavailable = errors.New("secret provider unavailable")
	ErrInvalid     = errors.New("invalid secret reference or value")
)

// Ref identifies a secret within an explicitly selected scope.
type Ref struct {
	Scope string
	Name  string
}

// Validate rejects empty, ambiguous, or unsafe identifiers.
func (ref Ref) Validate() error {
	if !validIdentifier(ref.Scope) || !validIdentifier(ref.Name) {
		return fmt.Errorf("%w: scope and name must be non-empty identifiers without whitespace, controls, '/', '\\', or '='", ErrInvalid)
	}
	return nil
}

func validIdentifier(value string) bool {
	if value == "" || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, char := range value {
		if unicode.IsControl(char) || unicode.IsSpace(char) || char == '/' || char == '\\' || char == '=' {
			return false
		}
	}
	return true
}

// ValidEnvName reports whether value is a portable environment variable name.
func ValidEnvName(value string) bool {
	if value == "" {
		return false
	}
	for i, char := range value {
		if i == 0 {
			if char != '_' && (char < 'A' || char > 'Z') && (char < 'a' || char > 'z') {
				return false
			}
			continue
		}
		if char != '_' && (char < 'A' || char > 'Z') && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

// Value stores a secret without exposing it through standard formatting or
// serialization. Reveal makes an explicit defensive copy for controlled use.
type Value struct {
	bytes []byte
}

// NewValue copies bytes into a non-printing secret value.
func NewValue(bytes []byte) (Value, error) {
	if len(bytes) == 0 {
		return Value{}, fmt.Errorf("%w: secret value must not be empty", ErrInvalid)
	}
	return Value{bytes: append([]byte(nil), bytes...)}, nil
}

// Reveal returns a copy of the secret bytes.
func (value Value) Reveal() []byte {
	return append([]byte(nil), value.bytes...)
}

func (Value) String() string   { return "[REDACTED]" }
func (Value) GoString() string { return "[REDACTED]" }
func (Value) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte("[REDACTED]"))
}
func (Value) MarshalJSON() ([]byte, error) { return json.Marshal("[REDACTED]") }
func (Value) MarshalText() ([]byte, error) { return []byte("[REDACTED]"), nil }

// Provider resolves only explicitly requested references.
type Provider interface {
	Resolve(context.Context, Ref) (Value, error)
}

// Store provides the keyring management operations used by the CLI.
type Store interface {
	Provider
	Set(context.Context, Ref, Value) error
	Remove(context.Context, Ref) error
}
