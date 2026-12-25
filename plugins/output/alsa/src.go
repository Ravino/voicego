package alsa

// src.go is the ALSA sink's per-stream sample-rate-conversion FRONT-STAGE
// (Variant C). It is a NEW stage that sits in front of the FROZEN Phase 2
// write/drain path: the writer applies anti-clip headroom to the engine's
// per-utterance S16LE input first, this stage converts it to the ALSA device
// rate, then the device-rate S16LE PCM goes to the unchanged serveWrite
// (snd_pcm_wait / writei / xrun recovery) and to the unchanged serveDrain
// (silence-pad / snd_pcm_drain / prepare-on-reuse) path. Scaling before the
// float→S16 conversion inside the resampler is what keeps SINC overshoot out
// of the int16 clamp (serveWriteResampled).
//
// Rationale (owner's 4.5 directive): open ALSA ONCE at the device rate and
// resample input→device with libsamplerate, exactly like the JACK sink, so a
// single ALSA handle serves any input rate without a per-utterance PCM
// reconfigure. The ALSA backend's tuned write/drain/headroom math is untouched
// — this stage only changes the SAMPLE RATE of the PCM before it reaches that
// math. The OUTPUT of this stage is S16LE at the device rate (the only format
// the writei path accepts), so the front-stage is S16LE→S16LE; libsamplerate
// works in float internally and we convert back to S16LE here.
//
// The real (libsamplerate) implementation lives behind the alsa_real tag in
// src_real.go; the default build links the pure-Go linear-interpolation stub
// in src_stub.go. Both honour the alsaResampler contract below.

// alsaResampler converts S16LE PCM from a per-utterance input rate to the
// device rate, returning S16LE PCM. All buffers are owned by the resampler and
// reused across calls; the resampler MUST NOT allocate per chunk on the hot
// path (DESIGN_PHASE2.md §7).
//
// Identity fast-path: when the input rate equals the device rate the
// implementations return the caller's slice verbatim (no copy, no conversion),
// so a device-rate engine pays zero front-stage cost — preserving the Phase 2
// behaviour bit-for-bit for the no-resample case.
type alsaResampler interface {
	// process resamples the S16LE little-endian PCM in src to the device rate
	// and returns the device-rate S16LE PCM. The returned slice is owned by the
	// resampler and is valid only until the next process/flush call — the
	// caller (serveWrite) consumes it synchronously. On the identity path
	// (input rate == device rate) it returns src unchanged.
	//
	// endOfInput=true flushes libsamplerate's internal filter tail (the last
	// ~10-20 samples) so the end of the utterance is not dropped; pass an empty
	// src with endOfInput=true to drain the tail at end of stream.
	process(src []byte, endOfInput bool) ([]byte, error)

	// setInputRate sets the input rate the next stream resamples FROM,
	// recomputing the ratio against the fixed device rate, and resets the
	// converter (clears filter history + EOF latch). It IMPLIES reset(). A
	// non-positive rate is ignored. Called once per utterance from the writer
	// goroutine BEFORE the first process() of the new stream — off the per-chunk
	// hot path.
	setInputRate(inputRate int)

	// reset returns the resampler to fresh, start-of-stream state. It MUST be
	// called at the start of every new utterance on a REUSED resampler, BEFORE
	// the first process() of the new stream: the previous utterance's flush put
	// libsamplerate into end-of-stream state, which yields 0 output frames for
	// new input until reset (the multi-utterance cut bug class). Idempotent on a
	// fresh resampler.
	reset()

	// close releases any backend-owned state. Idempotent.
	close()
}

// maxOutFramesS16 returns the worst-case output frame count for an SRC run of
// inFrames input frames converting srcRate→dstRate, with a small safety margin
// for the ±1-frame jitter libsamplerate exhibits. Output buffers are sized for
// the lowest supported input rate at construction so a per-utterance
// setInputRate to any supported rate never overruns (mirrors the JACK sink).
func maxOutFramesS16(inFrames, srcRate, dstRate int) int {
	if srcRate <= 0 {
		return inFrames + 32
	}
	return (inFrames*dstRate+srcRate-1)/srcRate + 32
}

// minSupportedInputRate is the lowest engine input PCM rate the ALSA front-
// stage is sized to resample FROM. The current lineup is piper 16000,
// espeak-ng 22050, rhvoice 24000; we size for 8000 Hz so lower-rate engines
// (8 kHz telephony, 11.025 kHz) also fit without per-chunk allocations. The
// output scratch is sized at Open for this worst case so the per-utterance
// setInputRate to any supported rate stays zero-alloc on the hot path. A rate
// below this floor still works for chunks that fit; an overflowing chunk is
// rejected with ErrSRCProcessFailed rather than silently truncated.
const minSupportedInputRate = 8000
