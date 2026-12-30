package enginehost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Sentinel errors the dispatcher (4.4) branches on to pick the SSIP reply code
// (SPEC_V2 §1.6, §6). They are returned by EnsureReady and friends.
var (
	// ErrEngineDead is returned when a SPEAK targets an engine the supervisor
	// has marked DEAD (restart budget exhausted, SPEC_V2 §6). The dispatcher
	// maps this to the additive v2 wire code 503 ERR ENGINE_DEAD (§1.6, D-V2-5).
	ErrEngineDead = errors.New("engine is dead (restart budget exhausted)")

	// ErrEngineExcluded is returned when a SPEAK targets an engine that was
	// EXCLUDED at boot or first-spawn (handshake/version/Validate rejection;
	// SPEC_V2 §4.4, §7). The dispatcher maps this to 502 (the engine is
	// unavailable for this session, but not the permanent-dead 503 case).
	ErrEngineExcluded = errors.New("engine is excluded (failed handshake/validate)")

	// ErrUnknownEngine is returned when a name does not correspond to any
	// registered/discovered engine.
	ErrUnknownEngine = errors.New("unknown engine")

	// ErrSupervisorClosed is returned once the supervisor has begun shutdown;
	// no new spawns are accepted.
	ErrSupervisorClosed = errors.New("supervisor is shutting down")

	// ErrEngineRetired is returned when a request races a reload commit and
	// targets a generation already handed to retirement. It wraps
	// ErrUnknownEngine so callers keep the unknown-engine mapping.
	ErrEngineRetired = fmt.Errorf("%w: generation retired", ErrUnknownEngine)
)

// Timeout-class crash/health cause sentinels (ADR-0022 §2.1, §2.3). A
// timeout-class failure never consumes the hard restart/recovery budget and
// never enters terminal DEAD; it enters a recoverable timeout quarantine.
var (
	// errTimeoutCause marks a crash/health cause as timeout-class so
	// isTimeoutCause and crashReasonOf keep the existing reason mapping.
	errTimeoutCause = errors.New("timeout cause")

	// errHealthNotServing reports a gRPC health response whose status is not
	// SERVING; classifyHealth treats it as a hard failure.
	errHealthNotServing = errors.New("engine health status not serving")
)

// isLoadTimeout reports whether err is a load/timeout-class failure: context
// or OS deadline exceeded, gRPC DeadlineExceeded/ResourceExhausted, or already
// wrapped with errTimeoutCause. Unavailable and Canceled are intentionally
// excluded here; the health watcher handles stop/cancel and process exit
// separately (ADR-0022 §2.1).
func isLoadTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	if errors.Is(err, errTimeoutCause) {
		return true
	}
	// hashicorp/go-plugin's StartTimeout fires on the same deadline as
	// HandshakeTimeout and returns a plain errors.New (no sentinel/type), so
	// match its message to keep the start-timeout race timeout-class.
	if strings.Contains(err.Error(), "timeout while waiting for plugin to start") {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.ResourceExhausted:
		return true
	default:
		return false
	}
}

// timeoutCause wraps a confirmed unresponsive health failure as a timeout-class
// health crash cause (reason "health" via crashReasonOf).
func timeoutCause(cause error) error {
	return fmt.Errorf("%w: %w: %v", errCrashHealth, errTimeoutCause, cause)
}

// spawnTimeoutCause wraps a spawn/respawn/probe handshake timeout as a
// timeout-class spawn crash cause (reason "spawn" via crashReasonOf).
func spawnTimeoutCause(err error) error {
	return fmt.Errorf("%w: %w: %v", errCrashSpawn, errTimeoutCause, err)
}

// isTimeoutCause reports whether err carries the timeout-class marker.
func isTimeoutCause(err error) bool {
	return errors.Is(err, errTimeoutCause)
}

// SpawnError wraps a failure to bring a plugin to READY (handshake, GetInfo,
// version negotiation, or cascade Validate). It carries the engine name and the
// underlying cause for the supervisor's slog lines and the dispatcher's §1.6
// mapping.
type SpawnError struct {
	Engine string
	Phase  string // "spawn" | "handshake" | "getinfo" | "version" | "validate"
	Err    error
}

func (e *SpawnError) Error() string {
	return fmt.Sprintf("engine %q %s failed: %v", e.Engine, e.Phase, e.Err)
}

func (e *SpawnError) Unwrap() error { return e.Err }
