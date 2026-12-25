package alsa

import "math"

// Anti-clip headroom (ALSA_ARTIFACTS.md Artifact 1).
//
// espeak emits at amplitude 200 (wire volume 100) → a ~0 dBFS rail-level
// S16LE signal with essentially no headroom. ALSA's integer plug-chain SRC
// (22050→48000) overshoots the inter-sample peaks of that rail and saturates
// flat-topped, turning each overshoot into a square-edged discontinuity =
// a click. Measured: ALSA pinned ~50 samples at the int16 rail with ~15
// flat-top runs; JACK (libsamplerate, float SRC) had 0/0 at the same
// amplitude; halving the amplitude → 0/0. So the ALSA path needs ~3 dB of
// headroom that the float SRC affords JACK for free.
//
// The fix is a per-sample attenuation applied to the S16LE PCM in the
// writer's write path BEFORE the Variant-C resampler and before
// snd_pcm_writei, into a preallocated scratch buffer the writer owns (the
// caller's AudioChunk.PCM is borrowed and reused by the engine, so it MUST
// NOT be mutated). Applying it before the resampler matters: libsamplerate
// works in float internally but converts back with src_float_to_short_array,
// which clamps at ±full scale, so post-resample scaling cannot undo
// inter-sample overshoot clipping. Scaling is done in integer fixed-point —
// one int32 multiply + arithmetic shift per sample — so the hot path
// allocates nothing and avoids float-per-sample work.

// headroomShift is the fixed-point fractional bit count. The multiplier is a
// Q15 value: scalar ≈ multiplier / 2^15. 15 bits keeps the int32 product
// (|in| ≤ 32768, |multiplier| ≤ 32768 → |product| ≤ 2^30) well clear of int32
// overflow with no clamping needed.
const headroomShift = 15

// headroomQ15Default is the Q15 multiplier for the default 3 dB of headroom:
// round(10^(-3/20) * 2^15) = round(0.707946 * 32768) = 23198. (The spec's
// 23170 corresponds to exactly ×0.7071 = round(2^15 / sqrt(2)); 23198 is the
// precise 3.000 dB point. Both are within ~0.01 dB; we precompute from the
// configured headroom_db at Open so the constant is just documentation of the
// default.) Scaling DOWN (multiplier ≤ 2^15) can never overflow int16, so the
// scale loop needs no clamp.
const headroomQ15Default = 23198

// headroomScale precomputes the Q15 fixed-point multiplier for a given
// attenuation in dB, plus whether scaling should be bypassed entirely.
//
//	scalar     = 10^(-db/20)            (db >= 0 → scalar in (0, 1])
//	multiplier = round(scalar * 2^15)
//
// db == 0 (or a multiplier that rounds to unity 2^15) returns bypass=true so
// a zero-headroom config has zero per-chunk overhead: the writer skips the
// scale loop and writes the caller's PCM directly. Callers pass db < 0
// nowhere (parseExtra rejects it); defensively a negative db also bypasses.
func headroomScale(db float64) (multiplier int32, bypass bool) {
	if db <= 0 {
		return 1 << headroomShift, true
	}
	scalar := math.Pow(10, -db/20)
	m := int32(math.Round(scalar * (1 << headroomShift)))
	if m >= 1<<headroomShift {
		// Rounds to unity (or above) → no attenuation; bypass.
		return 1 << headroomShift, true
	}
	if m < 0 {
		m = 0
	}
	return m, false
}

// scaleS16LE attenuates the S16LE PCM in src by the Q15 multiplier, writing
// the result into dst[:len(src)]. dst MUST be at least len(src) bytes (the
// writer's preallocated scratch is grown to fit before this is called).
//
// Each int16 little-endian sample is multiplied in int32 and shifted back by
// headroomShift bits (an arithmetic right shift, so negative samples round
// toward −∞ consistently — the ~half-LSB bias is inaudible and identical on
// every sample). No clamp is needed: |in| ≤ 32768 and multiplier ≤ 2^15, so
// the shifted result is always within int16 range. An odd trailing byte (not
// a whole frame; serveWrite rejects mis-aligned PCM before reaching here, but
// be defensive) is copied through unchanged.
//
// This is the hot path: one bounds-checked load, one multiply, one shift, one
// store per sample, zero allocation. Operating on []byte directly (vs an
// []int16 view) avoids an unsafe reinterpret and keeps the loop alloc-free.
func scaleS16LE(dst, src []byte, multiplier int32) {
	n := len(src) &^ 1 // whole int16 samples only
	for i := 0; i < n; i += 2 {
		in := int16(uint16(src[i]) | uint16(src[i+1])<<8)
		out := int16((int32(in) * multiplier) >> headroomShift)
		dst[i] = byte(out)
		dst[i+1] = byte(out >> 8)
	}
	if n < len(src) {
		dst[n] = src[n]
	}
}
