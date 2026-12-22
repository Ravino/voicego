// Package failpoint provides minimal, test-only crash-injection hooks for
// transactional code paths (for example configedit and pluginmgr transaction
// steps, ADR-0017 §11).
//
// Callers place a single cheap call at each step boundary:
//
//	if err := failpoint.Hit("configedit.stage"); err != nil {
//	    return err
//	}
//
// In production no failpoint is armed: Hit returns nil after two cheap checks
// (the in-process hook pointer and an environment variable lookup). Tests arm
// failpoints in one of two ways:
//
//  1. Environment-driven (works across subprocess boundaries): set
//     VOICEGO_TEST_FAILPOINT to a comma-separated list of step names, or "*"
//     for every step. The action is selected by VOICEGO_TEST_FAILPOINT_ACTION:
//     "exit" (default; immediately os.Exit with VOICEGO_TEST_FAILPOINT_EXIT_CODE,
//     default 86 — simulating an abrupt crash with no deferred cleanup),
//     "panic", or "error" (returns ErrTriggered wrapped with the step name).
//     This is the mechanism for "spawn a child helper process killed with _exit
//     at the failpoint, then run the next CLI command and assert recovery".
//  2. In-process: SetHook installs a Hook that is consulted before the
//     environment policy. It can return a test-specific error or panic; it must
//     not call os.Exit if the test expects to continue. Hooks are process-global;
//     tests that use SetHook must not run in parallel with each other.
//
// Step names are owned by the packages that call Hit (for example
// "configedit.stage", "pluginmgr.ACTIVATING"); this package intentionally
// defines no transaction vocabulary.
package failpoint

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	// EnvName selects the active failpoint steps: a comma-separated list of
	// exact names, or "*" for all steps. Unset/empty disables env failpoints.
	EnvName = "VOICEGO_TEST_FAILPOINT"
	// EnvAction selects the env-driven outcome: exit (default), panic, error.
	EnvAction = "VOICEGO_TEST_FAILPOINT_ACTION"
	// EnvExitCode overrides the process exit status for action=exit (default 86).
	EnvExitCode = "VOICEGO_TEST_FAILPOINT_EXIT_CODE"

	// DefaultExitCode is the status used by action=exit when EnvExitCode is
	// unset or invalid.
	DefaultExitCode = 86
)

// ErrTriggered is wrapped by action=error results.
var ErrTriggered = errors.New("failpoint triggered")

// Hook is an in-process failpoint override. Failpoint is called for every Hit
// while the hook is installed; a nil return means "not handled" and Hit then
// consults the environment policy. A non-nil return is returned verbatim from
// Hit (it is not wrapped).
type Hook interface {
	Failpoint(name string) error
}

// HookFunc adapts a function to Hook.
type HookFunc func(name string) error

// Failpoint implements Hook.
func (f HookFunc) Failpoint(name string) error { return f(name) }

var (
	hookMu sync.Mutex
	hook   Hook
)

// SetHook installs h as the process-global hook (nil clears it) and returns a
// function that restores the previous hook. It is intended for tests that drive
// transaction code in-process; tests using it must not run in parallel.
func SetHook(h Hook) (restore func()) {
	hookMu.Lock()
	prev := hook
	hook = h
	hookMu.Unlock()
	return func() {
		hookMu.Lock()
		hook = prev
		hookMu.Unlock()
	}
}

// Hit checks the failpoint named name. It returns nil when no hook or
// environment policy matches. For action=exit it terminates the process
// immediately (os.Exit, no deferred functions); for action=panic it panics; for
// action=error it returns an error wrapping ErrTriggered.
//
// Hit is safe for concurrent use as long as a hook is safe for concurrent use.
func Hit(name string) error {
	hookMu.Lock()
	h := hook
	hookMu.Unlock()
	if h != nil {
		if err := h.Failpoint(name); err != nil {
			return err
		}
	}
	if name == "" {
		return nil
	}
	names := strings.TrimSpace(os.Getenv(EnvName))
	if names == "" || !matches(names, name) {
		return nil
	}
	action := strings.ToLower(strings.TrimSpace(os.Getenv(EnvAction)))
	switch action {
	case "", "exit":
		os.Exit(exitCode())
	case "panic":
		panic(fmt.Sprintf("failpoint %q triggered", name))
	case "error":
		return fmt.Errorf("%w: %s", ErrTriggered, name)
	default:
		return fmt.Errorf("failpoint %q: unknown action %q", name, action)
	}
	return nil
}

func matches(list, name string) bool {
	for _, part := range strings.Split(list, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || p == name {
			return true
		}
	}
	return false
}

func exitCode() int {
	raw := strings.TrimSpace(os.Getenv(EnvExitCode))
	if raw == "" {
		return DefaultExitCode
	}
	code, err := strconv.Atoi(raw)
	if err != nil || code <= 0 || code > 125 {
		return DefaultExitCode
	}
	return code
}
