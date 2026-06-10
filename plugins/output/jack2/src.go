package jack2

// resampler is the sink-side sample-rate converter. The real backend
// (jack_real tag) wraps libsamplerate SRC_SINC_FASTEST; the default
// (CI) backend uses a pure-Go linear-interpolation fallback (good
// enough to verify the writer's frame-count math without dragging in
// libsamplerate at CI time).
//
// All buffers are caller-owned and preallocated; the resampler MUST
// NOT allocate per-call. See DESIGN_PHASE2.md §4.4 and §7.
type resampler interface {
	// process resamples len(inMono) int16 samples at the engine rate
	// into outMono float32 samples at the achieved rate. Returns the
	// number of float32 samples written into outMono. outMono MUST be
	// sized large enough (caller computes via maxOutSamples).
	//
	// On the last chunk of a burst, set endOfInput=true so libsamplerate
	// flushes its internal filter delay; the Go fallback ignores it.
	process(inMono []int16, outMono []float32, endOfInput bool) (int, error)

	// setInputRate sets the input sample rate (Hz) the next stream's
	// process() calls will resample FROM, recomputing the SRC ratio against
	// the fixed output/device rate. It is the Variant C per-utterance hook:
	// under the pkg/api/sink contract each AudioChunk carries its own
	// sample_rate, so the writer reads the per-utterance input rate off the
	// first chunk of a new stream and routes it here, letting
	// heterogeneous-rate engines share one open JACK handle (each utterance
	// resampled to the device rate).
	//
	// It implies reset() — a rate change at stream start must also clear the
	// resampler's filter history and EOF latch — so callers need not reset
	// separately. Idempotent for an unchanged rate (still resets). Called
	// once per utterance from the writer goroutine, BEFORE the first
	// process() of the new stream, off the per-chunk hot path. It touches
	// ONLY the resampler's own ratio + internal state; it never touches the
	// JACK ringbuffer pointers (SPSC contract intact). inputRate <= 0 is
	// ignored (the current rate is retained) so a degenerate caps value
	// cannot zero the ratio.
	setInputRate(inputRate int)

	// reset returns the resampler to its fresh, start-of-stream state.
	//
	// It MUST be called at the start of every new utterance on a REUSED
	// resampler, BEFORE the first process() of the new stream. The previous
	// utterance's drain flushes the resampler with endOfInput=true, which
	// puts libsamplerate (real backend) into end-of-stream state: src_process
	// then returns 0 output frames for any subsequent input until src_reset
	// clears the internal buffer and moves the state machine out of EOF.
	// Without this reset the dispatcher's cached-per-(module,format) sink
	// silently produced no audio from utterance 2 onward (the multi-utterance
	// cut bug, owner-confirmed on hardware 2026-05-25).
	//
	// reset is idempotent and safe on a fresh resampler. It is called once
	// per utterance from the writer goroutine (off the per-chunk hot path),
	// and MUST NOT touch the ringbuffer read/write pointers — it affects only
	// the resampler's own internal filter state (SPSC contract intact).
	reset()

	// close releases any backend-owned state (libsamplerate SRC_STATE
	// for the real backend; nothing for the Go fallback). Idempotent.
	close()
}

// minSupportedInputRate is the lowest engine input PCM rate the JACK sink
// is sized to resample FROM (Variant C). The current engine lineup is
// piper 16000, espeak-ng 22050, rhvoice 24000; piper's 16000 Hz is the
// floor. Output buffers (writer.monoOut/stereoOut and the SRC's C outBuf)
// are sized at Open for this worst case so a per-utterance setInputRate to
// any supported rate never overruns a fixed buffer — keeping the writer
// zero-alloc on the hot path regardless of which engine streams. An input
// rate below this floor would still resample correctly but could overrun
// the preallocated output buffer; serveWrite's nOut > buffer guard turns
// that into a clean error rather than memory corruption.
const minSupportedInputRate = 16000

// maxOutSamples returns the worst-case output sample count for an SRC
// run of nIn input samples converting from srcRate to dstRate. The
// writer uses this at Open time to size its output buffer once.
//
// Adds a small safety margin (+ 32) so the +/-1 frame jitter that
// libsamplerate exhibits at SRC_SINC_FASTEST never overruns. The
// margin is bounded; callers don't pay for it per-chunk.
func maxOutSamples(nIn, srcRate, dstRate int) int {
	if srcRate <= 0 {
		return nIn + 32
	}
	// Ceiling: (nIn * dstRate + srcRate - 1) / srcRate
	return (nIn*dstRate+srcRate-1)/srcRate + 32
}
