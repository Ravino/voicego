// Package ctlrt is the ctl-facing wrapper around runtime.json verification and
// the reload protocol (ADR-0017 report §7.6): read schema 1 safely, verify
// daemon process identity before ever sending SIGHUP, refuse to signal on any
// mismatch, support an injectable signaler and fake procfs for tests, and wait
// for a new runtime generation (or return immediately with --no-wait).
package ctlrt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/runtime"
)

// Re-exported runtime schema types keep callers on one import for ctlrw needs.
type (
	RuntimeFile  = runtime.RuntimeFile
	ReloadRecord = runtime.ReloadRecord
	Diagnostic   = runtime.Diagnostic
	EngineState  = runtime.EngineRuntime
)

// DefaultWait is the default reload wait budget (--wait, report §7.6).
const DefaultWait = 10 * time.Second

// Signaler abstracts SIGHUP delivery so tests can observe and inject failures
// without touching real processes.
type Signaler interface {
	Signal(pid int, sig syscall.Signal) error
}

// OSShm is the production Signaler using syscall.Kill directly (never
// systemctl, pkill or killall).
type OSShm struct{}

// Signal delivers sig to pid via syscall.Kill.
func (OSShm) Signal(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

// Error is a structured ctlrt failure with a unified ctl exit code.
type Error struct {
	Code int
	Op   string
	Msg  string
	Err  error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	s := "ctlrt"
	if e.Op != "" {
		s += " " + e.Op
	}
	if e.Msg != "" {
		s += ": " + e.Msg
	}
	if e.Err != nil {
		if e.Msg != "" {
			s += ": " + e.Err.Error()
		} else {
			s += ": " + e.Err.Error()
		}
	}
	return s
}

// Unwrap exposes the wrapped error.
func (e *Error) Unwrap() error { return e.Err }

// ExitCode returns err's unified exit code (0 nil, 1 unstructured, or the
// structured Error code).
func ExitCode(err error) int {
	if err == nil {
		return configedit.ExitOK
	}
	var ce *Error
	if errors.As(err, &ce) && ce.Code != 0 {
		return ce.Code
	}
	return configedit.ExitOperational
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

// State is the result of reading runtime.json and checking process identity
// without signaling (used by ctl status/show).
type State struct {
	Path       string
	Runtime    *RuntimeFile
	ReadErr    error
	ProcessErr error
	// Verified is true only when the file is valid and the live process
	// identity matches it.
	Verified bool
	// Stale is true when a readable runtime.json does not describe the live
	// process (stale pid, boot/exe/starttime/uid mismatch).
	Stale bool
	// Present is true when a readable valid schema-1 runtime file exists.
	Present bool
}

// Reason returns a short operator-facing explanation of why State is not
// verified, or "" when verified.
func (s State) Reason() string {
	if s.Verified {
		return ""
	}
	if s.ReadErr != nil {
		return s.ReadErr.Error()
	}
	if s.ProcessErr != nil {
		return s.ProcessErr.Error()
	}
	return "runtime state unavailable"
}

// ReadState reads runtime.json safely and verifies the recorded daemon process
// against procRoot (normally /proc). It never signals.
func ReadState(path string, euid int, procRoot string) State {
	st := State{Path: path}
	if euid < 0 {
		euid = os.Geteuid()
	}
	rt, err := runtime.ReadVerified(path, euid)
	if err != nil {
		st.ReadErr = err
		return st
	}
	st.Runtime = rt
	st.Present = true
	if perr := runtime.VerifyProcessAt(rt, euid, procRoot); perr != nil {
		st.ProcessErr = perr
		st.Stale = true
		return st
	}
	st.Verified = true
	return st
}

// SameConfigPath reports whether two config paths name the same file after
// cleaning absolute paths and resolving symlinks when possible.
func SameConfigPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca := canonicalPath(a)
	cb := canonicalPath(b)
	return ca != "" && ca == cb
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	abs = filepath.Clean(abs)
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		if rabs, err := filepath.Abs(r); err == nil {
			abs = filepath.Clean(rabs)
		} else {
			abs = filepath.Clean(r)
		}
	}
	return abs
}

// ReloadOptions controls verified SIGHUP delivery and optional outcome wait.
type ReloadOptions struct {
	// RuntimePath is runtime.json (required).
	RuntimePath string
	// TargetConfigPath is the config root the operator targeted. It must match
	// runtime.json config_path; a mismatch is a state conflict (exit 5) and no
	// signal is sent.
	TargetConfigPath string
	// EUID defaults to os.Geteuid when < 0.
	EUID int
	// ProcRoot defaults to /proc.
	ProcRoot string
	// Signaler defaults to OSShm.
	Signaler Signaler
	// SelfPID defaults to os.Getpid when 0; signaling self is refused.
	SelfPID int
	// Wait is the --wait budget (default DefaultWait).
	Wait time.Duration
	// NoWait sends SIGHUP only and returns without waiting for outcome.
	NoWait bool
	// PollInterval is reserved for tests; WaitReload polls every 50ms.
	PollInterval time.Duration
}

// ReloadRequested is the synthetic outcome for --no-wait.
const ReloadRequested = "requested"

// ReloadResult reports a verified reload attempt.
type ReloadResult struct {
	RuntimePath    string        `json:"runtime_path"`
	PID            int           `json:"pid"`
	Exe            string        `json:"exe,omitempty"`
	BaselineGen    uint64        `json:"baseline_generation"`
	BaselineDigest string        `json:"baseline_digest,omitempty"`
	ConfigPath     string        `json:"config_path,omitempty"`
	RequestedAt    time.Time     `json:"requested_at"`
	Waited         bool          `json:"waited"`
	Outcome        string        `json:"outcome"`
	Record         *ReloadRecord `json:"record,omitempty"`
}

// ExitCode maps the reload outcome to the unified ctl exit code: accepted /
// accepted_with_warnings / requested → 0, rejected or unknown → 3.
func (r *ReloadResult) ExitCode() int {
	if r == nil {
		return configedit.ExitOperational
	}
	if !r.Waited || r.Outcome == ReloadRequested {
		return configedit.ExitOK
	}
	switch r.Outcome {
	case runtime.OutcomeAccepted, runtime.OutcomeAcceptedWithWarnings:
		return configedit.ExitOK
	case runtime.OutcomeRejected:
		return configedit.ExitValidation
	default:
		return configedit.ExitValidation
	}
}

// VerifyReloadTarget performs the checks required before sending SIGHUP:
// read runtime.json safely, verify daemon identity, refuse signaling self, and
// require the live daemon's config_path to equal targetConfigPath. On any
// failure it returns an error with the appropriate exit code and the caller
// must not signal.
func VerifyReloadTarget(opts ReloadOptions) (*RuntimeFile, error) {
	if opts.RuntimePath == "" {
		return nil, errf(configedit.ExitRuntime, "reload", "runtime.json path is unavailable; voicegod does not appear to be running")
	}
	euid := opts.EUID
	if euid < 0 {
		euid = os.Geteuid()
	}
	rt, err := runtime.ReadVerified(opts.RuntimePath, euid)
	if err != nil {
		// Verification failures (missing, unsafe, unreadable, malformed) never
		// signal and map to runtime precondition failure for reload.
		return nil, wrapErr(configedit.ExitRuntime, "reload", err,
			"voicegod is not running or runtime state is unavailable (%s)", opts.RuntimePath)
	}
	if err := runtime.VerifyProcessAt(rt, euid, opts.ProcRoot); err != nil {
		return nil, wrapErr(configedit.ExitRuntime, "reload", err,
			"refusing to signal: daemon identity not verified for pid %d", rt.PID)
	}
	self := opts.SelfPID
	if self == 0 {
		self = os.Getpid()
	}
	if rt.PID == self {
		return nil, errf(configedit.ExitRuntime, "reload", "refusing to signal calling process pid %d", rt.PID)
	}
	if opts.TargetConfigPath != "" && !SameConfigPath(opts.TargetConfigPath, rt.ConfigPath) {
		return nil, errf(configedit.ExitConflict, "reload",
			"running daemon (pid %d) uses config %s, not %s; refusing to signal",
			rt.PID, rt.ConfigPath, opts.TargetConfigPath)
	}
	return rt, nil
}

// Reload verifies the daemon, sends SIGHUP through the configured signaler,
// and (unless NoWait) waits for the daemon to publish a reload record with a
// generation greater than the baseline read before signaling.
//
// It never sends a signal on any verification or config-path mismatch failure.
// A completed reload—including a rejected reload—is returned in ReloadResult
// with a nil error; orchestration failures return *Error mapped to exit 4/5.
func Reload(ctx context.Context, opts ReloadOptions) (*ReloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, wrapErr(configedit.ExitOperational, "reload", err, "context")
	}
	rt, err := VerifyReloadTarget(opts)
	if err != nil {
		return nil, err
	}
	sig := opts.Signaler
	if sig == nil {
		sig = OSShm{}
	}
	requestedAt := time.Now().UTC()
	res := &ReloadResult{
		RuntimePath:    opts.RuntimePath,
		PID:            rt.PID,
		Exe:            rt.Exe,
		BaselineGen:    rt.Generation,
		BaselineDigest: rt.ConfigDigest,
		ConfigPath:     rt.ConfigPath,
		RequestedAt:    requestedAt,
		Outcome:        ReloadRequested,
	}
	if err := sig.Signal(rt.PID, syscall.SIGHUP); err != nil {
		return nil, wrapErr(configedit.ExitRuntime, "reload", err, "send SIGHUP to pid %d", rt.PID)
	}
	if opts.NoWait {
		return res, nil
	}
	wait := opts.Wait
	if wait <= 0 {
		wait = DefaultWait
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	euid := opts.EUID
	if euid < 0 {
		euid = os.Geteuid()
	}
	rec, werr := runtime.WaitReloadWithEUID(waitCtx, opts.RuntimePath, rt.Generation, requestedAt, euid)
	if werr != nil {
		if ctx.Err() != nil {
			return nil, wrapErr(configedit.ExitOperational, "reload", werr, "reload wait cancelled")
		}
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return nil, wrapErr(configedit.ExitRuntime, "reload", werr,
				"reload wait timed out after %s; daemon pid %d may be busy or hung", wait, rt.PID)
		}
		return nil, wrapErr(configedit.ExitRuntime, "reload", werr,
			"waiting for reload outcome from pid %d", rt.PID)
	}
	res.Waited = true
	res.Record = rec
	if rec != nil {
		res.Outcome = rec.Outcome
	}
	return res, nil
}

// WaitReload is a thin wrapper over runtime.WaitReloadWithEUID used by tests
// and callers that already sent SIGHUP themselves.
func WaitReload(ctx context.Context, rtPath string, baselineGen uint64, requestedAt time.Time, euid int, wait time.Duration) (*ReloadRecord, error) {
	if wait <= 0 {
		wait = DefaultWait
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return runtime.WaitReloadWithEUID(wctx, rtPath, baselineGen, requestedAt, euid)
}
