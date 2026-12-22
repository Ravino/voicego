package enginehost

import (
	"errors"
	"fmt"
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
