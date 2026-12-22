// Package configedit implements the shared plan/validate/apply transaction
// service for voicego configuration edits (ADR-0017 report §2-§4).
//
// The package is pure Go and depends only on internal/config, internal/lint,
// internal/plugin metadata, internal/tomlspan and the standard library. It
// never links a TTS library or touches the running daemon.
package configedit

import (
	"errors"
	"fmt"
	"strings"
)

// Unified exit codes for the ctl and plugin commands (report §9).
const (
	ExitOK          = 0
	ExitOperational = 1 // IO / internal operational failure
	ExitUsage       = 2 // usage / policy refusal
	ExitValidation  = 3 // validation / schema / verification failure
	ExitRuntime     = 4 // runtime / precondition failure
	ExitConflict    = 5 // state conflict (busy lock, concurrent change, ...)
)

// Error is a structured configedit error carrying its unified exit code.
type Error struct {
	Code        int
	Op          string
	Msg         string
	Err         error
	Paths       []string
	Diagnostics []Diagnostic
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	if e.Op != "" {
		b.WriteString(e.Op)
		b.WriteString(": ")
	}
	if e.Msg != "" {
		b.WriteString(e.Msg)
	} else if e.Err != nil {
		b.WriteString(e.Err.Error())
	}
	if e.Msg != "" && e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	if len(e.Paths) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(e.Paths, ", "))
		b.WriteString("]")
	}
	if b.Len() == 0 {
		return fmt.Sprintf("configedit error (exit %d)", e.Code)
	}
	return b.String()
}

// Unwrap exposes the wrapped error.
func (e *Error) Unwrap() error { return e.Err }

// ExitCode returns the unified exit code for err (0 for nil, ExitOperational
// for an unstructured error).
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var ce *Error
	if errors.As(err, &ce) {
		if ce.Code == 0 {
			return ExitOperational
		}
		return ce.Code
	}
	return ExitOperational
}

func errf(code int, op, format string, args ...any) *Error {
	return &Error{Code: code, Op: op, Msg: fmt.Sprintf(format, args...)}
}

func wrapErr(code int, op string, err error, format string, args ...any) *Error {
	msg := ""
	if format != "" {
		msg = fmt.Sprintf(format, args...)
	}
	return &Error{Code: code, Op: op, Msg: msg, Err: err}
}

// IsCode reports whether err is a structured Error with the given exit code.
func IsCode(err error, code int) bool {
	var ce *Error
	return errors.As(err, &ce) && ce.Code == code
}
