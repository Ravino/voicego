package config

import (
	"errors"
	"strings"
)

// ErrConfigInvalid is the sentinel error returned for every invalid
// configuration. Use errors.Is(err, ErrConfigInvalid) to test for
// validation failure; use errors.As(err, &cfgErr) to inspect the per-field
// FieldError slice.
var ErrConfigInvalid = errors.New("config: invalid configuration")

// FieldError pinpoints one validation failure at a specific TOML field path.
// Path uses the dotted/bracketed TOML location, e.g. "defaults.engine" or
// "include.speech[2].path".
type FieldError struct {
	// Path is the TOML field path the failure refers to.
	Path string
	// Msg is the human-readable failure description.
	Msg string
}

// Error implements error. Format: "<path>: <msg>".
func (e FieldError) Error() string {
	if e.Path == "" {
		return e.Msg
	}
	return e.Path + ": " + e.Msg
}

// ConfigError aggregates every FieldError discovered during Validate. The
// validator never returns on the first failure; callers see every problem
// at once so operators can fix them in one pass.
//
// ConfigError wraps ErrConfigInvalid so errors.Is(err, ErrConfigInvalid)
// succeeds for any *ConfigError. errors.As targets *ConfigError to inspect
// the Fields slice.
type ConfigError struct {
	// Fields is the ordered list of FieldErrors discovered by Validate. The
	// order matches discovery order: first server, then defaults, then
	// includes, then registry-membership checks.
	Fields []FieldError
}

// Error implements error. Produces "config: invalid configuration (N issues):
// <path1>: <msg1>; <path2>: <msg2>; ...".
func (e *ConfigError) Error() string {
	if e == nil || len(e.Fields) == 0 {
		return ErrConfigInvalid.Error()
	}
	var b strings.Builder
	b.WriteString(ErrConfigInvalid.Error())
	if len(e.Fields) == 1 {
		b.WriteString(": ")
		b.WriteString(e.Fields[0].Error())
		return b.String()
	}
	b.WriteString(" (")
	// Use a simple integer-to-string to keep the package globals-free
	// (no fmt.Sprintf detour just to format an int).
	b.WriteString(itoa(len(e.Fields)))
	b.WriteString(" issues): ")
	for i, f := range e.Fields {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(f.Error())
	}
	return b.String()
}

// Unwrap returns ErrConfigInvalid so errors.Is(err, ErrConfigInvalid) holds
// for any *ConfigError.
func (e *ConfigError) Unwrap() error { return ErrConfigInvalid }

// add appends a FieldError to the aggregate.
func (e *ConfigError) add(path, msg string) {
	e.Fields = append(e.Fields, FieldError{Path: path, Msg: msg})
}

// asError returns e as a regular error, or nil if no fields were
// accumulated. Validate's last line is `return errs.asError()`.
func (e *ConfigError) asError() error {
	if e == nil || len(e.Fields) == 0 {
		return nil
	}
	return e
}

// itoa formats a small non-negative int without pulling in fmt.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
