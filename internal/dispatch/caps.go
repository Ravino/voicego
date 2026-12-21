package dispatch

// Capability enforcement (engine contract v1.3, ADR-0014 §2.2).
//
// After EnsureReady succeeds, processSegment snapshots the engine's advertised
// Capabilities once for the segment from the cached catalog (no gRPC call on
// the hot path). Every host decision for that segment — whether to send the
// Cancel RPC, whether to strip SSML / clear spelling, whether to emit index
// marks or process progress, whether the engine claims reentrancy — uses the
// same snapshot. A respawn refreshes the catalog; the next segment re-reads it.
//
// Missing catalog/Info/Caps (unknown or legacy raw plugin) is treated
// conservatively as all-false and warned once per engine.

// engineCaps is the immutable per-segment snapshot of an engine's advertised
// capability bits. Known is true only when a catalog EngineInfo with a
// non-nil Capabilities message was available; when Known is false every
// boolean is false (conservative defaults).
type engineCaps struct {
	Cancel     bool // supports_cancel
	IndexMarks bool // supports_index_marks
	SSML       bool // supports_ssml
	Progress   bool // supports_progress
	Spelling   bool // supports_spelling
	Reentrant  bool // reentrant_synthesis
	VoiceType  bool // supports_voice_type (consumed by the server layer per §2.4)
	Known      bool
}

// capsFor reads the cached catalog capability snapshot for engine. It is
// nil-safe: an absent catalog, nil Info or nil Caps yields the conservative
// all-false snapshot and a one-time WARN per engine. When the engine
// advertises reentrant_synthesis, the explicit v2.4 deferral is logged once
// per engine (synthesis stays serialised by engineGate; see
// acquireEngineGate).
func (d *Dispatcher) capsFor(engine string) engineCaps {
	cat, ok := d.router.Catalog(engine)
	if !ok || cat.Info == nil || cat.Info.GetCaps() == nil {
		d.warnCapabilityOnce(engine, "caps")
		return engineCaps{}
	}
	c := cat.Info.GetCaps()
	caps := engineCaps{
		Cancel:     c.GetSupportsCancel(),
		IndexMarks: c.GetSupportsIndexMarks(),
		SSML:       c.GetSupportsSsml(),
		Progress:   c.GetSupportsProgress(),
		Spelling:   c.GetSupportsSpelling(),
		Reentrant:  c.GetReentrantSynthesis(),
		VoiceType:  c.GetSupportsVoiceType(),
		Known:      true,
	}
	if caps.Reentrant {
		d.noteReentrantOnce(engine)
	}
	return caps
}

// warnCapabilityOnce logs a WARN once per (engine, feature) when the host
// degrades behavior for an unsupported/missing capability. The latch lives on
// the Dispatcher and is deliberately separate from warnMu/warnedFeatures so
// ProtocolMinor-2 parameter-gating keys and messages never collide with
// capability enforcement warnings.
func (d *Dispatcher) warnCapabilityOnce(engine, feature string) {
	if !d.markCapabilityLatched(engine, feature) {
		return
	}
	d.logger.Warn(capabilityWarnMessage(feature), "engine", engine, "feature", feature)
}

// noteReentrantOnce logs the explicit reentrant-synthesis deferral once per
// engine at INFO: the host still serialises Synthesize through engineGate in
// v2.4 (concurrency pool deferred; ADR-0014 §2.2/§2.7).
func (d *Dispatcher) noteReentrantOnce(engine string) {
	if !d.markCapabilityLatched(engine, "reentrant") {
		return
	}
	d.logger.Info("engine advertises reentrant synthesis; host serialises Synthesize per engine (concurrency pool deferred)",
		"engine", engine)
}

// markCapabilityLatched records engine+feature in the capability latch and
// reports whether this call was the first for the pair.
func (d *Dispatcher) markCapabilityLatched(engine, feature string) bool {
	d.capWarnMu.Lock()
	defer d.capWarnMu.Unlock()
	key := engine + "\x00" + feature
	if _, seen := d.capWarned[key]; seen {
		return false
	}
	d.capWarned[key] = struct{}{}
	return true
}

func capabilityWarnMessage(feature string) string {
	switch feature {
	case "caps":
		return "engine advertises no capabilities; using conservative defaults"
	case "ssml":
		return "dispatch: engine does not support SSML; stripping markup host-side"
	case "spelling":
		return "dispatch: engine does not support spelling; clearing spelling flag"
	case "index_marks":
		return "dispatch: engine emitted an index mark without advertising support; dropping"
	case "progress":
		return "dispatch: engine emitted progress without advertising support; dropping"
	default:
		return "dispatch: engine capability not supported; degrading host-side"
	}
}
