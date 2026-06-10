package espeak

import "voicego/internal/engine"

// Normalize projects an SSIP wire-shape SynthRequest onto espeak's
// native parameter domains per DESIGN_PHASE2.md §2.12:
//
//   - Rate:   SSIP 0..100 → espeak 80..450 wpm linearly.
//   - Pitch:  SSIP 0..100 → espeak 0..99 (1:1 with clamp).
//   - Volume: SSIP 0..100 → espeak 0..200 linearly.
//
// Bounds come from the engine's resolved ParamBounds (the defaults
// declared in config.go, possibly overridden by the per-engine
// config.toml). Values OOB are clamped, NOT rejected — Normalize is
// part of the engine.Engine contract and cannot return an error.
func (e *engineImpl) Normalize(req engine.SynthRequest) engine.SynthRequest {
	out := req
	out.Rate = projectClamp(req.Rate, e.bounds.Rate)
	out.Pitch = projectClamp(req.Pitch, e.bounds.Pitch)
	out.Volume = projectClamp(req.Volume, e.bounds.Volume)
	return out
}

// projectClamp maps a 0..100 wire scalar onto [r.Min, r.Max]
// linearly. Inputs <0 saturate to r.Min; inputs >100 saturate to
// r.Max. r.Max <= r.Min produces r.Min for everything (defensive —
// resolveBounds rejects such ranges before they reach here).
func projectClamp(wire float32, r engine.Range) float32 {
	if r.Max <= r.Min {
		return r.Min
	}
	if wire <= 0 {
		return r.Min
	}
	if wire >= 100 {
		return r.Max
	}
	return r.Min + wire*(r.Max-r.Min)/100
}
