package espeak

// backend is the narrow seam separating the engine's goroutine
// topology (serializer, consumer, watchdog) from the libespeak FFI.
// The real backend (backend_espeak.go) drives libespeak under the
// espeak_real build tag; the default backend (backend_stub.go) is a
// pure-Go fake that satisfies the same contract so tests and the
// wider voicego tree build on hosts without libespeak-dev.
//
// All methods on backend MUST be called from the serializer goroutine
// EXCEPT cancel(), which fires from the watchdog goroutine — see
// DESIGN_PHASE2.md §2.8. The backend implementation is responsible
// for making cancel() safe to call from a non-serializer thread.
//
// Per-request scratch (the ringbuffer, the callback context) is
// owned by a synthHandle returned from synth(); the serializer
// releases it via release(). The consumer reads bytes from the same
// handle. See DESIGN_PHASE2.md §2.6.
type backend interface {
	// init performs one-shot setup. For libespeak that is
	// espeak_Initialize + espeak_SetSynthCallback. Called once by
	// engineImpl.Init.
	init(buflenMS int, voiceDataPath string) error

	// terminate releases backend resources. Called once by
	// engineImpl.Close after the serializer goroutine has stopped
	// accepting new work.
	terminate() error

	// listVoices returns the engine's voice catalogue. lang is a
	// BCP-47 filter; empty means "all voices". Called from
	// engineImpl.Voices / Languages; the engine takes its serializer
	// mutex around the call so backends MAY read process-global
	// libespeak state freely.
	listVoices(lang string) ([]voiceInfo, error)

	// setVoice loads the named voice into libespeak's
	// process-global state. Called by the serializer's critical
	// section.
	setVoice(name string) error

	// setParams updates espeak's rate/pitch/volume parameters in
	// the process-global state. Engine-native units (rate wpm,
	// pitch 0..99, volume 0..200).
	setParams(rate, pitch, volume int) error

	// synth begins synthesizing text and returns a per-request
	// handle. The handle's ringbuffer is fed by the backend's
	// internal worker thread (espeak's synth thread, or the stub's
	// drainer goroutine).
	//
	// synth blocks until espeak_Synth returns (i.e. it queued the
	// utterance into espeak's synth thread). The consumer drains
	// the ringbuffer on a separate goroutine, and the serializer
	// waits for synchronize() to return before releasing the
	// handle.
	synth(text string) (synthHandle, error)

	// synchronize blocks the serializer until the in-flight synth
	// completes (eos seen) OR cancel was called. For libespeak this
	// wraps espeak_Synchronize.
	synchronize() error

	// cancel aborts the in-flight synth from outside the
	// serializer goroutine. Called by the watchdog when ctx fires.
	// Real backend: espeak_Cancel. Stub: drainer terminates ASAP.
	// Safe to call concurrently with synth/synchronize on the
	// serializer side — that's the entire point.
	cancel() error

	// release frees per-request scratch (ringbuffer memory, the
	// callback context). Called by the serializer after the
	// consumer has signalled done OR after cancel + synchronize
	// returned.
	release(h synthHandle)
}

// cancelObserver is an OPTIONAL backend capability used only by the
// stub backend for testability. When a backend implements it, the
// engine notifies it at the exact instants it opens (armCancel) and
// closes (disarmCancel) the per-request cancel-guard window, so the
// stub's "is a cancel allowed right now?" view is identical to the
// engine guard's. The real libespeak backend does NOT implement this
// — the hooks are pure test instrumentation and a no-op in production.
//
// Lives on its own interface (rather than on backend) so the
// production seam stays minimal and the real backend carries zero
// instrumentation overhead.
type cancelObserver interface {
	markWindowOpen()
	markWindowClose()
}

// synthHandle is the per-request scratch the backend owns. The
// consumer goroutine reads bytes via read; the engine asks eos to
// know when the producer is done. The backend creates one handle per
// synth() call and frees it via release.
//
// The handle is opaque — the engine never inspects its fields, only
// passes it back to the backend and uses its read/eos/dropped
// methods.
type synthHandle interface {
	// read drains up to len(dst) bytes from the per-request
	// ringbuffer into dst. Returns the byte count copied (0 if
	// empty). Called from the consumer goroutine.
	read(dst []byte) int

	// eos returns true once the producer has signalled "synthesis
	// complete" (in libespeak: wav==NULL on the callback). The
	// consumer exits when (eos && empty).
	eos() bool

	// empty returns true when the ringbuffer holds zero bytes.
	// Consumer uses this together with eos to know when to exit.
	empty() bool

	// dropped returns the cumulative count of bytes the producer
	// had to drop because the ringbuffer was full. Should be 0 in
	// normal operation; non-zero is a sign the consumer fell
	// behind.
	dropped() uint64
}

// voiceInfo is the backend-shape view of one espeak voice. The engine
// converts these to engine.Voice values; this intermediate type keeps
// the backend interface free of the engine package and so allows the
// stub backend to live without a build cycle on the upstream
// engine.Voice schema.
type voiceInfo struct {
	Name     string
	Language string
	Variant  string
	Gender   string
}

// primaryLanguage extracts the primary BCP-47 tag from espeak's
// `languages` field. espeak encodes that field as a sequence of
// (priority byte, NUL-terminated name) pairs terminated by a final NUL
// (see espeak speak_lib.h espeak_VOICE.languages). A C.GoString of the
// field therefore yields e.g. "\x05en" — a leading priority byte
// (values 0–7, lower = better match) followed by the tag. We strip any
// leading control byte and return the clean tag.
func primaryLanguage(raw string) string {
	for len(raw) > 0 && raw[0] < 0x20 {
		raw = raw[1:]
	}
	return raw
}

// The build-tag-selected backend constructor lives in
// backend_stub.go / backend_espeak.go as defaultBackend(logger).
// engineImpl.New calls it directly — no factory type indirection
// because there is only one selection axis (the build tag).
