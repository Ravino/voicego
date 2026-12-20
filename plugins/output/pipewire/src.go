package pipewire

// resampler is the sink-side sample-rate converter. The real backend
// (pipewire_real tag) wraps libsamplerate SRC_SINC_FASTEST; the default
// (stub) build uses a pure-Go linear-interpolation fallback so the writer's
// frame-count math and Variant-C re-arm path are testable without native
// libraries.
//
// All buffers are caller-owned and preallocated; the resampler MUST NOT
// allocate per-call.
type resampler interface {
	// process resamples len(inMono) int16 samples at the engine rate into
	// outMono float32 samples at the device rate. Returns the number of
	// float32 samples written into outMono. outMono MUST be sized large
	// enough (caller computes via maxOutSamples).
	process(inMono []int16, outMono []float32, endOfInput bool) (int, error)

	// setInputRate sets the input sample rate (Hz) the next stream's
	// process() calls resample FROM, recomputing the ratio against the fixed
	// device rate (Variant C per-utterance hook). It implies reset().
	// Non-positive rates are ignored.
	setInputRate(inputRate int)

	// reset returns the resampler to fresh start-of-stream state (clears
	// libsamplerate's post-flush EOF latch and filter history). Called once
	// per utterance before the first process(); MUST NOT touch ring pointers.
	reset()

	// close releases backend-owned state. Idempotent.
	close()
}

// minSupportedInputRate is the lowest engine input rate the writer sizes its
// output buffers for (8 kHz telephony). If a lower rate is retuned in, the
// resampler errors rather than silently dropping output.
const minSupportedInputRate = 8000

// maxOutSamples returns the worst-case output sample count for an SRC run of
// nIn input samples converting from srcRate to dstRate, with a small safety
// margin for SRC_SINC_FASTEST +/-1 frame jitter.
func maxOutSamples(nIn, srcRate, dstRate int) int {
	if srcRate <= 0 {
		return nIn + 32
	}
	return (nIn*dstRate+srcRate-1)/srcRate + 32
}
