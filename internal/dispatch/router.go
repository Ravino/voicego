package dispatch

import (
	"context"
	"errors"

	enginev1 "voicego/pkg/api/engine/v1"
)

// ErrEngineDead is returned by Router.EnsureReady (via the cmd/voicegod adapter
// that translates enginehost.ErrEngineDead) when a SPEAK targets an engine the
// supervisor has marked DEAD (restart budget exhausted, SPEC_V2 §6). The triple
// worker maps it to the additive v2 wire code 503 ERR ENGINE_DEAD (§1.6, D-V2-5)
// — the one case refused before any gRPC call. Every OTHER engine-acquisition or
// stream failure maps to 502 ERR INTERNAL.
var ErrEngineDead = errors.New("dispatch: engine is dead")

// IsEngineDead reports whether err is (or wraps) ErrEngineDead, so the worker can
// pick 503 vs 502 without importing the plugin package.
func IsEngineDead(err error) bool { return errors.Is(err, ErrEngineDead) }

// Router is the dispatcher's view of the engine-plugin supervisor (Phase 4.4).
// The dispatcher accepts this interface (not the concrete *enginehost.Supervisor)
// so the dispatch package does not import the plugin package and stays testable
// with a fake. cmd/voicegod adapts the live supervisor to this interface.
//
// The triple worker drives an engine through Router instead of the in-process
// engine.Engine that Phase 1–3 routed to: SPEAK → EnsureReady (the natural
// blocking SPEAK path, SPEC_V2 §3.1) → SynthClient.Synthesize (the gRPC stream,
// §2.1). Catalog supplies the engine's default PCM format so the worker can open
// the sink before the first chunk arrives (§7.6 cached snapshot — no gRPC call
// on the catalog read).
//
// All methods MUST be safe for concurrent use: many triple workers (one per
// (client, engine, voice) triple) call EnsureReady/Catalog concurrently.
type Router interface {
	// EnsureReady BLOCKS until the named engine is READY (returning a
	// SynthClient) or terminal, or ctx is done (SPEC_V2 §3.1). For a
	// not-yet-spawned lazy engine it triggers the spawn and waits; concurrent
	// callers coalesce onto the single spawn. For a DEAD engine it returns an
	// error satisfying IsEngineDead so the worker maps it to 503 (§1.6).
	EnsureReady(ctx context.Context, engine string) (SynthClient, error)

	// Catalog returns the cached catalog snapshot for the named engine
	// (SPEC_V2 §7.6) — read without a gRPC call. ok=false for an unknown
	// engine; the snapshot's Info may be nil for a never-spawned lazy engine
	// (§7.7), in which case the worker falls back to a chunk-derived format.
	Catalog(engine string) (cat RouterCatalog, ok bool)

	// RestartOnWedge signals the supervisor to kill+respawn the named
	// engine subprocess after the dispatcher's bounded-Recv watchdog
	// detected a wedge (stream.Recv exceeded its deadline). The cached
	// SynthClient is invalidated as a side effect — the next EnsureReady
	// returns the FRESH client built by the respawned plugin manager
	// (proven 2026-06-05 by the manual kill-espeak-ng-pid recovery test).
	// Non-blocking; safe to call from the triple worker on timeout.
	RestartOnWedge(engine string)
}

// StreamHealth is an optional extension of Router implemented by supervisors
// that can tell whether a SynthClient is still backed by a live engine
// process. The triple worker consults it when resuming an in-audio pause
// (ADR-0008 §2.4): an engine crash while paused must terminate with a failure
// terminal and no 705, even when buffered gRPC chunks still hide the stream
// error. Routers that do not implement it are treated as alive.
type StreamHealth interface {
	// ClientAlive reports whether client is still the current live client of
	// the named engine (same engine generation, not crashed/restarting/dead).
	ClientAlive(engine string, client SynthClient) bool
}

// WedgeRestarter is an optional Router extension that fences a wedge signal to
// the SynthClient generation whose stream timed out (ADR-0014, M4). A router
// that implements it is called via RestartOnWedgeClient; the legacy
// RestartOnWedge (no client identity) is only used as a fallback for routers
// that do not implement this interface. client is the SynthClient returned by
// EnsureReady for the stream that timed out. Non-blocking, fire-and-forget.
type WedgeRestarter interface {
	RestartOnWedgeClient(engine string, client SynthClient)
}

// RouterCatalog is the dispatcher's read-only view of a plugin's cached catalog
// (SPEC_V2 §7.6). Only the fields the dispatcher needs on the synth path are
// projected; the SSIP X-/LIST verbs read the richer enginehost.Catalog directly
// from the supervisor (server layer), not through here.
type RouterCatalog struct {
	// Info is the cached EngineInfo (identity + default PCM format). nil for a
	// never-spawned lazy engine (§7.7).
	Info *enginev1.EngineInfo
}

// SynthClient is the dispatcher's view of one READY plugin's synthesis surface
// (the host-side enginehost.Client, SPEC_V2 §1/§2). Synthesize starts the gRPC
// server-stream; the worker pumps the returned SynthStream to the sink. Cancel
// reaches INTO the plugin process to unblock backend state that streamCtx
// cancellation alone cannot reach (see Cancel docstring below).
type SynthClient interface {
	// Synthesize starts a synthesis stream (SPEC_V2 §2.1). Cancelling ctx tears
	// the stream down (the guaranteed stop, §2.3); the worker MUST drain to EOF
	// or cancel ctx so the plugin synth loop does not stall.
	Synthesize(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error)

	// Cancel issues the engine plugin's Cancel RPC for utteranceID
	// (SPEC_V2 §2.3). It is the dispatcher's only way to reach the
	// plugin's BACKEND cancel state — cancelling streamCtx alone tears
	// down the gRPC stream but does NOT unblock CGo callbacks blocked
	// inside the plugin (espeak-ng / rhvoice ringbuffer write_blocking
	// callbacks park forever once the host stops Recv'ing chunks).
	//
	// Dispatcher contract (2026-06-07 lang-switch silent-fail fix): on
	// any cancel-class teardown of an in-flight Synthesize the worker
	// MUST invoke Cancel with the same utteranceID it sent on the
	// SynthRequest BEFORE releasing the per-engine gate, so the plugin's
	// internal serializer can unwind and accept the next Synthesize.
	// Best-effort: ctx should carry a short deadline so a wedged plugin
	// cannot delay the worker's release path.
	Cancel(ctx context.Context, utteranceID string) error
}

// SynthStream is the host-side receiver for the Synthesize server-stream
// (SPEC_V2 §2.1). Recv returns each AudioChunk verbatim in stream order (the
// host does NOT reorder, §2.4), io.EOF on clean completion, or a non-EOF gRPC
// status error for a failed/cancelled stream (§1.6) — the worker maps the
// status to an SSIP reply.
type SynthStream interface {
	Recv() (*enginev1.AudioChunk, error)
}
