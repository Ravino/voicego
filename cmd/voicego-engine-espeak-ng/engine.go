package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
	enginesdk "voicego/pkg/sdk/engine"
)

// engineName is the engine id advertised in EngineInfo.name. MUST equal the
// <name> in the binary "voicego-engine-<name>" (SPEC_V2 §4.1) — the host rejects
// a mismatch.
const engineName = "espeak-ng"

// pluginVersion is the semver of this plugin BINARY.
const pluginVersion = "1.0.0"

// consumerPoll is the cadence at which the Synthesize goroutine polls the
// per-request ringbuffer when it is momentarily empty (the producer is between
// callback batches). 100 µs keeps the producer-to-consumer handoff well below
// the synth-start budget: a 1 ms poll added ~0.4–0.5 ms median to espeak-ng
// first-chunk latency (perf report 2026-12-25). The loop only sleeps when the
// ringbuffer is empty; a non-empty ringbuffer is drained without sleeping.
const consumerPoll = 100 * time.Microsecond

// espeakEngine is the backend-agnostic EngineService implementation (it
// implements enginesdk.Engine). libespeak-ng is process-global (Reentrant=false,
// SharingShared), so synthesis is serialised through a single serializer
// goroutine that owns the backend's global handle for the engine's lifetime.
//
// Owns:
//   - the backend (real libespeak-ng or stub) — opened in init, closed in
//     Shutdown.
//   - the serializer goroutine — one per engine. Spawn: init. Stop: Shutdown
//     closes quitCh; the serializer drains pending commands with ErrClosed and
//     exits.
//   - the cached catalog (built once in init; read-only thereafter).
type espeakEngine struct {
	logger  *slog.Logger
	backend backend
	cfg     *parsedConfig

	libVersion string   // backend.version(), cached in init
	sampleRate uint32   // native espeak-ng PCM rate, from backend.init
	catalog    *catalog // built once in init; read-only

	// mu serialises the per-request critical section (voice swap, params, synth,
	// synchronize, release). Held across one full synth lifecycle, making
	// engine-level parallelism = 1 to match libespeak-ng's process-global state.
	mu sync.Mutex

	// cancelMu + activeCmd + pendingCmds form the generation guard gating
	// backend.cancel (the Phase-2 watchdog-cancel-race lesson) PLUS the wider
	// cancel-in-setup window (2026-06-07 fix for the silent-wedge / cancelTotal=0
	// race). DELIBERATELY a separate lock from mu: the serializer holds mu
	// across the whole in-flight synth, and Cancel interrupts it from OUTSIDE,
	// so it can never take mu.
	//
	// activeCmd   — the cmd currently inside its espeak-ng C mutation window
	//               (between armCancel/disarmCancel). Cancel calls backend.cancel
	//               only when activeCmd matches.
	// pendingCmds — the WIDER set: every cmd registered between Synthesize
	//               creating it (BEFORE cmdCh send) and its consumerDone close.
	//               Captures the setup window where the serializer has not yet
	//               armed the C mutation window but a Cancel must still be
	//               observed (otherwise the cancel is silently dropped and the
	//               cancelTotal counter under-counts; on the real backend the
	//               next synth can pick up stale state).
	cancelMu    sync.Mutex
	activeCmd   *synthCmd
	pendingCmds map[*synthCmd]struct{}

	cmdCh          chan *synthCmd
	quitCh         chan struct{}
	serializerDone chan struct{}

	closed  atomic.Bool
	started atomic.Bool

	// chunkBuf is the per-engine scratch the Synthesize consumer reads ringbuffer
	// bytes into. Safe to share: synthesis is serialised, so at most one
	// Synthesize is draining at a time.
	chunkBuf []byte

	// PART 0 / Fix #3 diagnostic counters (2026-06-03). Bumped from the SDK
	// dispatch points; surfaced via a periodic Debug line in serializerLoop so
	// the journal carries cumulative totals after each transient SSIP cell. The
	// owner's params-matrix harness greps them to confirm the cancel-during-
	// synth race hypothesis. Counters are NEVER load-bearing on the hot path;
	// reads are best-effort atomic, no fences.
	synthTotal  atomic.Uint64 // Synthesize enqueue count (per-process lifetime)
	cancelTotal atomic.Uint64 // Cancel calls that found activeCmd != nil

	// lastVoiceLoaded caches the most recent resolveVoice() result actually
	// handed to backend.prepare's voice argument. Guarded by e.mu (the
	// serializer holds e.mu across the whole serveCmd critical section, so
	// reads + writes here are naturally inside that span — no extra lock).
	//
	// PURPOSE — protocol-churn fix (2026-06-08): Orca's canonical SDF
	// (speechdispatcherfactory.py:_set_family) pushes BOTH `SET LANGUAGE`
	// AND `SET SYNTHESIS_VOICE` on every ACSS.FAMILY change. A dropdown
	// navigation over N language entries with the SAME voice name therefore
	// arrives at the plugin as N SynthRequests carrying the same resolved
	// voice token. Without this cache, every SPEAK calls
	// espeak_ng_SetVoiceByName / SetVoiceByProperties unconditionally on a
	// process-global libespeak-ng (the comment in serveCmd already notes
	// SetVoiceByName is idempotent), which (a) wastes one C-API call per
	// synth and (b) feeds the P1 espeak-ng death hypothesis where repeated
	// voice loads at high rate eventually wedge libespeak-ng-1.52.
	//
	// COUNTER-COUNTERPART: voicego-orca's apply() already filters at the
	// SSIP wire (factory.py:395 — name unchanged → no SET SYNTHESIS_VOICE),
	// so for voicego-orca clients the dispatcher never sees the duplicate
	// in the first place. This cache is the equivalent filter for the
	// canonical-Orca path that we cannot edit (the canonical SDF lives
	// outside our repo).
	//
	// Behaviour: when the resolved voice equals lastVoiceLoaded, serveCmd
	// passes "" to backend.prepare — the backend contract defines empty
	// voice as "keep current", so SetVoice is skipped while setParams is
	// still applied (per-SPEAK rate/pitch/volume may differ even when the
	// voice does not). The first resolveVoice result is always loaded
	// (lastVoiceLoaded starts ""), and Shutdown is the only state-clearing
	// path — process-global libespeak-ng state survives session/client
	// teardown, so the cache stays valid across them.
	lastVoiceLoaded string

	// lastPunctuation / lastCapitals cache the effective espeakPUNCTUATION /
	// espeakCAPITALS modes applied to process-global state so per-request SET
	// overrides only call the C library when the mode actually changes. They
	// start at the plugin config defaults applied in init(). Touched only by
	// the serializer goroutine.
	lastPunctuation int
	lastCapitals    int

	// soundIconsDir is the validated optional SOUND_ICON directory (empty when
	// unset or missing). Read-only after init.
	soundIconsDir string
}

// synthCmd is one queued command for the serializer goroutine. The serializer
// owns it from cmdCh receive through release. All inner channels are buffered-1
// one-shot signals.
type synthCmd struct {
	ctx context.Context
	req *enginev1.SynthRequest

	// handleCh delivers the per-request synthHandle from the serializer to the
	// Synthesize goroutine (the consumer).
	handleCh chan synthHandle
	// readyErr signals "setup complete": the serializer sends the setup error,
	// or nil on success.
	readyErr chan error
	// consumerDone is closed by the Synthesize goroutine once it has finished
	// draining (eos+empty, or ctx cancel). The serializer waits on it before
	// release so the handle's backing memory outlives the consumer.
	consumerDone chan struct{}

	// trace is the diagnostic first-chunk-latency trace context (nil unless
	// VOICEGO_TRACE_FIRSTCHUNK=1 was set at process start). Threaded from
	// Synthesize through serveCmd/consume so every stage stamps the same id.
	trace *traceCtx

	// cancelCh is closed exactly once by Cancel (or Shutdown) when this cmd
	// has been targeted for cancellation. The serializer selects on it at every
	// stage of setup so a cancel arriving BEFORE armCancel still aborts cleanly
	// (no setVoice / no prepare / no synth). Closing is guarded by cancelOnce
	// so a concurrent ctx-fired-AND-Cancel pair is safe. Reads use a non-
	// blocking select; no lock needed (close is atomic + observable).
	cancelCh   chan struct{}
	cancelOnce sync.Once
}

var _ enginesdk.Engine = (*espeakEngine)(nil)

// newEngine constructs the engine over the build-tag-selected backend. It does
// NOT call espeak-ng; init() does.
func newEngine(cfg *parsedConfig, logger *slog.Logger) *espeakEngine {
	if logger == nil {
		logger = slog.Default()
	}
	return &espeakEngine{
		logger:         logger,
		backend:        defaultBackend(logger),
		cfg:            cfg,
		libVersion:     "unknown",
		cmdCh:          make(chan *synthCmd),
		quitCh:         make(chan struct{}),
		serializerDone: make(chan struct{}),
		chunkBuf:       make([]byte, defaultRingbufferCap),
		pendingCmds:    make(map[*synthCmd]struct{}),
	}
}

// init initialises the backend (espeak_ng_Initialize etc.), caches the version
// + native rate + voice catalogue, applies the static config params, then spawns
// the serializer goroutine. Called once by main BEFORE Serve so an init failure
// prevents the handshake. Returns an error that main turns into a non-zero exit.
func (e *espeakEngine) init() error {
	// Declare the variant-overlay policy BEFORE backend.init so the catalog
	// build (espeak_ListVoices filter) honours it. Default cfg.voiceSet is
	// "curated" (~20 variants per language) keeping Orca's Voice Family
	// dropdown responsive; "full" exposes every !v/ overlay (~104 per lang).
	e.backend.setVariantPolicy(e.cfg.voiceSet == voiceSetCurated)
	rate, err := e.backend.init(e.cfg.buflenMS, e.cfg.voiceDataPath)
	if err != nil {
		return err
	}
	if rate <= 0 {
		return fmt.Errorf("%w: backend returned non-positive sample rate %d", ErrEspeakInit, rate)
	}
	e.sampleRate = uint32(rate)
	if v := e.backend.version(); v != "" {
		e.libVersion = v
	}
	// Apply the plugin config defaults to process-global state once. Gap is
	// static; punctuation/capitals are the operator defaults used when the
	// client has not issued SET PUNCTUATION / SET CAP_LET_RECOGN (the serializer
	// applies explicit per-request overrides when they change).
	if err := e.backend.setGap(e.cfg.wordGap); err != nil {
		return fmt.Errorf("%w: %w", ErrEspeakInit, err)
	}
	if err := e.backend.setPunctuation(e.cfg.punctuation); err != nil {
		return fmt.Errorf("%w: %w", ErrEspeakInit, err)
	}
	if err := e.backend.setCapitals(e.cfg.capitals); err != nil {
		return fmt.Errorf("%w: %w", ErrEspeakInit, err)
	}
	e.lastPunctuation = e.cfg.punctuation
	e.lastCapitals = e.cfg.capitals
	if dir := e.cfg.soundIconsDir; dir != "" {
		if st, serr := os.Stat(dir); serr == nil && st.IsDir() {
			e.soundIconsDir = dir
		} else {
			e.logger.Warn("espeak-ng: sound_icons_dir is not a readable directory; SOUND_ICON will speak names as text",
				"dir", dir, "err", serr)
		}
	}
	// Build the catalogue NOW (espeak-ng cannot enumerate voices before init).
	// No serializer is running yet and no Synthesize can race, so the
	// process-global state is ours alone — read it directly without mu.
	infos, err := e.backend.listVoices("")
	if err != nil {
		return fmt.Errorf("espeak-ng: build catalogue: %w", err)
	}
	e.catalog = newCatalog(infos, e.sampleRate)

	// Spawn serializer. Owner: this engine. Stop: Shutdown closes quitCh; the
	// serializer drains cmdCh with ErrClosed and exits, closing serializerDone.
	// Observation point: serializerLoop's for-select.
	go e.serializerLoop()
	e.started.Store(true)
	return nil
}

// Info implements enginesdk.Engine. The SDK stamps protocol/sdk versions; we
// supply identity + caps + default format.
func (e *espeakEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  pluginVersion,
		LibraryVersion: e.libVersion,
		Caps: &enginev1.Capabilities{
			SupportsCancel:       true,
			SupportsIndexMarks:   true,
			SupportsSsml:         true,
			SupportsProgress:     false,
			ReentrantSynthesis:   false, // process-global libespeak-ng
			SharingMode:          enginev1.SharingMode_SHARING_SHARED,
			SupportsPunctuation:  true,
			SupportsCapLetRecogn: true,
			SupportsPitchRange:   true,
			SupportsVoiceType:    true,
			SupportsSpelling:     true,
		},
		DefaultFormat: enginev1.PCMFormat_PCM_S16LE,
		// v2.0.3 (Bug #6): report the plugin's per-config defaults so voicegod's
		// catalog-aware fallback can substitute a valid voice when the client
		// requests one outside this plugin's catalog.
		DefaultVoice:       e.cfg.defaultVoice,
		DefaultLanguage:    e.cfg.defaultLanguage,
		DefaultPunctuation: e.cfg.defaultPunctuation, // v1.3 (ProtocolMinor 3)
	}, nil
}

// Languages implements enginesdk.Engine (cached, lock-free).
func (e *espeakEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return e.catalog.listLanguages(), nil
}

// Voices implements enginesdk.Engine (cached, lock-free). language is a wire
// code; "" = all voices.
func (e *espeakEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.catalog.listVoices(language), nil
}

// Validate implements enginesdk.Engine (SPEC_V2 §7.1 cascade). Empty
// voice+language validates the engine overall (catalogue non-empty). A supplied
// voice/language is checked against the cached catalogue with an actionable
// detail/missing payload.
func (e *espeakEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()

	if voice == "" && lang == "" {
		if len(e.catalog.listVoices("")) == 0 {
			return &enginev1.ValidationResult{
				Valid:   false,
				Detail:  "espeak-ng: empty voice catalogue (check voice_data_path)",
				Missing: []string{"espeak-ng-data voices"},
			}, nil
		}
		return &enginev1.ValidationResult{Valid: true}, nil
	}

	var missing []string
	if lang != "" && !e.catalog.hasLanguage(lang) {
		missing = append(missing, "language "+lang)
	}
	if voice != "" && !e.catalog.hasVoice(voice) {
		missing = append(missing, "voice "+voice)
	}
	if len(missing) > 0 {
		return &enginev1.ValidationResult{
			Valid:   false,
			Detail:  fmt.Sprintf("espeak-ng: not in catalogue: voice=%q language=%q", voice, lang),
			Missing: missing,
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

// Synthesize implements enginesdk.Engine. The SDK calls it per stream goroutine;
// it does NOT serialise concurrent calls, so we serialise via the serializer
// goroutine here. This goroutine plays the CONSUMER role: it enqueues the synth,
// waits for setup, then drains the per-request ringbuffer and pushes each batch
// to the SDK Sink (which forwards on the gRPC stream — backpressure, not drop).
func (e *espeakEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if e.closed.Load() {
		return ErrClosed
	}
	// Fix #3 diagnostics: cumulative synth count + the matching cancel count
	// at this synth's arrival. Useful for the params-matrix harness: a
	// transient-SSIP cell that goes silent leaves a journal line showing
	// (synth_total, cancel_total) at the moment of the silent synth, which
	// pinpoints whether a Cancel from the just-closed previous client raced
	// with this Synthesize's setup.
	n := e.synthTotal.Add(1)
	// PART 0 breadcrumb (Layer 2): wire shape the plugin received from voicegod.
	// Pairs with Layer 1 ("voicegod: SPEAK resolved") and Layer 3
	// ("espeak-ng: setVoice → C library") for end-to-end traceability.
	e.logger.Debug("espeak-ng: received SynthRequest",
		"voice", req.GetVoice(),
		"lang", req.GetLanguage(),
		"text_len", len(req.GetText()),
		"synth_total", n,
		"cancel_total", e.cancelTotal.Load(),
	)
	tr := newTraceCtx(n, req.GetText(), e.sampleRate)
	tr.stage1(e.logger, "synth_enter")
	cmd := &synthCmd{
		ctx:          ctx,
		req:          req,
		handleCh:     make(chan synthHandle, 1),
		readyErr:     make(chan error, 1),
		consumerDone: make(chan struct{}),
		trace:        tr,
		cancelCh:     make(chan struct{}),
	}

	// Register pending BEFORE the cmdCh send so a Cancel arriving while we are
	// blocked on enqueue OR before the serializer dequeues observes this cmd
	// (closes cancelCh, bumps cancelTotal). The matching deregister runs on
	// every return path below.
	e.registerPending(cmd)
	defer e.deregisterPending(cmd)

	// Enqueue. Block on backpressure but respect ctx + shutdown.
	select {
	case e.cmdCh <- cmd:
		tr.stage1(e.logger, "cmd_enqueued")
	case <-ctx.Done():
		return ctx.Err()
	case <-e.quitCh:
		return ErrClosed
	}

	// Wait for the serializer to kick off backend.synth (nil) or report setup
	// failure. The serializer always sends exactly once on readyErr.
	if err := <-cmd.readyErr; err != nil {
		return err
	}

	// Setup succeeded: drain the handle. The serializer has sent the handle on
	// handleCh (buffered 1) before signalling ready, so this receives at once.
	var h synthHandle
	select {
	case h = <-cmd.handleCh:
	case <-ctx.Done():
		// ctx fired between ready and here; still receive the handle the
		// serializer sent so it is not leaked, then signal done so the
		// serializer can release + synchronize.
		h = <-cmd.handleCh
	}

	consumeErr := e.consume(ctx, h, sink, req, cmd.trace, cmd)

	// WEDGE GUARD (2026-06-08 — live-bug fix for the 43-minute synth-stuck-in-C
	// shape observed on owner's pid 662601). When consume returns abnormally
	// (ctx cancel from the SSIP client disconnecting, or a Sink/gRPC error) the
	// producer side may still be parked inside voicego_rb_write_blocking with
	// no consumer to drain it. The serializer is then stuck forever on
	// backend.synchronize() at the next loop iteration → engine wedge. Raise
	// the ringbuffer cancel flag here so the C producer breaks out promptly
	// and synchronize() can complete. cancel() is safe to call from this
	// goroutine (the realBackend uses an atomic ringbuffer flag, never
	// espeak_ng_Cancel from a non-executor thread). On the clean-eos path
	// (consumeErr == nil) we skip it — the synth already finished by itself.
	if consumeErr != nil {
		if cerr := e.backend.cancel(); cerr != nil {
			e.logger.Warn("espeak-ng: producer-abort cancel returned error", "err", cerr)
		}
	}

	// Tell the serializer the consumer has stopped touching the handle. The
	// serializer waits on this before backend.release, guaranteeing the handle's
	// backing memory outlives the consumer.
	close(cmd.consumerDone)

	return consumeErr
}

// consume drains the per-request ringbuffer + mark queue and pushes to the SDK
// Sink in causal order, until eos+empty (clean) or ctx cancel / a Sink error.
// The Sink's WritePCM forwards onto the gRPC stream and BLOCKS under HTTP/2 flow
// control; that backpressure propagates back through the C ringbuffer's blocking
// write to pace espeak-ng's worker — no audio is dropped.
//
// Returns nil on clean completion (the SDK ends the stream with EOF), ctx.Err()
// on cancel, the native synth status error when the synchronous C synth returned
// non-OK, or the Sink error verbatim (fails the gRPC stream, §1.6).
//
// SILENT-SYNTH GUARD: for non-empty input text the consume loop sniffs the
// produced PCM for the libespeak-ng silent-synth failure modes and converts
// them into ErrSilentSynth so voicegod surfaces them as SSIP 502 instead of
// "speech complete" on a silent client. Two shapes are detected:
//
//  1. ZERO-BYTES: producer signalled EOS without ever delivering a PCM byte
//     (the original Debian-13 / espeak-ng-1.52 silent-EOF reproducer where
//     SetVoiceByName accepts a display-name voice but Synthesize emits
//     nothing).
//  2. ZERO-AMPLITUDE: producer delivered PCM bytes but every S16 sample is
//     at or below silenceMaxAbs across the whole utterance — the stateful
//     corruption reproducer where libespeak-ng-1.52 emits real-length WAV
//     after ~50 voice swaps but every sample is zero. silenceMinBytes
//     (~10 ms @ 22050 Hz mono S16LE) avoids over-firing on a leading
//     run of zeros from a slow-starting synth.
//
// Both shapes WARN-log with voice / lang / text_len / framesWritten /
// maxAbsPCM before returning. The guard does NOT fire for legitimately empty
// text (req.Text == "" after preprocess) and does NOT fire on a normal sine
// — sineS16's 2000-amplitude tone is two orders of magnitude above the
// threshold.
const (
	// silenceMaxAbs is the per-utterance |sample| ceiling under which we
	// declare the synth silent. 100 / 32768 ≈ 0.3 % of full scale — well
	// below human-audible, comfortably above quantization noise on any
	// reasonable synth.
	silenceMaxAbs int16 = 100
	// silenceMinBytes is the byte count below which we suppress the
	// zero-amplitude guard (a short leading run of zeros from a slow-start
	// synth is not the bug we're hunting). 4 KiB ≈ ~93 ms at 22050 Hz mono
	// S16LE — plenty of evidence either way.
	silenceMinBytes int64 = 4 * 1024
)

func (e *espeakEngine) consume(ctx context.Context, h synthHandle, sink enginesdk.Sink, req *enginev1.SynthRequest, tr *traceCtx, cmd *synthCmd) error {
	if h == nil {
		return nil
	}
	buf := e.chunkBuf
	var framesWritten int64 // total bytes successfully handed to sink.WritePCM
	var maxAbsPCM int16     // peak |sample| over the whole utterance
	firstRBSeen := false
	firstWriteSeen := false
	cancelCh := (<-chan struct{})(nil)
	if cmd != nil {
		cancelCh = cmd.cancelCh
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cmd != nil && cmd.cancelled() {
			return context.Canceled
		}
		// Flush pending marks BEFORE PCM so an INDEX MARK precedes the audio
		// that follows it (causal order, §2.4). The SDK's Sink.Mark flushes any
		// buffered PCM first, preserving order on the wire.
		for {
			m, ok := h.popMark()
			if !ok {
				break
			}
			if m.Name == "" {
				continue
			}
			if err := sink.Mark(m.Name); err != nil {
				return err
			}
		}

		n := h.read(buf)
		if n > 0 {
			if !firstRBSeen {
				tr.stageBytes(e.logger, "first_rb_read", n)
				firstRBSeen = true
			}
			// Track peak amplitude across the utterance for the zero-amplitude
			// guard. Walk the chunk as S16LE (even byte count is invariant —
			// the ringbuffer never returns half-samples). Inlined sample-peak
			// scan is single-pass over `n` bytes; no allocation.
			if peak := chunkMaxAbsS16LE(buf[:n]); peak > maxAbsPCM {
				maxAbsPCM = peak
			}
			// WritePCM may block under gRPC flow control; that is the desired
			// backpressure path. The native rate/channels(1)/format(S16LE) ride
			// every chunk (§2.1).
			if !firstWriteSeen {
				tr.stageBytes(e.logger, "first_write_pcm", n)
				firstWriteSeen = true
			}
			if err := sink.WritePCM(buf[:n], e.sampleRate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			framesWritten += int64(n)
			continue // drain greedily while bytes are available
		}

		if h.eos() && h.empty() {
			// Drain any marks that landed at/after the final PCM byte.
			for {
				m, ok := h.popMark()
				if !ok {
					break
				}
				if m.Name == "" {
					continue
				}
				if err := sink.Mark(m.Name); err != nil {
					return err
				}
			}
			// Cancellation wins over any native status error: a user cancel can
			// make espeak_ng_Synthesize return non-OK, which must surface as
			// CANCELED, not as an engine failure.
			if err := ctx.Err(); err != nil {
				return err
			}
			if cmd != nil && cmd.cancelled() {
				return context.Canceled
			}
			// Wait for the native synth call to return so its final status is
			// recorded: a malformed synth may deliver the final wav==NULL callback
			// (setting eos) and only afterwards return a non-OK status. Checking
			// the status before the silent-synth guard means a real synth failure
			// surfaces as ErrEspeakSynth rather than only as ErrSilentSynth.
			select {
			case <-h.statusDone():
			case <-ctx.Done():
				return ctx.Err()
			case <-cancelCh:
				return context.Canceled
			}
			if err := h.statusErr(); err != nil {
				return err
			}
			// Silent-synth guard: fail loudly so voicegod surfaces SSIP 502
			// rather than confirming "speech complete" on a silent client.
			text := req.GetText()
			// SET VOLUME -100 maps to espeak volume 0: silence is what the
			// client asked for, not a corrupted synthesizer, so it must not
			// become a bare 502 after BEGIN.
			intentionalSilence := mapParamsWithRate(req.GetRate(), req.GetPitch(), req.GetVolume(), e.cfg.rateAxis).Volume <= espeakVolumeMin
			if text != "" && !intentionalSilence {
				// Shape 1: zero bytes — the original display-name reproducer.
				if framesWritten == 0 {
					e.logger.Warn("espeak-ng: silent-synth guard fired (zero bytes)",
						"voice", req.GetVoice(),
						"language", req.GetLanguage(),
						"text_len", len(text),
						"ssml", req.GetSsml(),
						"utterance_id", req.GetUtteranceId(),
						"frames_written", framesWritten,
						"max_abs_pcm", maxAbsPCM,
					)
					return fmt.Errorf("%w (voice=%q, lang=%q, text_len=%d, frames=%d, max_abs=%d)",
						ErrSilentSynth, req.GetVoice(), req.GetLanguage(), len(text), framesWritten, maxAbsPCM)
				}
				// Shape 2: bytes flowed but every sample is silence (stateful
				// libespeak-ng-1.52 corruption). Require a substantive byte
				// count first so a short slow-start prefix doesn't false-fire.
				if framesWritten >= silenceMinBytes && maxAbsPCM <= silenceMaxAbs {
					e.logger.Warn("espeak-ng: silent-synth guard fired (zero amplitude)",
						"voice", req.GetVoice(),
						"language", req.GetLanguage(),
						"text_len", len(text),
						"ssml", req.GetSsml(),
						"utterance_id", req.GetUtteranceId(),
						"frames_written", framesWritten,
						"max_abs_pcm", maxAbsPCM,
					)
					return fmt.Errorf("%w (voice=%q, lang=%q, text_len=%d, frames=%d, max_abs=%d)",
						ErrSilentSynth, req.GetVoice(), req.GetLanguage(), len(text), framesWritten, maxAbsPCM)
				}
			}
			return nil
		}

		// Ringbuffer momentarily empty but producer not done — brief poll.
		select {
		case <-time.After(consumerPoll):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// chunkMaxAbsS16LE returns the peak |sample| seen in a chunk of little-endian
// S16 PCM. Caller guarantees the chunk size is even (the ringbuffer never
// returns half-samples). Single-pass, no allocations — hot path safe.
//
// Note: math.MinInt16 (-32768) has no positive counterpart in int16; we treat
// it as math.MaxInt16 so |s| is well-defined without an int32 cast on every
// step.
func chunkMaxAbsS16LE(b []byte) int16 {
	var peak int16
	for i := 0; i+1 < len(b); i += 2 {
		s := int16(b[i]) | int16(b[i+1])<<8
		var a int16
		switch {
		case s == -32768:
			a = 32767
		case s < 0:
			a = -s
		default:
			a = s
		}
		if a > peak {
			peak = a
		}
	}
	return peak
}

// Cancel implements enginesdk.Engine (SPEC_V2 §2.3). It is best-effort and
// generation-guarded. The cancel reaches into TWO windows:
//
//  1. SETUP window — any cmd in pendingCmds (registered at Synthesize time,
//     before cmdCh send; deregistered after consumerDone). Cancel closes the
//     cmd's cancelCh so the serializer aborts BEFORE running setVoice / prepare
//     / synth. This is the 2026-06-07 fix for the cancel-in-setup race: the
//     pre-fix shape silently dropped cancels arriving before the serializer
//     dequeued, under-counting cancelTotal and (on the real backend) letting
//     subsequent voice swaps race with stale C state.
//  2. C-MUTATION window — activeCmd (between armCancel / disarmCancel inside
//     serveCmd). When activeCmd matches we ALSO call backend.cancel so
//     espeak-ng's worker unwinds promptly (the ringbuffer's cancelled flag
//     unblocks voicego_rb_write_blocking).
//
// utteranceID matching is best-effort: a match on EITHER window with the
// supplied id (or any cmd if id == "") counts. The SDK ALSO cancels the
// Synthesize ctx, so the consume loop stops regardless.
func (e *espeakEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	// Fix #3 diagnostics + 2026-06-07 wiring: bump cancelTotal on EVERY Cancel
	// RPC arrival. The counter now reflects "the engine observed a Cancel call",
	// which is the load-bearing event for the cancel-during-synth race
	// hypothesis AND the deterministic counter the cancel-in-setup regression
	// test asserts on. The pre-fix shape (increment only on activeCmd match)
	// was racy: Cancel can legitimately fire before serveCmd dequeues the cmd,
	// leaving the counter at 0 even when the wiring was correct.
	n := e.cancelTotal.Add(1)

	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()

	matched := false
	for cmd := range e.pendingCmds {
		if utteranceID != "" && cmd.req.GetUtteranceId() != "" &&
			cmd.req.GetUtteranceId() != utteranceID {
			continue
		}
		// A second Cancel for a cmd already targeted (same utterance ID) is a
		// no-op and reports accepted=false: once cancelled, the utterance is no
		// longer in flight. This also closes the conformance race where the
		// client observes stream termination (local ctx cancel) just before the
		// server handler runs its deferred deregisterPending.
		select {
		case <-cmd.cancelCh:
			continue
		default:
		}
		// cancelOnce makes the close idempotent against the ctx-fired-AND-
		// Cancel-called pair; Synthesize's defer never closes cancelCh, only
		// Cancel + Shutdown do, so a single close per cmd is the invariant.
		cmd.cancelOnce.Do(func() { close(cmd.cancelCh) })
		matched = true
	}

	if !matched {
		// Nothing in flight (already done, or never seen). Match historical
		// (false, nil) shape — callers treat this as "no-op cancel".
		e.logger.Debug("espeak-ng: cancel arrived with no pending cmd",
			"cancel_total", n, "utterance_id", utteranceID)
		return false, nil
	}

	e.logger.Debug("espeak-ng: cancel firing",
		"cancel_total", n,
		"synth_total", e.synthTotal.Load(),
		"utterance_id", utteranceID,
		"active_in_c", e.activeCmd != nil,
	)

	// Only call backend.cancel if a cmd is currently inside its espeak-ng C
	// mutation window AND matches the utteranceID. Calling cancel outside that
	// window is a no-op (espeak_ng_Cancel is documented "no effect if no
	// synthesis"), but skipping the C round-trip when we know nothing is in
	// flight is the safer default and avoids touching C state during a setup
	// race with a future synth.
	if e.activeCmd != nil {
		if utteranceID == "" || e.activeCmd.req.GetUtteranceId() == "" ||
			e.activeCmd.req.GetUtteranceId() == utteranceID {
			if err := e.backend.cancel(); err != nil {
				e.logger.Warn("espeak-ng: cancel returned error", "err", err)
			}
		}
	}
	return true, nil
}

// registerPending adds cmd to the pending set. Called by Synthesize before
// cmdCh send so a Cancel arriving on the SETUP window has something to observe.
func (e *espeakEngine) registerPending(cmd *synthCmd) {
	e.cancelMu.Lock()
	e.pendingCmds[cmd] = struct{}{}
	e.cancelMu.Unlock()
}

// deregisterPending removes cmd from the pending set. Idempotent; called on
// every Synthesize return path via defer.
func (e *espeakEngine) deregisterPending(cmd *synthCmd) {
	e.cancelMu.Lock()
	delete(e.pendingCmds, cmd)
	e.cancelMu.Unlock()
}

// cmdCancelled is the non-blocking poll Synthesize / serveCmd use to short-
// circuit when the cmd has been targeted by Cancel.
func (cmd *synthCmd) cancelled() bool {
	select {
	case <-cmd.cancelCh:
		return true
	default:
		return false
	}
}

// Shutdown implements enginesdk.Engine. Stops the serializer goroutine then
// terminates the backend. Idempotent.
func (e *espeakEngine) Shutdown(_ context.Context) error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(e.quitCh)
	if e.started.Load() {
		select {
		case <-e.serializerDone:
		case <-time.After(5 * time.Second):
			e.logger.Warn("espeak-ng: serializer did not exit within 5s of Shutdown")
		}
	}
	return e.backend.terminate()
}

// serializerLoop is the single-goroutine event loop sequencing commands into
// the backend for the engine's lifetime. Post-threadfix the real backend
// routes every libespeak-ng call through its own CGoExecutor, so the
// serialiser's own OS thread does NOT have to be the libespeak-ng thread.
// We still LockOSThread the serialiser because:
//
//   - It pins a stable TID for the engine's command-dispatch path, which
//     test instrumentation (stub backend's per-hook TID capture) relies on
//     to assert one-thread-per-engine semantics without needing a real
//     CGoExecutor.
//   - It costs effectively nothing — one goroutine, no contention.
//   - Belt-and-braces against any future backend that takes the serialiser
//     thread as authoritative.
//
// Owner: this engine. Stop: Shutdown closes quitCh; the loop drains pending
// commands with ErrClosed and exits, closing serializerDone via defer.
func (e *espeakEngine) serializerLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(e.serializerDone)

	for {
		select {
		case cmd := <-e.cmdCh:
			e.serveCmd(cmd)
		case <-e.quitCh:
			e.drainCmdCh()
			return
		}
	}
}

// serveCmd is the per-request critical section. e.mu is held across the entire
// span — voice swap, params, synth, synchronize, release — honouring the one-
// mutex invariant. On setup failure readyErr carries the error and the consumer
// is never engaged. On success readyErr=nil and the Synthesize goroutine drains
// the handle in parallel; serveCmd blocks on synchronize() then waits for
// consumerDone before release.
func (e *espeakEngine) serveCmd(cmd *synthCmd) {
	cmd.trace.stage1(e.logger, "serializer_dequeue")
	if err := cmd.ctx.Err(); err != nil {
		// SILENT-FAIL diagnostic (2026-06-07): the dispatcher cancelled this
		// SPEAK's stream BEFORE the serializer dequeued it — the C synth never
		// runs, no 701 BEGIN ever fires. Log loudly when this fires so the
		// ordering-trace harness sees pattern C (Go-side ordering bug) cleanly.
		if traceEnabled.Load() && cmd.trace != nil {
			e.logger.Info("trace.firstchunk", "id", cmd.trace.id,
				"stage", "serveCmd_ctx_already_cancelled",
				"err", err.Error())
		}
		cmd.readyErr <- err
		return
	}
	// Cancel-in-setup short-circuit #1 (2026-06-07): a Cancel that arrived
	// between Synthesize creating the cmd and the serializer dequeueing it
	// closed cancelCh. Honour it BEFORE taking e.mu / arming / touching the C
	// API — no C work runs, no state mutates, the next synth starts clean.
	if cmd.cancelled() {
		cmd.readyErr <- context.Canceled
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// Open the espeak-ng mutation window BEFORE the first espeak-ng call
	// (setVoice mutates global voice state). Until disarmCancel runs, Cancel may
	// legitimately fire backend.cancel for THIS cmd. Disarm on EVERY exit path.
	e.armCancel(cmd)

	// Cancel-in-setup short-circuit #2: re-poll after arming — a Cancel could
	// have raced between the pre-mu check and armCancel. The same
	// "no-prepare-no-synth" contract applies.
	if cmd.cancelled() {
		e.disarmCancel(cmd)
		cmd.readyErr <- context.Canceled
		return
	}

	// Resolve the wire (voice, language) pair into the SetVoiceByName argument.
	// On Debian 13 / espeak-ng 1.52 the display name catalog hits the
	// silent-synth bug, so resolveVoice prefers the BCP-47 lang code whenever
	// the catalog confirms voice + lang refer to the same voice. See
	// resolveVoice's doc-comment for the empirical reproducer.
	//
	// G5 precedence: explicit Voice > VOICE_TYPE > language default > plugin
	// default. When the client set VOICE_TYPE and no explicit voice, the host
	// leaves Voice empty and we select via espeak_SetVoiceByProperties.
	var selection voiceSelection
	cacheKey := ""
	if cmd.req.GetVoice() == "" && cmd.req.GetVoiceType() != "" {
		langTok := espeakLangToken(cmd.req.GetLanguage())
		if langTok == "" {
			langTok = espeakLangToken(e.cfg.defaultLanguage)
		}
		selection = voiceSelection{
			Language:  langTok,
			VoiceType: strings.ToLower(strings.TrimSpace(cmd.req.GetVoiceType())),
		}
		cacheKey = "type:" + selection.Language + ":" + selection.VoiceType
	} else {
		voice := e.resolveVoice(cmd.req.GetVoice(), cmd.req.GetLanguage())
		selection = voiceSelection{Name: voice}
		cacheKey = voice
	}

	// Fix #3 hypothesis (a) (2026-06-03): the voice load and parameter updates
	// are BATCHED into a single backend.prepare call so they run as one
	// indivisible Submit on the executor's pinned thread. The previous shape
	// (setVoice Submit → setParams Submit → synth Submit) had an inter-Submit
	// goroutine yield gap; the params-matrix transient-SSIP run reproduced
	// silence in that window, hypothesised to be a libespeak-ng-1.52 race
	// between an in-flight voice swap and a concurrent Cancel from a just-
	// closed previous SSIP session. The batched prepare collapses three
	// executor hops into two and closes the window between voice + params.
	//
	// Voice-cache short-circuit (2026-06-08): when the resolved voice equals
	// the most recent one we actually loaded, hand prepare an EMPTY voice
	// string. backend.prepare's contract treats "" as "keep current voice",
	// so SetVoice is skipped while setParams still runs (per-SPEAK rate /
	// pitch / volume may differ even when the voice does not). This is the
	// plugin-side counterpart to voicego-orca's apply() filter — and it is
	// what saves the canonical Orca SDF case where _set_family pushes both
	// SET LANGUAGE and SET SYNTHESIS_VOICE on every ACSS.FAMILY change. See
	// the lastVoiceLoaded field doc-comment for the full protocol rationale
	// and the cross-link to the P1 espeak-ng death hypothesis.
	prepareSel := selection
	if cacheKey != "" && cacheKey == e.lastVoiceLoaded {
		prepareSel = voiceSelection{}
	}
	np := mapParamsForRequest(cmd.req.GetRate(), cmd.req.GetPitch(), cmd.req.GetVolume(),
		cmd.req.GetPitchRange(), e.cfg.rateAxis, e.cfg.pitchRangeBaseline)
	prepareErr := e.backend.prepare(prepareSel, np)
	if prepareErr != nil && selection.VoiceType != "" && errors.Is(prepareErr, ErrVoiceNotFound) {
		// G5 precedence: explicit Voice > VOICE_TYPE > language default >
		// plugin default. An unresolved symbolic type (e.g. a language whose
		// catalogue has no matching gender, or an unknown language returning
		// legacy EE_NOT_FOUND) must not abort the utterance; fall back to the
		// language default, then the plugin default, then keep the current
		// library voice.
		baseErr := prepareErr
		recovered := false
		for _, cand := range e.fallbackVoiceSelections(cmd.req.GetLanguage()) {
			trialSel := cand
			trialKey := cand.Name
			if trialKey == e.lastVoiceLoaded {
				trialSel = voiceSelection{}
			}
			if err := e.backend.prepare(trialSel, np); err == nil {
				e.logger.Warn("espeak-ng: VOICE_TYPE unresolved; falling back to language/default voice",
					"voice_type", selection.VoiceType,
					"language", cmd.req.GetLanguage(),
					"fallback", cand.Name,
					"err", baseErr)
				selection = cand
				cacheKey = trialKey
				prepareSel = trialSel
				prepareErr = nil
				recovered = true
				break
			}
		}
		if !recovered {
			if err := e.backend.prepare(voiceSelection{}, np); err == nil {
				e.logger.Warn("espeak-ng: VOICE_TYPE unresolved; no language/plugin default voice, keeping current voice",
					"voice_type", selection.VoiceType,
					"language", cmd.req.GetLanguage(),
					"err", baseErr)
				selection = voiceSelection{}
				cacheKey = ""
				prepareSel = voiceSelection{}
				prepareErr = nil
			}
		}
	}
	if prepareErr != nil {
		e.disarmCancel(cmd)
		cmd.readyErr <- prepareErr
		return
	}
	// Update the cache only on a successful load. A failed prepare leaves
	// libespeak-ng's process-global voice state at whatever it was — possibly
	// the previously-loaded voice, possibly something undefined — so we keep
	// lastVoiceLoaded unchanged and let the next SPEAK retry the load.
	if cacheKey != "" && (prepareSel.Name != "" || prepareSel.VoiceType != "") {
		e.lastVoiceLoaded = cacheKey
	}
	cmd.trace.stage1(e.logger, "prepare_done")

	// G2/G3: apply per-request punctuation/capitals only when the effective
	// mode changed. Unsupported builds degrade with a WARN (the backend logs);
	// never fail the utterance for a display preference.
	if mode := mapPunctuation(cmd.req.GetPunctuation(), e.cfg.punctuation); mode != e.lastPunctuation {
		if err := e.backend.setPunctuation(mode); err != nil {
			// Leave the cache at the previous applied mode so the next
			// request retries the setter instead of assuming it landed.
			e.logger.Warn("espeak-ng: applying punctuation mode failed; continuing", "mode", mode, "err", err)
		} else {
			e.lastPunctuation = mode
		}
	}
	if mode := mapCapLetRecogn(cmd.req.GetCapLetRecogn(), e.cfg.capitals, e.cfg.capitalPitchRise); mode != e.lastCapitals {
		if err := e.backend.setCapitals(mode); err != nil {
			e.logger.Warn("espeak-ng: applying capitals mode failed; continuing", "mode", mode, "err", err)
		} else {
			e.lastCapitals = mode
		}
	}

	// Cancel-in-setup short-circuit #3: cancel may have raced INTO prepare. The
	// C state was mutated (voice + params loaded) but no synthesis ran yet — the
	// next synth's prepare will reload its own voice/params (espeak-ng's
	// SetVoiceByName is idempotent w.r.t. previous loads), so dropping out here
	// is clean.
	if cmd.cancelled() {
		e.disarmCancel(cmd)
		cmd.readyErr <- context.Canceled
		return
	}

	if cmd.req.GetSpelling() && cmd.req.GetSsml() && cmd.req.GetKind() == enginev1.UtteranceKind_UTTERANCE_KIND_TEXT {
		e.logger.Debug("espeak-ng: SPELLING not applied to SSML utterance")
	}
	synthText, synthSSML := prepareUtteranceText(cmd.req.GetText(), cmd.req.GetSsml(),
		cmd.req.GetSpelling(), cmd.req.GetKind(), e.soundIconsDir)
	h, err := e.backend.synthTrace(synthText, synthSSML, cmd.trace, e.logger)
	if err != nil {
		e.disarmCancel(cmd)
		cmd.readyErr <- err
		return
	}
	cmd.trace.stage1(e.logger, "backend_synth_return")

	// Hand the handle to the consumer, then signal success. After this the
	// Synthesize goroutine drains h in parallel with synchronize() below.
	cmd.handleCh <- h
	cmd.readyErr <- nil

	// Block until espeak-ng finishes (or cancel fires). Holding e.mu across
	// synchronize is what makes engine parallelism = 1.
	if syncErr := e.backend.synchronize(); syncErr != nil {
		e.logger.Warn("espeak-ng: synchronize returned error", "err", syncErr)
	}

	// Close the mutation window: espeak-ng has finished touching global state.
	e.disarmCancel(cmd)

	// Wait for the consumer to drain + stop touching the handle before freeing
	// its backing memory.
	<-cmd.consumerDone
	e.backend.release(h)
}

// bcp47Like matches the conservative subset of BCP-47 tags the espeak-ng
// catalogue advertises as Voice.language (the WIRE-code dimension): 2-or-3
// letter primary tag plus zero or more 1..8-character alphanumeric subtags,
// lowercase only (espeak-ng emits "ru", "en", "en-us", "fr-fr", "es-419",
// "cmn", "en-us-nyc", "en-gb-x-gbclan", "chr-us-qaaa-x-west"). The pattern
// serves two purposes:
//
//  1. In resolveVoice it gates the "pass through verbatim" branch — a wire
//     `voice` field that already looks like a BCP-47 tag is forwarded unchanged
//     instead of being treated as a display name.
//  2. In realBackend.setVoice / prepare it gates the SELECTOR choice. A
//     BCP-47-shaped token is handed to espeak_ng_SetVoiceByProperties with the
//     `languages` field set (the only path that resolves dialect tags like
//     "en-gb" / "fr-fr" — verified 2026-06-07: SetVoiceByName matches only the
//     voice file path and returns ENS_VOICE_NOT_FOUND for those tags even
//     though they appear in espeak_ListVoices's Language column, because no
//     `gmw/en-gb` / `roa/fr-fr` file exists on disk; SetVoiceByProperties
//     honours espeak-ng's internal language-priority resolver and returns the
//     correct voice every time). Everything that does NOT match (display
//     names like "Russian", "French (France)", and the legacy voice-file
//     identifiers) keeps the SetVoiceByName path.
//
// Must NEVER match a display name — the regex is intentionally strict
// (lowercase-only, short primary tag). Callers pass espeak-native lower-case
// tokens; canonical wire tags are normalized first via espeakLangToken.
var bcp47Like = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{1,8})*$`)

// espeakLangToken converts a BCP-47 wire tag into the lower-case internal token
// form espeak-ng accepts as SetVoiceByProperties/BY-NAME language input. It
// canonicalizes first (so "en_us" / "EN-us" -> "en-US") and then lower-cases
// the whole tag ("en-US" -> "en-us", "es-419" -> "es-419", "en-US-nyc" ->
// "en-us-nyc"). Idempotent over callers that already pass internal tokens.
func espeakLangToken(tag string) string {
	return strings.ToLower(apitypes.NormalizeLanguageTag(tag))
}

// fallbackVoiceSelections returns the G5 language-default and plugin-default
// voice selections to try when a symbolic VOICE_TYPE cannot be resolved by
// espeak_SetVoiceByProperties. The result is ordered and de-duplicated.
func (e *espeakEngine) fallbackVoiceSelections(language string) []voiceSelection {
	out := make([]voiceSelection, 0, 2)
	add := func(name string) {
		if name == "" {
			return
		}
		for _, s := range out {
			if s.Name == name {
				return
			}
		}
		out = append(out, voiceSelection{Name: name})
	}
	if language != "" {
		add(e.resolveVoice("", language))
	}
	add(e.resolveVoice("", ""))
	return out
}

// resolveVoice picks the SetVoiceByName argument from the wire (voice,
// language) pair, preferring the BCP-47 language identifier over the catalog
// display name on this platform.
//
// PER-PLATFORM UNSAFETY (Debian 13 / espeak-ng 1.52, verified 2026-06):
// espeak_ng_SetVoiceByName accepts the human-readable display name (e.g.
// "Russian", "English") with ENS_OK and NO ENS_VOICE_NOT_FOUND — but the
// subsequent espeak_ng_Synthesize for some such names emits ZERO PCM bytes
// and signals EOS, masquerading as success. Reproduced standalone on the CLI:
//
//	espeak-ng -v Russian "тест" --stdout  →  silent WAV (44-byte header only)
//	espeak-ng -v ru      "тест" --stdout  →  ~96 KiB of real audio
//
// The BCP-47 identifier is the path that actually synthesizes. resolveVoice
// therefore prefers the lang field over the voice display name whenever the
// catalog confirms they refer to the same voice. Plugins on platforms where
// display names DO synth fall through harmlessly: an unmatched voice is
// passed verbatim (legacy behaviour) and ENS_VOICE_NOT_FOUND still flows out
// as ErrVoiceNotFound.
//
// VARIANT HANDLING (2026-06-07, clean-name contract): the catalog encodes the
// !v/ overlays as Voice entries with a non-empty Variant field and a clean
// user-facing Name (e.g. {Name:"Alex", Variant:"Alex", Language:"ru"}). When
// the resolver sees the wire voice match such an entry under the requested
// lang, it returns "<lang>+<Variant>" — the espeak-ng-native form that
// espeak_ng_SetVoiceByName accepts (verified: `espeak-ng -v ru+Alex` and
// `-v en-us+f3` both synthesise the expected timbre). The "<base_display>+
// <variant>" form (e.g. "Russian+Alex") that prior versions emitted is NOT
// used — display-name+variant hits the same silent-synth hazard as the bare
// display name, while lang+variant is the safe wire form on this platform.
//
// Algorithm:
//  1. voice == "" && lang == "" → cfg.defaultVoice (engine fallback).
//  2. voice == ""               → lang verbatim (caller specified only a lang).
//  3. lang != "" AND catalog has voice under lang with non-empty Variant →
//     "<lang>+<Variant>" (variant-aware BCP-47 win).
//  4. lang != "" AND catalog has the voice under that lang (base voice,
//     Variant=="") → lang (BCP-47 win).
//  5. lang == "" AND voice looks BCP-47 (bcp47Like) → voice verbatim (already
//     in the safe form; no display-name risk).
//  6. else → voice verbatim (legacy fallback; behaviour unchanged for plugins
//     on hosts whose libespeak-ng synthesizes display names correctly).
func (e *espeakEngine) resolveVoice(voice, lang string) string {
	if voice == "" && lang == "" {
		return e.resolveNativeBase(e.cfg.defaultVoice)
	}
	if voice == "" {
		return espeakLangToken(lang)
	}
	if lang != "" && e.catalog != nil {
		if v := e.catalog.findVoice(lang, voice); v != nil {
			// Catalog confirms: lang and voice point at the same espeak-ng
			// voice. Return the matched catalogue entry's canonical language
			// in espeak-native lower-case (so canonical wire "en-US" resolves
			// to "en-us" even when the request was region-less "en"). If it
			// carries a Variant, reconstruct the "<lang>+<variant>" form
			// espeak-ng accepts; otherwise return the bare lang code (the only
			// token that reliably synthesizes for the base voice on this
			// platform).
			tag := espeakLangToken(v.GetLanguage())
			if tag == "" {
				tag = espeakLangToken(lang)
			}
			if vr := v.GetVariant(); vr != "" {
				return tag + "+" + vr
			}
			return tag
		}
	}
	if lang == "" {
		// A BCP-47-shaped wire token (canonical "en-US" or already-internal
		// "en-us" / "en-us-nyc") is passed on in safe espeak-native lower-case
		// form when the catalogue knows the language. Anything else (display
		// names, unknown tags) falls through verbatim.
		if nt := espeakLangToken(voice); bcp47Like.MatchString(nt) {
			if e.catalog == nil || e.catalog.hasLanguage(nt) {
				return nt
			}
		}
	}
	return e.resolveNativeBase(voice)
}

// resolveNativeBase restores the raw C-library display name for a sanitized
// base catalog name (for example "English_(America)" -> "English (America)").
// Language-scoped selections never rely on this mapping: resolveVoice has
// already returned the BCP-47 token (or "<lang>+<variant>") for those, which
// is the selector that reliably synthesizes.
func (e *espeakEngine) resolveNativeBase(voice string) string {
	if e.catalog != nil {
		if raw := e.catalog.nativeBaseName(voice); raw != "" {
			return raw
		}
	}
	return voice
}
func (e *espeakEngine) armCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	e.activeCmd = cmd
	e.cancelMu.Unlock()
}

// disarmCancel closes cmd's mutation window under cancelMu. After this a Cancel
// observes activeCmd != cmd and MUST NOT call backend.cancel.
func (e *espeakEngine) disarmCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	if e.activeCmd == cmd {
		e.activeCmd = nil
	}
	e.cancelMu.Unlock()
}

// voiceSelector encodes which espeak-ng entry point setVoice / prepare uses
// for a given resolved token. byLang / byNameWithDialectVariant / byName are
// mutually exclusive; exactly one field is true per non-empty token.
//
//	byLang  — bare BCP-47 tag (e.g. "en-gb"). Routed through
//	          SetVoiceByProperties(languages=tag), the only path that resolves
//	          dialect-only tags without an on-disk voice file.
//	byNameWithDialectVariant — composite "<bcp47-tag>+<variant>" (e.g.
//	          "en-gb+Alex"). SetVoiceByName fails ENS_VOICE_NOT_FOUND when the
//	          pre-+ segment has no voice file (the verified Debian 13 /
//	          espeak-ng 1.52 shape for en-gb / fr-fr / de-de). The real
//	          backend's two-step C helper SetVoiceByProperties(lang) →
//	          SetVoiceByName(<loaded identifier>+<variant>) recovers; see
//	          voicego_ng_set_voice_dialect_variant in backend_real.go. base
//	          and variant carry the split halves; the bare composite is
//	          preserved for the C call and logging.
//	byName  — everything else (display name, voice file id, "ru+Alex" form
//	          that SetVoiceByName already handles). Routed through
//	          SetVoiceByName verbatim.
//
// Lives in engine.go (build-tag free) so classifyVoiceToken is testable on
// the stub build — the routing decision is pure Go over the catalog-emitted
// token shape, not a C concern.
type voiceSelector struct {
	byLang                   bool
	byNameWithDialectVariant bool
	byName                   bool
	base                     string // <bcp47-tag> for the variant-on-dialect path
	variant                  string // <variant> for the variant-on-dialect path
}

// classifyVoiceToken decides which espeak-ng selector to use for the given
// resolved voice token. Pure function over the token + bcp47Like — no C
// state, no catalog lookup, deterministic.
//
// The composite "<bcp47-tag>+<variant>" form is routed through the dialect-
// variant recovery path ONLY when the pre-+ segment is itself a bare BCP-47
// tag (i.e. would otherwise need SetVoiceByProperties to load). A composite
// like "russian+Alex" or "default+f3" falls through to byName — the pre-+
// segment is a voice file name SetVoiceByName already accepts on its own.
func classifyVoiceToken(name string) voiceSelector {
	if name == "" {
		return voiceSelector{}
	}
	if bcp47Like.MatchString(name) {
		return voiceSelector{byLang: true}
	}
	if idx := strings.IndexByte(name, '+'); idx > 0 && idx < len(name)-1 {
		base := name[:idx]
		variant := name[idx+1:]
		if bcp47Like.MatchString(base) {
			return voiceSelector{
				byNameWithDialectVariant: true,
				base:                     base,
				variant:                  variant,
			}
		}
	}
	return voiceSelector{byName: true}
}

// selectorName labels which espeak-ng voice selector setVoice / prepare used
// for the Layer-3 breadcrumb. "lang" = SetVoiceByProperties(languages=...);
// "name" = SetVoiceByName(...); "dialect+variant" = the composite recovery
// path (SetVoiceByProperties then SetVoiceByName(<identifier>+<variant>)).
func selectorName(sel voiceSelector) string {
	switch {
	case sel.byLang:
		return "lang"
	case sel.byNameWithDialectVariant:
		return "dialect+variant"
	default:
		return "name"
	}
}

// drainCmdCh runs after quitCh fires: it returns ErrClosed on any queued
// commands' readyErr so callers don't park forever.
func (e *espeakEngine) drainCmdCh() {
	for {
		select {
		case cmd := <-e.cmdCh:
			cmd.readyErr <- ErrClosed
		default:
			return
		}
	}
}
