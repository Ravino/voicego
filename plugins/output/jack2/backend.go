package jack2

import "voicego/internal/sink"

// jackHandle is the narrow interface the writer + monitor goroutines
// drive. The real (libjack + libsamplerate) implementation lives behind
// the `jack_real` build tag in backend_jack.go; the default
// (CI-friendly) implementation is the in-process stub in backend_stub.go.
//
// All hot-path methods (writeStereo, writeSpace, readSpace, readUnderruns)
// MUST be safe to call across goroutines: the writer owns writeStereo /
// writeSpace / readSpace; the monitor owns readUnderruns. readSpace reads
// the ringbuffer read-space, which is the SPSC-safe drain barrier (see
// writer.serveDrain). The real backend reads it via the lock-free
// jack_ringbuffer_read_space; the stub mirrors it under its mutex.
type jackHandle interface {
	// writeStereo pushes interleaved stereo float32 PCM into the
	// JACK ringbuffer at the achieved rate. Returns the number of
	// bytes accepted (may be < len(stereo) if the ringbuffer is
	// full). Caller (the writer goroutine) is the SOLE producer
	// against the ringbuffer; concurrent calls are UB.
	writeStereo(stereo []byte) int

	// writeSpace returns the number of free bytes in the ringbuffer.
	// Used by the writer for backpressure / period-sleep selection.
	writeSpace() int

	// readSpace returns the number of bytes currently queued in the
	// ringbuffer waiting for the RT thread to consume. It is the drain
	// barrier's source of truth: when it reaches 0, the RT thread has
	// physically consumed every byte the writer pushed for this utterance
	// (see writer.serveDrain). It is SPSC-safe to call from the writer
	// goroutine — jack_ringbuffer_read_space caches the writer pointer
	// (which only this goroutine moves) and atomically loads the read
	// pointer (moved only by the RT thread, with libjack's memory barrier).
	readSpace() int

	// periodSleep returns the wall-clock duration of one achieved
	// period (achievedPeriodFrames / achievedSampleRate). The writer
	// uses this as the retry interval when the ringbuffer is full.
	periodSleep() (nanos int64)

	// setActive flags whether the sink is actively streaming. It is the
	// SPSC-legal cancel/idle signal:
	//   - active==true (stream start): the RT callback de-interleaves
	//     queued audio to the ports and counts genuine underruns.
	//   - active==false (idle / soft-cancel): the RT callback DISCARDS any
	//     residual on the read side (read-pointer-only advance, legal for
	//     the sole reader) and memset-silences the ports, counting no
	//     underrun. This is how a cancelled utterance's tail is dropped
	//     without the writer ever touching the ring pointers.
	// The writer sets active=true at stream start and active=false from
	// serveDrain (every exit path). Called only from the writer goroutine.
	// The store MUST be release-ordered so the RT thread's acquire-load
	// sees a consistent view.
	setActive(active bool)

	// setPaused toggles the RT callback's paused gate (ADR-0008 §2.4).
	// true: the next process callback zeros both output ports and returns 0
	// without reading/advancing the ringbuffer or counting an underrun, so
	// queued audio and the read pointer are frozen for sample-exact resume.
	// false: the callback resumes reading from the same read pointer. Called
	// only from the writer goroutine; the real backend stores an atomic.
	setPaused(paused bool)

	// prefillSilence writes frames of interleaved stereo float32 zero
	// samples into the ringbuffer and returns the number of stereo
	// frames actually written (may be < frames if the ring is near
	// full). Used once at stream start so the RT thread reads real
	// zeros — not an underrun — during the writer's spin-up. Called
	// only from the writer goroutine (the SPSC producer).
	prefillSilence(frames int) int

	// readUnderruns atomically drains the underrun counter (returns
	// old value, zeroes the counter). Called periodically by the
	// monitor goroutine.
	readUnderruns() uint64

	// achieved returns the AchievedParams jackd negotiated at open.
	achieved() sink.AchievedParams

	// deviceStatus reports asynchronous device health observed by the
	// backend (supervision contract §3.2). It is safe to call from the
	// monitor and writer goroutines, and MUST NOT block:
	//
	//   - lost: the JACK server shut down (or the stub was told to
	//     simulate device loss). The handle is unusable; status carries
	//     the jack_status_t code when known (0 otherwise).
	//   - resync: the device sample rate changed; the owner reopens.
	//   - status: jack_status_t code associated with lost (0 if unknown).
	//
	// Both flags are sticky for the handle's lifetime so a monitor event
	// and a writer fail-fast check can observe the same transition.
	deviceStatus() (lost bool, resync bool, status int)

	// resetSampleRate returns the new device sample rate when
	// deviceStatus reports resync, or 0 when the new rate is unknown.
	resetSampleRate() int

	// close releases backend resources (libsamplerate state, jack
	// ringbuffer, jack ports, jack client). Idempotent.
	close() error
}

// stereoBytesPerFrame is the byte count of one interleaved stereo
// float32 frame — the format we hand to JACK after SRC + fan-out.
const stereoBytesPerFrame = 2 * 4 // 2 channels * 4 bytes (float32)
