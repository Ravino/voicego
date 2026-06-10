package main

// backend is the narrow FFI seam separating the engine's goroutine topology
// (the serializer + the per-request consumer that pushes to the gRPC Sink) from
// the librhvoice C API. The real backend (backend_real.go) drives librhvoice
// under the rhvoice_real build tag; the default backend (backend_stub.go) is a
// pure-Go fake satisfying the same contract so the binary builds + tests on CI
// hosts without librhvoice-dev. The EngineService impl (engine.go) is IDENTICAL
// for both — only the backend differs.
//
// DIVERGENCE FROM espeak-ng (cmd/voicego-engine-espeak-ng/backend.go): RHVoice
// has NO process-global SetVoice / SetParameter. The voice profile + rate/pitch/
// volume + punctuation/capitals are passed PER MESSAGE in RHVoice_synth_params.
// So synth() takes the whole synthRequest (text + voice + native params) rather
// than separate setVoice / setParams calls, and there is no setGap/setPunctuation
// /setCapitals on the seam (those ride per-message too). Everything else — the
// serializer/consumer topology, the per-request ringbuffer with backpressure,
// the generation-guarded cancel — is the proven espeak-ng shape.
//
// Threading contract: all methods are called from the SINGLE serializer
// goroutine EXCEPT cancel(), which fires from the Synthesize/control goroutine.
// The backend implementation makes cancel() safe to call from a non-serializer
// thread (the real backend uses a ringbuffer cancel flag, NOT a cross-thread
// RHVoice mutation — see backend_real.go).
type backend interface {
	// init performs one-shot engine setup: RHVoice_new_tts_engine with the
	// configured data_path and the registered C callbacks (set_sample_rate /
	// play_speech / process_mark). Called once by rhvoiceEngine.init before
	// Serve. dataPath is the file-based RHVoice data directory (voices/ +
	// languages/); empty selects librhvoice's compiled-in default.
	init(dataPath string) error

	// terminate releases the RHVoice engine (RHVoice_delete_tts_engine). Called
	// once by rhvoiceEngine.Shutdown after the serializer goroutine has stopped.
	terminate() error

	// version returns the wrapped library version string (RHVoice_get_version on
	// the real backend, a constant on the stub). Safe to call post-init.
	version() string

	// listVoices returns the engine's voice catalogue. lang filters by wire code
	// ("" = all). Called from rhvoiceEngine.init under exclusive access (no
	// serializer running yet). RHVoice reports the wire language code + country +
	// gender per voice directly via RHVoice_get_voices.
	listVoices(lang string) ([]voiceInfo, error)

	// synth begins synthesizing req and returns a per-request handle whose
	// ringbuffer is fed by the backend's worker (RHVoice_speak on a LockOSThread-
	// pinned worker goroutine, or the stub's producer). synth returns once the
	// worker is running; the consumer drains the handle while the serializer waits
	// for synchronize().
	synth(req synthRequest) (synthHandle, error)

	// synchronize blocks the serializer until the in-flight synth completes
	// (RHVoice_speak returned) OR cancel was called.
	synchronize() error

	// cancel aborts the in-flight synth from OUTSIDE the serializer goroutine.
	// Sets the ringbuffer cancel flag so play_speech returns 0 and RHVoice_speak
	// unwinds. Safe to call concurrently with synth/synchronize on the serializer
	// side.
	cancel() error

	// release frees per-request scratch after the consumer has drained and the
	// serializer has synchronized.
	release(h synthHandle)
}

// synthRequest is the backend-shape input to synth(). It carries the resolved
// RHVoice voice-profile name and the RHVoice-NATIVE (already mapped) params.
// Kept distinct from enginev1.SynthRequest so the stub backend has no build
// dependency on the proto request schema, exactly as the espeak-ng backend's
// nativeParams isolates espeak-ng units.
type synthRequest struct {
	// Text is the UTF-8 input text.
	Text string
	// SSML reports whether Text is SSML (RHVoice_message_ssml vs _text).
	SSML bool
	// Voice is the RHVoice voice-profile name (e.g. "Aleksandr"); empty leaves
	// RHVoice to pick a default.
	Voice string
	// Rate / Pitch / Volume are RHVoice absolute_* values in [-1, 1] (0 = the
	// voice's own default), the output of mapParams.
	Rate   float64
	Pitch  float64
	Volume float64
	// Punctuation / Capitals are RHVoice native enum values (RHVoice_punctuation_*
	// / RHVoice_capitals_*) from the plugin config.
	Punctuation int
	Capitals    int
}

// synthHandle is the per-request scratch the backend owns. The consumer
// goroutine reads PCM via read and drains marks via popMark; eos/empty report
// completion. sampleRate surfaces the rate RHVoice REPORTED for this synth via
// the set_sample_rate callback — the Variant C hinge: the engine stamps each
// AudioChunk with this rather than a hardcoded constant.
type synthHandle interface {
	// read drains up to len(dst) bytes of S16LE PCM into dst from the per-request
	// ringbuffer. Returns the byte count copied (0 if empty).
	read(dst []byte) int

	// eos reports whether the producer signalled "synthesis complete"
	// (RHVoice_speak returned). The consumer exits when eos && empty && no
	// pending marks.
	eos() bool

	// empty reports whether the ringbuffer holds zero bytes.
	empty() bool

	// dropped returns the cumulative bytes abandoned after a cancel (0 on the
	// normal path).
	dropped() uint64

	// sampleRate returns the rate (Hz) RHVoice reported for THIS synth via the
	// set_sample_rate callback. 0 until the callback has fired; the engine falls
	// back to the catalogue default rate while it is 0 (the first read happens
	// after the first play_speech, by which point set_sample_rate has run, so in
	// practice it is always populated before any PCM is stamped).
	sampleRate() uint32

	// popMark drains one pending INDEX MARK event. Returns the mark + true if one
	// was available; the zero mark + false otherwise.
	popMark() (markEvent, bool)
}

// markEvent is the backend-shape view of one RHVoice process_mark event. The
// engine maps it to an AudioChunk IndexMark.
type markEvent struct {
	// Name is the SSML <mark name="..."/> identifier. Empty names are dropped.
	Name string
	// OffsetBytes is the PCM byte offset within the utterance where the mark
	// fires (bytes produced so far at the instant RHVoice reported the mark).
	OffsetBytes int
}

// voiceInfo is the backend-shape view of one RHVoice voice. Name is the RHVoice
// voice-profile name (handed straight to RHVoice_synth_params.voice_profile);
// Language is the WIRE code RHVoice reports directly ("ru", "en"); Country is
// the optional region code ("RU", "US").
type voiceInfo struct {
	Name     string
	Language string
	Country  string
	Gender   string
}

// defaultRingbufferCap is the per-request ringbuffer size in bytes. 16 KiB ≈
// 8 K samples ≈ 170 ms of S16LE mono @ 24000 Hz — comfortably larger than any
// single RHVoice play_speech batch and well above the first-chunk budget. MUST
// be a power of two (the ringbuffer's mask-based wrap relies on it).
const defaultRingbufferCap = 16 * 1024
