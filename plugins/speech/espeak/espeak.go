package espeak

import "voicego/internal/engine"

// init registers the espeak engine factory with the global engine
// registry. Per the registry contract (internal/engine/registry.go),
// duplicate registration panics — so a process that compiles in the
// espeak plugin gets exactly one entry under the "espeak" key.
//
// The registered factory is engine.Engine-returning (NOT
// PreloadingEngine-typed) because engine.Factory's static signature
// is engine.Engine. The dispatcher does a runtime type-assert to
// engine.PreloadingEngine when wiring preload — see DESIGN_PHASE1 §8.
func init() {
	engine.Register(engineName, New)
}
