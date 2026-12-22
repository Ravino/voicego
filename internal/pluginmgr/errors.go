package pluginmgr

import (
	"fmt"

	"voicego/internal/configedit"
)

func errf(code int, op, format string, args ...any) *configedit.Error {
	return &configedit.Error{Code: code, Op: "plugin " + op, Msg: fmt.Sprintf(format, args...)}
}

func wrapErr(code int, op string, err error, format string, args ...any) *configedit.Error {
	msg := ""
	if format != "" {
		msg = fmt.Sprintf(format, args...)
	}
	return &configedit.Error{Code: code, Op: "plugin " + op, Msg: msg, Err: err}
}

func usagef(format string, args ...any) error {
	return errf(configedit.ExitUsage, "usage", format, args...)
}

func validationf(format string, args ...any) error {
	return errf(configedit.ExitValidation, "verify", format, args...)
}

func runtimef(format string, args ...any) error {
	return errf(configedit.ExitRuntime, "precondition", format, args...)
}

func conflictf(format string, args ...any) error {
	return errf(configedit.ExitConflict, "conflict", format, args...)
}

func operationalf(format string, args ...any) error {
	return errf(configedit.ExitOperational, "io", format, args...)
}

// ExitCode maps an error to the unified CLI exit code.
func ExitCode(err error) int {
	if err == nil {
		return configedit.ExitOK
	}
	return configedit.ExitCode(err)
}

// IsCode reports whether err carries the unified exit code code.
func IsCode(err error, code int) bool {
	return configedit.IsCode(err, code)
}
