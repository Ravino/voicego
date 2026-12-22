package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"voicego/internal/dispatch"
	"voicego/internal/metrics"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
)

// The engine-plugin supervisor (internal/plugin) feeds two Phase-4.4 consumer
// interfaces: dispatch.Router (the SPEAK synth path) and server.EngineDirectory
// (the SSIP catalog verbs + SET OUTPUT_MODULE spawn). Both project the same
// supervisor, but each has a Catalog method with a DIFFERENT return type, so
// they live on two adapter types (Go forbids two same-named methods with
// different signatures on one type). Keeping both adapters in cmd/voicegod is
// what lets internal/dispatch and internal/server stay free of the plugin
// import (they accept interfaces, return structs).

// routerAdapter bridges the supervisor to dispatch.Router (the SPEAK path).
type routerAdapter struct {
	sup     *enginehost.Supervisor
	metrics *metrics.Registry
	excl    *exclusionTracker
	log     *slog.Logger
}

// exclusionTracker dedupes engine-exclusion observations so the counter counts
// excluded engines rather than every SPEAK that hits one.
type exclusionTracker struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

func newExclusionTracker() *exclusionTracker {
	return &exclusionTracker{seen: make(map[string]struct{})}
}

// note records engine and reports whether it was newly observed.
func (t *exclusionTracker) note(engine string) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.seen[engine]; ok {
		return false
	}
	t.seen[engine] = struct{}{}
	return true
}

// EnsureReady implements dispatch.Router. It blocks until the engine is READY
// (SPEC_V2 §3.1) and translates the supervisor's terminal sentinel
// enginehost.ErrEngineDead into dispatch.ErrEngineDead so the worker maps it to
// 503 (§1.6); every other error (excluded, spawn failure, supervisor closed,
// ctx) passes through and the worker maps it to 502.
func (a routerAdapter) EnsureReady(ctx context.Context, engine string) (dispatch.SynthClient, error) {
	c, err := a.sup.EnsureReady(ctx, engine)
	if err != nil {
		if errors.Is(err, enginehost.ErrEngineDead) {
			return nil, dispatch.ErrEngineDead
		}
		if errors.Is(err, enginehost.ErrEngineExcluded) {
			if a.metrics != nil && a.excl.note(engine) {
				a.metrics.EngineExclusion()
			}
			return nil, dispatch.ErrEngineExcluded
		}
		return nil, err
	}
	return clientAdapter{c: c}, nil
}

// Catalog implements dispatch.Router: the engine's cached EngineInfo (the worker
// opens the sink from the first chunk, so this is informational only).
func (a routerAdapter) Catalog(engine string) (dispatch.RouterCatalog, bool) {
	cat, ok := a.sup.Catalog(engine)
	if !ok || cat == nil {
		return dispatch.RouterCatalog{}, ok
	}
	return dispatch.RouterCatalog{Info: cat.Info}, true
}

// RestartOnWedge implements dispatch.Router. Forwards the wedge signal to
// the supervisor which kills+respawns the engine subprocess and drops the
// cached *enginehost.Client; the next EnsureReady from the next SPEAK
// returns a FRESH client built off the respawned subprocess. Non-blocking
// (the dispatcher must not stall on this self-heal path). Errors from the
// supervisor (unknown engine, supervisor closed) are advisory — the
// dispatch contract is fire-and-forget.
func (a routerAdapter) RestartOnWedge(engine string) {
	if err := a.sup.RestartOnWedge(engine); err != nil && a.log != nil {
		a.log.Warn("voicegod: restart-on-wedge failed",
			slog.String("engine", engine),
			slog.String("cause", "wedge"),
			slog.String("err", err.Error()))
	}
}

// ClientAlive implements dispatch.StreamHealth: reports whether the wrapped
// enginehost client is still the supervisor's current live client for engine.
// A crashed/restarted engine has nil or a different client pointer (ADR-0008
// §2.4 crash-while-paused path).
func (a routerAdapter) ClientAlive(engine string, client dispatch.SynthClient) bool {
	ca, ok := client.(clientAdapter)
	if !ok {
		return true
	}
	return a.sup.ClientAlive(engine, ca.c)
}

// clientAdapter wraps *enginehost.Client so its Synthesize returns a
// dispatch.SynthStream.
type clientAdapter struct{ c *enginehost.Client }

func (ca clientAdapter) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (dispatch.SynthStream, error) {
	// *enginehost.SynthStream already satisfies dispatch.SynthStream (Recv).
	return ca.c.Synthesize(ctx, req)
}

// Cancel forwards the dispatcher's Cancel RPC to the live plugin client.
// The plugin's adapter.Cancel routes to backend.cancel() which sets the
// ringbuffer cancelled flag — that is the ONLY path that unblocks a CGo
// write_blocking callback parked on a stalled host consumer (the
// silent-fail wedge fixed 2026-06-07). The plugin's accepted bool is
// advisory (logged at the worker); a transport-level error is wrapped
// and returned for the worker to log.
func (ca clientAdapter) Cancel(ctx context.Context, utteranceID string) error {
	if _, err := ca.c.Cancel(ctx, utteranceID); err != nil {
		return err
	}
	return nil
}

// engineDirAdapter bridges the supervisor to server.EngineDirectory (the SSIP
// catalog verbs + SET OUTPUT_MODULE background spawn).
type engineDirAdapter struct{ sup *enginehost.Supervisor }

// Engines implements server.EngineDirectory.
func (a engineDirAdapter) Engines() []string { return a.sup.Engines() }

// Catalog implements server.EngineDirectory: projects the supervisor's cached
// enginehost.Catalog to the server snapshot (proto languages/voices). A
// never-spawned-lazy engine has a nil supervisor catalog (§7.7) → an empty
// snapshot (still ok=true so the engine renders with an empty sub-catalog).
func (a engineDirAdapter) Catalog(engine string) (server.EngineCatalogSnapshot, bool) {
	cat, ok := a.sup.Catalog(engine)
	if !ok {
		return server.EngineCatalogSnapshot{}, false
	}
	return projectEngineCatalog(cat), true
}

// projectEngineCatalog converts a supervisor catalog (nil for a never-spawned
// lazy engine or EXCLUDED marker) into the server's immutable snapshot form.
func projectEngineCatalog(cat *enginehost.Catalog) server.EngineCatalogSnapshot {
	if cat == nil {
		return server.EngineCatalogSnapshot{} // lazy, not yet spawned
	}
	// ADR-0014 §2.5/§3.3: project EngineInfo.default_punctuation for GET
	// PUNCTUATION before an explicit SET, but only for plugins reporting
	// ProtocolMinor >= 3 (field 11 is additive MINOR 3; minor < 3 plugins do
	// not know it) and only when the token is canonical none|some|most|all.
	// Anything else projects empty and GET returns "none". voicegod never
	// parses plugin TOML — the plugin reports its own configured default.
	defaultPunctuation := ""
	if cat.Info.GetProtocolMinor() >= 3 {
		if p, ok := types.ParsePunctuation(cat.Info.GetDefaultPunctuation()); ok {
			defaultPunctuation = p.String()
		}
	}
	// v2.0.3 (Bug #6): forward the plugin-reported per-config defaults so the
	// server's enqueueSpeak catalog-aware fallback can substitute them when a
	// client requests a voice/language outside this engine's catalog. A v1.0
	// plugin reports empty strings here, in which case the server falls back
	// to its global [defaults] section — fully backward compatible.
	return server.EngineCatalogSnapshot{
		Languages:          cat.Languages,
		Voices:             cat.Voices,
		DefaultVoice:       cat.Info.GetDefaultVoice(),
		DefaultLanguage:    cat.Info.GetDefaultLanguage(),
		DefaultVoiceByLang: cat.DefaultVoiceByLang,
		// Forward the host-derived O(1) lookup indexes built at handshake.
		// Sharing the maps by reference is safe: the supervisor publishes
		// catalog snapshots atomically and never mutates an in-flight one
		// (§7.6 D-V2-5). Without these the snapshot's hasVoice / hasLanguage
		// / voiceLanguage fall back to linear scans over Voices, which under
		// voice_set="full" on espeak-ng is ~14 700 entries per call — the
		// 2026-06-07 pprof on gorca's lang_switch hot path.
		VoiceNameSet:       cat.VoiceNameSet,
		VoiceLangsByName:   cat.VoiceLangsByName,
		VoiceNameToLang:    cat.VoiceNameToLang,
		LanguageSet:        cat.LanguageSet,
		ProtocolMinor:      cat.Info.GetProtocolMinor(),
		Caps:               cat.Info.GetCaps(),
		DefaultPunctuation: defaultPunctuation,
	}
}

// IsExcluded implements server.EngineDirectory.
func (a engineDirAdapter) IsExcluded(engine string) bool {
	st, ok := a.sup.State(engine)
	return ok && st == enginehost.StateExcluded
}

// KickSpawn implements server.EngineDirectory.
func (a engineDirAdapter) KickSpawn(engine string) error { return a.sup.KickSpawn(engine) }

// snapshotDirAdapter bridges one pinned *Supervisor DirectorySnapshot to
// server.EngineDirectory. The reload worker pins the directory view at Commit
// and installs this adapter atomically in the server RuntimeSnapshot so every
// session command sees one coherent engine set (catalogs, listed names,
// EXCLUDED markers, lazy spawn) across the swap.
type snapshotDirAdapter struct {
	snap *enginehost.DirectorySnapshot
}

func (a snapshotDirAdapter) Engines() []string {
	if a.snap == nil {
		return nil
	}
	return a.snap.Engines()
}

func (a snapshotDirAdapter) Catalog(engine string) (server.EngineCatalogSnapshot, bool) {
	if a.snap == nil {
		return server.EngineCatalogSnapshot{}, false
	}
	cat, ok := a.snap.Catalog(engine)
	if !ok {
		return server.EngineCatalogSnapshot{}, false
	}
	return projectEngineCatalog(cat), true
}

func (a snapshotDirAdapter) IsExcluded(engine string) bool {
	return a.snap != nil && a.snap.IsExcluded(engine)
}

func (a snapshotDirAdapter) KickSpawn(engine string) error {
	if a.snap == nil {
		return enginehost.ErrUnknownEngine
	}
	return a.snap.KickSpawn(engine)
}
