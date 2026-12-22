package main

// backend is the narrow FFI seam separating the engine's goroutine topology
// (the serializer + the per-request consumer that pushes to the gRPC Sink) from
// the classic libespeak C API. The real backend (backend_real.go) drives
// libespeak under the espeak_real build tag; the default backend
// (backend_stub.go) is a pure-Go fake satisfying the same contract so the binary
// builds + tests on CI hosts without libespeak-dev. The EngineService impl
// (engine.go) is IDENTICAL for both — only the backend differs.
//
// Threading contract (carried over from the proven Phase-2/espeak-ng design):
// all methods are called from the SINGLE serializer goroutine EXCEPT cancel(),
// which fires from the Synthesize/control goroutine. The backend implementation
// makes cancel() safe to call from a non-serializer thread (the real backend
// sets a per-utterance ringbuffer cancel flag that both breaks the worker's
// backpressure wait and makes the synth callback return 1 to abort synthesis;
// it does not call espeak_Cancel — see backend_real.go).
//
// Per-request scratch (the ringbuffer, the callback context) is owned by a
// synthHandle returned from synth(); the serializer releases it via release().
// The consumer reads bytes + marks from the same handle.
type backend interface {
	// init performs one-shot process setup: espeak_Initialize
	// (AUDIO_OUTPUT_RETRIEVAL) + espeak_SetSynthCallback. Returns the native PCM
	// rate (Hz) classic espeak emits (espeak_Initialize returns it directly).
	// Called once by espeakEngine.init before Serve.
	init(buflenMS int, voiceDataPath string) (sampleRate int, err error)

	// terminate releases backend resources (espeak_Terminate). Called once by
	// espeakEngine.Shutdown after the serializer goroutine has stopped.
	terminate() error

	// version returns the wrapped library version string (espeak_Info on the real
	// backend, a constant on the stub). Safe to call post-init.
	version() string

	// listVoices returns the engine's voice catalogue. lang filters by wire code
	// ("" = all). Called from espeakEngine.init under exclusive access (no
	// serializer running yet), so it may read process-global state freely.
	listVoices(lang string) ([]voiceInfo, error)

	// setVoice loads the named voice into libespeak's process-global state.
	// Called by the serializer's critical section. "" keeps the current voice.
	setVoice(name string) error

	// setParams updates rate/pitch/volume/range in espeak's process-global state,
	// in engine-NATIVE units (rate wpm, pitch 0..100, volume 0..200, range
	// 0..100). Called by the serializer's critical section. The real backend
	// records the values (rate/pitch/volume ride SSML <prosody>); Range is
	// applied separately via setRange when it changes.
	setParams(p nativeParams) error

	// setRange applies espeakRANGE (0..100) via espeak_SetParameter. Called by
	// the serializer only when the mapped PITCH_RANGE value changes, because a
	// classic SetParameter call blocks ~50 ms.
	setRange(mode int) error

	// setVoiceByType selects a voice via espeak_SetVoiceByProperties from the
	// SSIP symbolic VOICE_TYPE token (male1..child_female) and language token.
	setVoiceByType(lang, voiceType string) error

	// setGap sets the inter-word gap in 10ms units (espeakWORDGAP). 0 = default.
	setGap(gap10ms int) error

	// setPunctuation / setCapitals set espeakPUNCTUATION / espeakCAPITALS in
	// process-global state. Pass-through ints in espeak's native domain. UNLIKE
	// espeak-ng, classic espeak accepts both directly. Called at init with the
	// config default and per request only when the effective mode changes.
	setPunctuation(mode int) error
	setCapitals(mode int) error

	// synth begins synthesizing text (UTF-8; ssml selects espeakSSML) and returns
	// a per-request handle whose ringbuffer is fed by the backend's worker. synth
	// returns once the worker is running; the consumer drains the handle while the
	// serializer waits for synchronize().
	synth(text string, ssml bool) (synthHandle, error)

	// synchronize blocks the serializer until the in-flight synth completes (eos)
	// OR cancel was called (espeak_Synchronize-equivalent).
	synchronize() error

	// cancel aborts the in-flight synth from OUTSIDE the serializer goroutine.
	// Safe to call concurrently with synth/synchronize on the serializer side.
	cancel() error

	// release frees per-request scratch after the consumer has drained and the
	// serializer has synchronized.
	release(h synthHandle)
}

// synthHandle is the per-request scratch the backend owns. The consumer goroutine
// reads PCM via read and drains marks via popMark; eos/empty report completion.
type synthHandle interface {
	// read drains up to len(dst) bytes of S16LE PCM into dst from the per-request
	// ringbuffer. Returns the byte count copied (0 if empty).
	read(dst []byte) int

	// eos reports whether the producer signalled "synthesis complete"
	// (wav==NULL on the callback). The consumer exits when eos && empty && no
	// pending marks.
	eos() bool

	// empty reports whether the ringbuffer holds zero bytes.
	empty() bool

	// dropped returns the cumulative bytes abandoned after a cancel (0 on the
	// normal path).
	dropped() uint64

	// popMark drains one pending INDEX MARK event. Returns the mark + true if one
	// was available; the zero mark + false otherwise.
	popMark() (markEvent, bool)

	// statusErr returns the Go error for the native synth call's synchronous
	// status once the synth is done (nil on EE_OK). A rejected or malformed
	// synth that returns non-OK after/instead of the callback must reach the
	// consumer as an error, not a silent clean END.
	statusErr() error

	// statusDone returns a channel closed once the native synth call has
	// returned and its final status has been recorded (and eos published on a
	// non-OK status). The consumer waits on it after observing eos so a non-OK
	// status returned just after the callback's final wav==NULL is not lost.
	statusDone() <-chan struct{}
}

// markEvent is the backend-shape view of one classic espeak espeakEVENT_MARK.
// The engine maps it to an AudioChunk IndexMark.
type markEvent struct {
	// Name is the SSML <mark name="..."/> identifier. Empty names are dropped.
	Name string
	// OffsetBytes is the PCM byte offset within the utterance where the mark
	// fires (derived from espeak's audio_position ms × byte rate).
	OffsetBytes int
}

// voiceInfo is the backend-shape view of one classic espeak voice. Name is the
// engine-internal voice id (handed straight to espeak_SetVoiceByName); Language
// is the WIRE code (primaryLanguage already stripped of espeak's leading
// priority byte).
type voiceInfo struct {
	Name     string
	Language string
	Variant  string
	Gender   string
}

// nativeParams are classic espeak's parameters in native units, the output of
// mapParams. Each field is already clamped into espeak's accepted domain.
type nativeParams struct {
	Rate   int // espeakRATE, words-per-minute (80..450, default 175)
	Pitch  int // espeakPITCH, 0..100 (default 50)
	Volume int // espeakVOLUME, 0..200 (default 100)
	Range  int // espeakRANGE, 0..100 (default 50)
}

// (primaryLanguage + genderFromESpeak live in backend_real.go: they parse
// libespeak's C espeak_VOICE struct and are only meaningful in the real backend.
// The stub builds its voiceInfo catalogue directly.)

// defaultRingbufferCap is the per-request ringbuffer size in bytes. 8 KiB ≈
// 4 K samples ≈ 93 ms of S16LE mono @ 22050 Hz — comfortably larger than any
// single espeak callback batch and well above the first-chunk budget. MUST be a
// power of two (the ringbuffer's mask-based wrap relies on it).
const defaultRingbufferCap = 8 * 1024
