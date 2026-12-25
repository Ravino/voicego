package main

import (
	"context"
	"fmt"
	"log/slog"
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
const engineName = "rhvoice"

// pluginVersion is the semver of this plugin BINARY.
const pluginVersion = "1.0.2"

// defaultSampleRate is the rate advertised in EngineInfo/the catalogue BEFORE a
// synth's set_sample_rate callback reports the real rate. RHVoice emits 24000 Hz
// on Debian 13 (the Phase-4 STEP-0 probe; voice data ships 24000 model dirs).
// The PER-CHUNK rate (synthHandle.sampleRate, from set_sample_rate) is
// authoritative on the wire (§2.1) and overrides this on every PCM chunk — so
// hardcoding it here only sets the default-format/catalogue advertisement, NOT
// the streamed rate. This is the Variant C hinge: distinct from espeak-ng's
// 22050, both through one sink.
const defaultSampleRate = 24000

// consumerPoll is the cadence at which the Synthesize goroutine polls the
// per-request ringbuffer when it is momentarily empty (the producer is between
// callback batches). 100 µs keeps the producer-to-consumer handoff well below
// the synth-start budget: a 1 ms poll added ~0.4–0.5 ms median to first-chunk
// latency (perf report 2026-12-25). The loop only sleeps when the ringbuffer is
// empty; a non-empty ringbuffer is drained without sleeping.
const consumerPoll = 100 * time.Microsecond

// rhvoiceEngine is the backend-agnostic EngineService implementation (it
// implements enginesdk.Engine). RHVoice is process-shared per engine and was not
// proven concurrent-safe for RHVoice_speak (Reentrant=false, SharingShared), so
// synthesis is serialised through a single serializer goroutine that owns the
// backend's engine handle for the engine's lifetime — the proven espeak-ng
// topology.
//
// Owns:
//   - the backend (real librhvoice or stub) — opened in init, closed in
//     Shutdown.
//   - the serializer goroutine — one per engine. Spawn: init. Stop: Shutdown
//     closes quitCh; the serializer drains pending commands with ErrClosed and
//     exits.
//   - the cached catalog (built once in init; read-only thereafter).
type rhvoiceEngine struct {
	logger  *slog.Logger
	backend backend
	cfg     *parsedConfig

	libVersion string   // backend.version(), cached in init
	catalog    *catalog // built once in init; read-only

	// mu serialises the per-request critical section (synth, synchronize,
	// release). Held across one full synth lifecycle, making engine-level
	// parallelism = 1 to match RHVoice's per-engine shared state.
	mu sync.Mutex

	// cancelMu + activeCmd + pendingCmds form the generation guard gating
	// backend.cancel (the Phase-2 watchdog-cancel-race lesson) PLUS the wider
	// cancel-in-setup window (2026-06-07 fix for the silent-wedge race
	// observed during real-hw lang-switch storms). DELIBERATELY a separate lock
	// from mu: the serializer holds mu across the whole in-flight synth, and
	// Cancel interrupts it from OUTSIDE, so it can never take mu.
	//
	// activeCmd   — the cmd currently inside its RHVoice_speak C window
	//               (between armCancel/disarmCancel). Cancel calls backend.cancel
	//               only when activeCmd matches.
	// pendingCmds — the WIDER set: every cmd registered between Synthesize
	//               creating it (BEFORE cmdCh send) and its consumerDone close.
	//               Captures the setup window where the serializer has not yet
	//               armed the C window but a Cancel must still be observed so
	//               the next synth starts clean (silent-wedge post-storm:
	//               BEGIN emitted, no END, 0 PCM, self-recovered on subsequent
	//               fresh client SPEAK — root: cancel landing in setup mutated
	//               C-side cancellation state that the next synth picked up).
	cancelMu    sync.Mutex
	activeCmd   *synthCmd
	pendingCmds map[*synthCmd]struct{}

	// testSetupHook, when non-nil, is invoked by Synthesize after the cmd has
	// been added to pendingCmds and before it is sent on cmdCh. Test-only
	// ordering hook (nil in production, never set outside tests): it lets a
	// test deterministically place a Cancel inside the setup window without
	// relying on goroutine scheduling. Not part of the public engine API.
	testSetupHook func()

	cmdCh          chan *synthCmd
	quitCh         chan struct{}
	serializerDone chan struct{}

	closed  atomic.Bool
	started atomic.Bool

	// chunkBuf is the per-engine scratch the Synthesize consumer reads ringbuffer
	// bytes into. Safe to share: synthesis is serialised, so at most one
	// Synthesize is draining at a time.
	chunkBuf []byte

	// warner emits one-time warnings for unsupported/approximated params
	// (PITCH_RANGE, child voice types, unresolved voice_type).
	warner unsupportedKnobWarner

	// synthTotal / cancelTotal mirror the espeak-ng diagnostic counters
	// (Fix #3, 2026-06-03 + cancel-in-setup hardening, 2026-06-07). Best-effort
	// atomics; never load-bearing on the hot path. cancelTotal increments when
	// Cancel observes a live cmd in either window (pending OR active).
	synthTotal  atomic.Uint64
	cancelTotal atomic.Uint64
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

	// trace is the diagnostic-only first-chunk / ordering trace context. nil
	// when VOICEGO_TRACE_FIRSTCHUNK / VOICEGO_TRACE_ORDERING are off — every
	// trace helper is a nil-receiver no-op so the hot path is zero-cost.
	trace *traceCtx

	// cancelCh is closed exactly once by Cancel when this cmd has been
	// targeted for cancellation. The serializer selects on it at every stage
	// of setup so a cancel arriving BEFORE armCancel aborts cleanly (no
	// RHVoice_speak runs). cancelOnce makes the close idempotent against a
	// concurrent ctx-Done-AND-Cancel pair.
	cancelCh   chan struct{}
	cancelOnce sync.Once
}

var _ enginesdk.Engine = (*rhvoiceEngine)(nil)

// newEngine constructs the engine over the build-tag-selected backend. It does
// NOT call RHVoice; init() does.
func newEngine(cfg *parsedConfig, logger *slog.Logger) *rhvoiceEngine {
	if logger == nil {
		logger = slog.Default()
	}
	return &rhvoiceEngine{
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

// init initialises the backend (RHVoice_new_tts_engine), caches the version +
// voice catalogue, then spawns the serializer goroutine. Called once by main
// BEFORE Serve so an init failure prevents the handshake. Returns an error that
// main turns into a non-zero exit.
func (e *rhvoiceEngine) init() error {
	if err := e.backend.init(e.cfg.dataPath); err != nil {
		return err
	}
	if v := e.backend.version(); v != "" {
		e.libVersion = v
	}
	// Build the catalogue NOW (RHVoice cannot enumerate voices before the engine
	// is created). No serializer is running yet and no Synthesize can race, so the
	// backend's state is ours alone — read it directly without mu.
	infos, err := e.backend.listVoices("")
	if err != nil {
		return fmt.Errorf("rhvoice: build catalogue: %w", err)
	}
	if len(infos) == 0 {
		return fmt.Errorf("%w: empty voice catalogue (check data_path %q)", ErrRHVoiceInit, e.cfg.dataPath)
	}
	e.catalog = newCatalog(infos, defaultSampleRate)

	// Validate the configured default voice against the catalogue so a typo in
	// the plugin TOML fails the handshake (actionable) rather than ENS-style
	// failing the first SPEAK.
	if e.cfg.defaultVoice != "" && !e.catalog.hasVoice(e.cfg.defaultVoice) {
		return e.defaultVoiceError(e.cfg.defaultVoice)
	}

	// Spawn serializer. Owner: this engine. Stop: Shutdown closes quitCh; the
	// serializer drains cmdCh with ErrClosed and exits, closing serializerDone.
	// Observation point: serializerLoop's for-select.
	go e.serializerLoop()
	e.started.Store(true)
	return nil
}

// defaultVoiceError explains an unknown default_voice with the voices that are
// actually installed. RHVoice profile names are case-sensitive ("Bdl", not
// "BDL"), and English-only installations (rhvoice-english without a Russian
// voice package) cannot use the sample config's "Irina" default.
func (e *rhvoiceEngine) defaultVoiceError(configured string) error {
	voices := e.catalog.listVoices("")
	names := make([]string, 0, len(voices))
	suggestion := ""
	onlyEnglish := len(voices) > 0
	for _, v := range voices {
		name := v.GetName()
		names = append(names, name)
		if suggestion == "" && strings.EqualFold(name, configured) {
			suggestion = name
		}
		lang := strings.ToLower(v.GetLanguage())
		if lang != "en" && !strings.HasPrefix(lang, "en-") && !strings.HasPrefix(lang, "en_") {
			onlyEnglish = false
		}
	}
	suffix := ""
	if suggestion != "" {
		suffix += fmt.Sprintf(" (voice names are case-sensitive; did you mean %q?)", suggestion)
	}
	if onlyEnglish {
		suffix += " (only English voices are installed; install an RHVoice language package or set default_language = \"en\")"
	}
	return fmt.Errorf("%w: default_voice %q not in catalogue; available voices: %s%s",
		ErrRHVoiceInit, configured, strings.Join(names, ", "), suffix)
}

// Info implements enginesdk.Engine. The SDK stamps protocol/sdk versions; we
// supply identity + caps + default format.
func (e *rhvoiceEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  pluginVersion,
		LibraryVersion: e.libVersion,
		Caps: &enginev1.Capabilities{
			SupportsCancel:       true,
			SupportsIndexMarks:   true,
			SupportsSsml:         true,
			SupportsProgress:     false,
			ReentrantSynthesis:   false, // per-engine shared RHVoice state
			SharingMode:          enginev1.SharingMode_SHARING_SHARED,
			SupportsPunctuation:  true,
			SupportsCapLetRecogn: true,
			SupportsPitchRange:   false, // no native pitch-range parameter
			SupportsVoiceType:    true,  // gender matching; child_* age approximate
			SupportsSpelling:     true,  // plain-text rune pre-expansion; SSML skipped
		},
		DefaultFormat: enginev1.PCMFormat_PCM_S16LE,
		// v2.0.3 (Bug #6): report the plugin's per-config defaults so voicegod's
		// catalog-aware fallback can substitute a valid voice when the client
		// requests one outside this plugin's catalog (e.g. ESpeak-NG's "Russian"
		// being routed to RHVoice whose voices are person names like "Irina").
		DefaultVoice:       e.cfg.defaultVoice,
		DefaultLanguage:    e.cfg.defaultLanguage,
		DefaultPunctuation: e.cfg.defaultPunctuation, // v1.3 ("" for native default)
	}, nil
}

// Languages implements enginesdk.Engine (cached, lock-free).
func (e *rhvoiceEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return e.catalog.listLanguages(), nil
}

// Voices implements enginesdk.Engine (cached, lock-free). language is a wire
// code; "" = all voices.
func (e *rhvoiceEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.catalog.listVoices(language), nil
}

// Validate implements enginesdk.Engine (SPEC_V2 §7.1 cascade). Empty
// voice+language validates the engine overall (catalogue non-empty). A supplied
// voice/language is checked against the cached catalogue with an actionable
// detail/missing payload.
func (e *rhvoiceEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()

	if voice == "" && lang == "" {
		if len(e.catalog.listVoices("")) == 0 {
			return &enginev1.ValidationResult{
				Valid:   false,
				Detail:  "rhvoice: empty voice catalogue (check data_path)",
				Missing: []string{"RHVoice voices"},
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
			Detail:  fmt.Sprintf("rhvoice: not in catalogue: voice=%q language=%q", voice, lang),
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
func (e *rhvoiceEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if e.closed.Load() {
		return ErrClosed
	}
	// PART 0 breadcrumb (Layer 2): wire shape the plugin received from voicegod.
	// rhvoice has no setVoice C call (the voice profile is passed inline to
	// RHVoice_speak); the equivalent Layer 3 surface is the voice value logged
	// inside serveCmd just before backend.synth.
	n := e.synthTotal.Add(1)
	e.logger.Debug("rhvoice: received SynthRequest",
		"voice", req.GetVoice(),
		"lang", req.GetLanguage(),
		"text_len", len(req.GetText()),
		"synth_total", n,
		"cancel_total", e.cancelTotal.Load(),
	)
	tr := newTraceCtx(req.GetText())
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
	// (closes cancelCh, bumps cancelTotal). Deregister on every return path.
	e.registerPending(cmd)
	defer e.deregisterPending(cmd)

	// Test-only setup-window gate (see testSetupHook).
	if e.testSetupHook != nil {
		e.testSetupHook()
	}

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

	consumeErr := e.consume(ctx, h, sink, tr)

	// WEDGE GUARD (2026-06-08 — port of the espeak-ng consumer-exit producer-
	// abort fix to rhvoice). When consume returns abnormally (ctx cancel from
	// the SSIP client disconnecting, or a Sink/gRPC error) the producer side
	// (RHVoice_speak's play_speech callback) may still be parked inside
	// voicego_rb_write_blocking with no consumer to drain it. The serializer is
	// then stuck forever on backend.synchronize() at the next loop iteration →
	// engine wedge (the same shape that hit espeak-ng on owner's pid 662601,
	// the 43-minute synth-stuck-in-C). Raise the ringbuffer cancel flag here
	// so the C producer breaks out promptly and synchronize() can complete.
	// cancel() is safe to call from this (consumer) goroutine: the real
	// rhvoice backend uses an atomic ringbuffer cancel flag, NEVER an
	// RHVoice-internal cancel API from a non-serializer thread. On the clean-
	// eos path (consumeErr == nil) we skip it — the synth already finished.
	if consumeErr != nil {
		if cerr := e.backend.cancel(); cerr != nil {
			e.logger.Warn("rhvoice: producer-abort cancel returned error", "err", cerr)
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
// write to pace RHVoice's worker — no audio is dropped.
//
// VARIANT C: the per-chunk sample rate is read from the handle (the rate RHVoice
// reported via set_sample_rate), NOT hardcoded — so a voice reporting a
// non-default rate is streamed correctly and the sink resamples per chunk.
//
// Returns nil on clean completion (the SDK ends the stream with EOF), ctx.Err()
// on cancel, or the Sink error verbatim (fails the gRPC stream, §1.6).
func (e *rhvoiceEngine) consume(ctx context.Context, h synthHandle, sink enginesdk.Sink, tr *traceCtx) error {
	if h == nil {
		return nil
	}
	buf := e.chunkBuf
	firstRBSeen := false
	firstWriteSeen := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Flush pending marks BEFORE PCM so an INDEX MARK precedes the audio that
		// follows it (causal order, §2.4). The SDK's Sink.Mark flushes any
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
			// WritePCM may block under gRPC flow control; that is the desired
			// backpressure path. The RHVoice-REPORTED rate/channels(1)/format
			// (S16LE) ride every chunk (§2.1).
			if !firstWriteSeen {
				tr.stageBytes(e.logger, "first_write_pcm", n)
				firstWriteSeen = true
			}
			if err := sink.WritePCM(buf[:n], e.chunkRate(h), 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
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

// chunkRate returns the sample rate to stamp on the current chunk: the rate
// RHVoice reported for this synth via set_sample_rate (the authoritative
// per-stream rate, §2.1), falling back to the catalogue default until the
// callback has fired (it always fires before the first play_speech, so in
// practice the reported rate is set before any PCM is read).
func (e *rhvoiceEngine) chunkRate(h synthHandle) uint32 {
	if r := h.sampleRate(); r > 0 {
		return r
	}
	return defaultSampleRate
}

// Cancel implements enginesdk.Engine (SPEC_V2 §2.3). It is best-effort and
// generation-guarded. The cancel reaches into TWO windows:
//
//  1. SETUP window — any cmd in pendingCmds (registered at Synthesize time,
//     before cmdCh send; deregistered after consumerDone). Cancel closes the
//     cmd's cancelCh so the serializer aborts BEFORE running RHVoice_speak.
//     This is the 2026-06-07 fix for the post-storm silent-wedge: pre-fix
//     a cancel landing in the setup window touched no state but the next
//     synth's setup could still pick up partial RHVoice state, manifesting
//     as BEGIN-with-no-PCM-no-END (caller stuck waiting for END).
//  2. C-WINDOW — activeCmd (between armCancel / disarmCancel inside
//     serveCmd). When activeCmd matches we ALSO call backend.cancel so
//     RHVoice_speak unwinds promptly via the ringbuffer cancelled flag.
//
// utteranceID matching is best-effort: a match on EITHER window with the
// supplied id (or any cmd if id == "") counts. The SDK ALSO cancels the
// Synthesize ctx, so the consume loop stops regardless.
func (e *rhvoiceEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	// 2026-06-07 wiring: bump cancelTotal on EVERY Cancel RPC arrival. The
	// counter is the deterministic "engine saw a Cancel call" diagnostic the
	// regression test asserts on; counting only matches was racy because Cancel
	// can fire before the Synthesize goroutine reaches registerPending.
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
		cmd.cancelOnce.Do(func() { close(cmd.cancelCh) })
		matched = true
	}

	if !matched {
		e.logger.Debug("rhvoice: cancel arrived with no pending cmd",
			"cancel_total", n, "utterance_id", utteranceID)
		return false, nil // nothing in flight (unknown/already done)
	}

	e.logger.Debug("rhvoice: cancel firing",
		"cancel_total", n,
		"synth_total", e.synthTotal.Load(),
		"utterance_id", utteranceID,
		"active_in_c", e.activeCmd != nil,
	)

	// Only call backend.cancel when a cmd is currently inside its RHVoice_speak
	// C window AND matches the utteranceID. Calling cancel outside that window
	// risks mutating C state (the per-handle cancelled flag) that a future
	// synth could observe — exactly the silent-wedge mechanism. Skip is safe
	// because the serializer will see cancelCh closed and short-circuit
	// without ever entering RHVoice_speak.
	if e.activeCmd != nil {
		if utteranceID == "" || e.activeCmd.req.GetUtteranceId() == "" ||
			e.activeCmd.req.GetUtteranceId() == utteranceID {
			if err := e.backend.cancel(); err != nil {
				e.logger.Warn("rhvoice: cancel returned error", "err", err)
			}
		}
	}
	return true, nil
}

// registerPending adds cmd to the pending set. Called by Synthesize before
// cmdCh send so a Cancel on the SETUP window has something to observe.
func (e *rhvoiceEngine) registerPending(cmd *synthCmd) {
	e.cancelMu.Lock()
	e.pendingCmds[cmd] = struct{}{}
	e.cancelMu.Unlock()
}

// deregisterPending removes cmd from the pending set. Idempotent; called on
// every Synthesize return path via defer.
func (e *rhvoiceEngine) deregisterPending(cmd *synthCmd) {
	e.cancelMu.Lock()
	delete(e.pendingCmds, cmd)
	e.cancelMu.Unlock()
}

// cancelled is the non-blocking poll the serializer uses to short-circuit
// when the cmd has been targeted by Cancel.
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
func (e *rhvoiceEngine) Shutdown(_ context.Context) error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(e.quitCh)
	if e.started.Load() {
		select {
		case <-e.serializerDone:
		case <-time.After(5 * time.Second):
			e.logger.Warn("rhvoice: serializer did not exit within 5s of Shutdown")
		}
	}
	return e.backend.terminate()
}

// serializerLoop is the single-goroutine event loop owning the RHVoice engine
// handle for the engine's lifetime. Pinned via LockOSThread because RHVoice
// keeps per-engine state and we keep all of its calls on stable threads (the
// proven espeak-ng pattern).
//
// Owner: this engine. Stop: Shutdown closes quitCh; the loop drains pending
// commands with ErrClosed and exits, closing serializerDone via defer.
func (e *rhvoiceEngine) serializerLoop() {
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
// span — synth, synchronize, release — honouring the one-mutex invariant. Unlike
// espeak-ng there is no setVoice/setParams: RHVoice takes the voice + params per
// message, so the whole synthRequest is assembled here and handed to
// backend.synth. On setup failure readyErr carries the error and the consumer is
// never engaged. On success readyErr=nil and the Synthesize goroutine drains the
// handle in parallel; serveCmd blocks on synchronize() then waits for
// consumerDone before release.
// languageDefaultVoice returns the catalogue's first voice for lang ("" when
// the language is empty or absent). This is the G5 language-default tier used
// before falling back to the plugin's configured default voice.
func (e *rhvoiceEngine) languageDefaultVoice(lang string) string {
	if lang == "" {
		return ""
	}
	if vs := e.catalog.listVoices(lang); len(vs) > 0 {
		return vs[0].GetName()
	}
	return ""
}

// selectVoiceForType resolves a symbolic VOICE_TYPE token against the cached
// catalogue for lang ("" = any language). Returns the language-default voice
// when the catalogue has no voice of the requested gender for lang ("" when
// the language is absent; the caller then falls back to the plugin default).
func (e *rhvoiceEngine) selectVoiceForType(lang, voiceType string) string {
	gender, ordinal, child, ok := mapVoiceType(voiceType)
	if !ok {
		return ""
	}
	if child {
		e.warner.warnChildAge(e.logger, voiceType)
	}
	candidates := e.catalog.listVoices(lang)
	matches := make([]string, 0, len(candidates))
	for _, v := range candidates {
		if strings.EqualFold(v.GetGender(), gender) {
			matches = append(matches, v.GetName())
		}
	}
	if len(matches) == 0 {
		e.warner.warnVoiceTypeUnresolved(e.logger, lang, voiceType)
		return e.languageDefaultVoice(lang)
	}
	if ordinal >= len(matches) {
		ordinal = len(matches) - 1
	}
	return matches[ordinal]
}

// rhSpeakableKeyToken maps the raw CHAR/KEY token to a speakable word (" " →
// "space", matching the espeak plugins' key table). Other tokens pass through.
func rhSpeakableKeyToken(token string) string {
	switch token {
	case " ":
		return "space"
	case "\t":
		return "tab"
	case "_":
		return "underscore"
	case `"`:
		return "double-quote"
	}
	return token
}

func (e *rhvoiceEngine) serveCmd(cmd *synthCmd) {
	cmd.trace.stage1(e.logger, "serializer_dequeue")
	if err := cmd.ctx.Err(); err != nil {
		// SILENT-FAIL diagnostic (2026-06-07): the dispatcher cancelled this
		// SPEAK's stream BEFORE the serializer dequeued it — the C synth never
		// runs, no 701 BEGIN ever fires. The trace stage maps to ordering
		// pattern C (Go-side ordering bug).
		cmd.trace.stageErr(e.logger, "serveCmd_ctx_already_cancelled", err)
		cmd.readyErr <- err
		return
	}
	// Cancel-in-setup short-circuit #1 (2026-06-07): a Cancel that arrived
	// between Synthesize creating the cmd and the serializer dequeueing it
	// closed cancelCh. Honour BEFORE taking e.mu / arming / entering RHVoice
	// — no C work runs, no state mutates, the next synth starts clean.
	if cmd.cancelled() {
		cmd.readyErr <- context.Canceled
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// Open the RHVoice synth window BEFORE backend.synth. Until disarmCancel runs,
	// Cancel may legitimately fire backend.cancel for THIS cmd. Disarm on EVERY
	// exit path.
	e.armCancel(cmd)

	// Cancel-in-setup short-circuit #2: re-poll after arming — a Cancel could
	// have raced between the pre-mu check and armCancel. No RHVoice_speak.
	if cmd.cancelled() {
		e.disarmCancel(cmd)
		cmd.readyErr <- context.Canceled
		return
	}

	// G5 precedence: explicit Voice > VOICE_TYPE (gender/ordinal match against
	// the catalogue for this language) > language default > plugin default.
	voice := cmd.req.GetVoice()
	lang := apitypes.NormalizeLanguageTag(cmd.req.GetLanguage())
	if lang == "" {
		lang = apitypes.NormalizeLanguageTag(e.cfg.defaultLanguage)
	}
	if voice == "" && cmd.req.GetVoiceType() != "" {
		voice = e.selectVoiceForType(lang, strings.ToLower(strings.TrimSpace(cmd.req.GetVoiceType())))
	}
	if voice == "" {
		voice = e.languageDefaultVoice(lang)
	}
	if voice == "" {
		voice = e.cfg.defaultVoice
	}
	// PART 0 breadcrumb (Layer 3 surrogate): rhvoice has no setVoice C call;
	// voice_profile is passed inline to RHVoice_speak via synthRequest.Voice.
	// Logging at this point matches the espeak/espeak-ng Layer 3 line so a
	// single grep pulls all four plugins out of the journal.
	e.logger.Debug("rhvoice: setVoice → C library", "name", voice)
	np := mapParams(cmd.req.GetRate(), cmd.req.GetPitch(), cmd.req.GetVolume())
	e.warner.warnPitchRange(e.logger, cmd.req.GetPitchRange())

	text := cmd.req.GetText()
	ssml := cmd.req.GetSsml()
	kind := cmd.req.GetKind()
	// G13: CHAR/KEY/SOUND_ICON speak their mapped token/name as text (RHVoice
	// has no sound-icon folder). Map the server's "space" token back to a
	// speakable word for CHAR/KEY.
	if kind == enginev1.UtteranceKind_UTTERANCE_KIND_KEY || kind == enginev1.UtteranceKind_UTTERANCE_KIND_CHAR {
		text = rhSpeakableKeyToken(text)
	}
	if cmd.req.GetSpelling() && kind == enginev1.UtteranceKind_UTTERANCE_KIND_TEXT {
		if ssml {
			e.logger.Debug("rhvoice: SPELLING not applied to SSML utterance")
		} else {
			text = expandSpellingText(text)
		}
	}

	h, err := e.backend.synth(synthRequest{
		Text:        text,
		SSML:        ssml,
		Voice:       voice,
		Rate:        np.Rate,
		Pitch:       np.Pitch,
		Volume:      np.Volume,
		Punctuation: mapPunctuation(cmd.req.GetPunctuation(), e.cfg.punctuation),
		Capitals:    mapCapLetRecogn(cmd.req.GetCapLetRecogn(), e.cfg.capitals),
	})
	if err != nil {
		cmd.trace.stageErr(e.logger, "backend_synth_return", err)
		e.disarmCancel(cmd)
		cmd.readyErr <- err
		return
	}
	cmd.trace.stage1(e.logger, "backend_synth_return")

	// Hand the handle to the consumer, then signal success. After this the
	// Synthesize goroutine drains h in parallel with synchronize() below.
	cmd.handleCh <- h
	cmd.readyErr <- nil

	// Block until RHVoice finishes (or cancel fires). Holding e.mu across
	// synchronize is what makes engine parallelism = 1.
	if syncErr := e.backend.synchronize(); syncErr != nil {
		e.logger.Warn("rhvoice: synchronize returned error", "err", syncErr)
	}

	// Close the synth window: RHVoice has finished touching engine state.
	e.disarmCancel(cmd)

	// Wait for the consumer to drain + stop touching the handle before freeing
	// its backing memory.
	<-cmd.consumerDone
	e.backend.release(h)
}

// armCancel opens cmd's RHVoice synth window under cancelMu.
func (e *rhvoiceEngine) armCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	e.activeCmd = cmd
	e.cancelMu.Unlock()
}

// disarmCancel closes cmd's synth window under cancelMu. After this a Cancel
// observes activeCmd != cmd and MUST NOT call backend.cancel.
func (e *rhvoiceEngine) disarmCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	if e.activeCmd == cmd {
		e.activeCmd = nil
	}
	e.cancelMu.Unlock()
}

// drainCmdCh runs after quitCh fires: it returns ErrClosed on any queued
// commands' readyErr so callers don't park forever.
func (e *rhvoiceEngine) drainCmdCh() {
	for {
		select {
		case cmd := <-e.cmdCh:
			cmd.readyErr <- ErrClosed
		default:
			return
		}
	}
}
