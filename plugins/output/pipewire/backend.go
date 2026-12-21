package pipewire

import "voicego/internal/sink"

// pipewireHandle is the narrow backend interface the Go writer + monitor
// goroutines drive. The real implementation (dlopen'd libpipewire-0.3.so.0
// with a C SPSC ring and RT process callback) lives behind the pipewire_real
// build tag in backend_pipewire.go; the default (CI-friendly) implementation
// is the pure-Go simulated stream in backend_stub.go.
//
// All methods are safe to call across goroutines as documented below. The
// device sample format is fixed at Open (f32le stereo = 8 bytes/frame or
// s16le stereo = 4 bytes/frame); writePCM/prefillSilence/readSpace operate on
// encoded device-format bytes, matching what the ring stores.
type pipewireHandle interface {
	// writePCM pushes encoded stereo device-format PCM into the ringbuffer.
	// Returns the number of bytes accepted (may be < len(pcm) when full).
	// The writer goroutine is the SOLE producer.
	writePCM(pcm []byte) int

	// writeSpace returns free ring bytes (backpressure / period-sleep
	// selection). Writer-only caller.
	writeSpace() int

	// readSpace returns queued ring bytes awaiting the RT consumer. It is the
	// SPSC-safe drain barrier's source of truth (and may be read from a
	// diagnostics goroutine; the backend reads atomics only).
	readSpace() int

	// periodSleep returns the wall-clock duration of one achieved period in
	// nanoseconds.
	periodSleep() int64

	// setActive arms/disarms the RT render gate. active=false makes the RT
	// callback discard residual on the read side (SPSC-legal read-pointer
	// advance) and emit silence without counting an underrun. Writer-only.
	setActive(active bool)

	// startStream begins an utterance deterministically: the backend enters a
	// priming state (silence without discarding prefilled data or counting an
	// underrun), prefills the ring with frames of silence, then switches to
	// active. The RT callback never sees active with an empty ring between
	// prefill and activation. Returns the number of frames actually prefilled.
	// Writer-only.
	startStream(frames int) int

	// setPaused toggles the RT paused gate: while true the callback emits
	// silence and does NOT read/advance the ring or count an underrun, so
	// resume is sample-exact. Writer-only.
	setPaused(paused bool)

	// setDraining marks that no more PCM will be queued for the current
	// utterance (apart from the resampler tail already flushed by Drain). While
	// draining, a final RT short read is the intentional end-of-utterance
	// padding and must not increment the underrun counter. Cleared at stream
	// start/cancel/close and on Drain exit. Writer-only.
	setDraining(draining bool)

	// prefillSilence writes frames of silent stereo device-format samples and
	// returns the number of frames actually written. Writer-only.
	prefillSilence(frames int) int

	// readUnderruns atomically drains the RT underrun counter (returns the
	// old value, zeroes it). Called by the monitor.
	readUnderruns() uint64

	// rtProgress returns a monotonically increasing count of RT render calls
	// that actually consumed queued ring bytes while the stream was active and
	// unpaused. Idle-discard, priming, paused, and empty-ring/underrun
	// callbacks deliberately do NOT advance it (they did not consume queued
	// audio). The writer samples it while blocked on a full ring: advancing
	// progress means the graph/RT consumer is draining audio (large PipeWire
	// quanta or slow callback pacing are normal backpressure), while unchanged
	// progress across the stall grace window indicates a wedged consumer.
	// Non-blocking; safe from the monitor goroutine.
	rtProgress() uint64

	// achieved returns the AchievedParams negotiated at Open.
	achieved() sink.AchievedParams

	// deviceStatus reports asynchronous device health:
	//   - lost: stream error / server disconnect.
	//   - resync: negotiated sample rate/format changed; owner reopens.
	//   - status: backend error code when known (0 otherwise).
	// Both flags are sticky for the handle's lifetime. Non-blocking.
	deviceStatus() (lost bool, resync bool, status int)

	// resetSampleRate returns the new rate when deviceStatus reports resync,
	// or 0 when unknown.
	resetSampleRate() int

	// close releases backend resources. Idempotent.
	close() error
}
