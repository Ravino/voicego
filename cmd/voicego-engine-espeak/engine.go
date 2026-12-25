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
// a mismatch. This is "espeak" (classic), DISTINCT from "espeak-ng".
const engineName = "espeak"

// pluginVersion is the semver of this plugin BINARY.
const pluginVersion = "1.0.2"

// consumerPoll is the cadence at which the Synthesize goroutine polls the
// per-request ringbuffer when it is momentarily empty (the producer is between
// callback batches). 100 µs keeps the producer-to-consumer handoff well below
// the synth-start budget: a 1 ms poll added ~0.4–0.5 ms median to first-chunk
// latency (perf report 2026-12-25). The loop only sleeps when the ringbuffer is
// empty; a non-empty ringbuffer is drained without sleeping.
const consumerPoll = 100 * time.Microsecond

// espeakEngine is the backend-agnostic EngineService implementation (it
// implements enginesdk.Engine). classic libespeak is process-global
// (Reentrant=false, SharingShared), so synthesis is serialised through a single
// serializer goroutine that owns the backend's global handle for the engine's
// lifetime.
//
// Owns:
//   - the backend (real libespeak or stub) — opened in init, closed in Shutdown.
//   - the serializer goroutine — one per engine. Spawn: init. Stop: Shutdown
//     closes quitCh; the serializer drains pending commands with ErrClosed and
//     exits.
//   - the cached catalog (built once in init; read-only thereafter).
type espeakEngine struct {
	logger  *slog.Logger
	backend backend
	cfg     *parsedConfig

	libVersion string   // backend.version(), cached in init
	sampleRate uint32   // native classic espeak PCM rate, from backend.init
	catalog    *catalog // built once in init; read-only

	// mu serialises the per-request critical section (voice swap, params, synth,
	// synchronize, release). Held across one full synth lifecycle, making
	// engine-level parallelism = 1 to match libespeak's process-global state.
	mu sync.Mutex

	// cancelMu + activeCmd + pendingCmds form the generation guard gating
	// backend.cancel (the Phase-2 watchdog-cancel-race lesson) PLUS the wider
	// cancel-in-setup window (2026-06-08 port of the espeak-ng/rhvoice fix for the
	// silent-wedge / cancelTotal=0 race). DELIBERATELY a separate lock from mu:
	// the serializer holds mu across the whole in-flight synth, and Cancel
	// interrupts it from OUTSIDE, so it can never take mu.
	//
	// activeCmd   — the cmd currently inside its classic-espeak C mutation window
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

	// Diagnostic counters mirroring the espeak-ng sibling (2026-06-08 port). They
	// are NEVER load-bearing on the hot path; reads are best-effort atomic, no
	// fences. synthTotal bumps on every Synthesize enqueue; cancelTotal bumps on
	// every Cancel RPC arrival (regardless of whether a pending cmd matched), so
	// the cancel-in-setup regression test can assert the wiring fired even when
	// the cancel arrived before the serializer dequeued.
	synthTotal  atomic.Uint64
	cancelTotal atomic.Uint64

	// Per-request mode caches (serializer-owned): only call the ~50 ms classic
	// SetParameter when the effective punctuation / capitals / range changes.
	lastPunctuation int
	lastCapitals    int
	lastRange       int

	// soundIconsDir is the validated optional SOUND_ICON directory.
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
	// readyErr signals "setup complete": the serializer sends the setup error, or
	// nil on success.
	readyErr chan error
	// consumerDone is closed by the Synthesize goroutine once it has finished
	// draining (eos+empty, or ctx cancel). The serializer waits on it before
	// release so the handle's backing memory outlives the consumer.
	consumerDone chan struct{}

	// cancelCh is closed exactly once by Cancel (or Shutdown) when this cmd
	// has been targeted for cancellation. The serializer selects on it at every
	// stage of setup so a cancel arriving BEFORE armCancel still aborts cleanly
	// (no setVoice / no setParams / no synth). Closing is guarded by cancelOnce
	// so a concurrent ctx-fired-AND-Cancel pair is safe. Reads use a non-
	// blocking select; no lock needed (close is atomic + observable).
	cancelCh   chan struct{}
	cancelOnce sync.Once
}

var _ enginesdk.Engine = (*espeakEngine)(nil)

// newEngine constructs the engine over the build-tag-selected backend. It does
// NOT call espeak; init() does.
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

// init initialises the backend (espeak_Initialize etc.), caches the version +
// native rate + voice catalogue, applies the static config params, then spawns
// the serializer goroutine. Called once by main BEFORE Serve so an init failure
// prevents the handshake. Returns an error that main turns into a non-zero exit.
func (e *espeakEngine) init() error {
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
	// static; punctuation/capitals are the operator defaults overridden by
	// explicit per-request SET PUNCTUATION / SET CAP_LET_RECOGN when they change.
	// classic espeak accepts all three via espeak_SetParameter.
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
	e.lastRange = espeakRangeDef
	if dir := e.cfg.soundIconsDir; dir != "" {
		if st, serr := os.Stat(dir); serr == nil && st.IsDir() {
			e.soundIconsDir = dir
		} else {
			e.logger.Warn("espeak: sound_icons_dir is not a readable directory; SOUND_ICON will speak names as text",
				"dir", dir, "err", serr)
		}
	}
	// Build the catalogue NOW (classic espeak cannot enumerate voices before
	// init). No serializer is running yet and no Synthesize can race, so the
	// process-global state is ours alone — read it directly without mu.
	infos, err := e.backend.listVoices("")
	if err != nil {
		return fmt.Errorf("espeak: build catalogue: %w", err)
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
			ReentrantSynthesis:   false, // process-global classic libespeak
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
				Detail:  "espeak: empty voice catalogue (check voice_data_path)",
				Missing: []string{"espeak-data voices"},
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
			Detail:  fmt.Sprintf("espeak: not in catalogue: voice=%q language=%q", voice, lang),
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
	// Bump the per-process synth counter (mirrors espeak-ng diagnostics). Pairs
	// with cancelTotal so the journal carries a cumulative (synth, cancel) shape
	// after each transient SSIP cell — useful for real-hw bisection AND for the
	// cancel-in-setup regression test that asserts cancelTotal != 0.
	n := e.synthTotal.Add(1)
	// PART 0 breadcrumb (Layer 2): wire shape the plugin received from voicegod.
	// Pairs with Layer 1 ("voicegod: SPEAK resolved") and Layer 3
	// ("espeak: setVoice → C library") for end-to-end traceability.
	e.logger.Debug("espeak: received SynthRequest",
		"voice", req.GetVoice(),
		"lang", req.GetLanguage(),
		"text_len", len(req.GetText()),
		"synth_total", n,
		"cancel_total", e.cancelTotal.Load(),
	)
	cmd := &synthCmd{
		ctx:          ctx,
		req:          req,
		handleCh:     make(chan synthHandle, 1),
		readyErr:     make(chan error, 1),
		consumerDone: make(chan struct{}),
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
		// serializer sent so it is not leaked, then signal done so the serializer
		// can release + synchronize.
		h = <-cmd.handleCh
	}

	consumeErr := e.consume(ctx, h, sink, cmd)

	// WEDGE GUARD (2026-06-08 — port of the espeak-ng consumer-exit producer-
	// abort fix to classic libespeak). When consume returns abnormally (ctx
	// cancel from the SSIP client disconnecting, or a Sink/gRPC error) the
	// producer side (classic libespeak's synth callback) may still be parked
	// inside voicego_espeakc_write_blocking with no consumer to drain it. The
	// serializer is then stuck forever on backend.synchronize() at the next
	// loop iteration → engine wedge. This is almost certainly the shape behind
	// owner's prior "vanilla cancel-from-Orca-settings died" symptom: cancel
	// → SDK disconnect → consume goroutine exits → producer parks → serializer
	// hangs on synchronize forever (DISTINCT from the cancel-in-setup race the
	// transientssip path already fixes — that race lives BEFORE armCancel).
	// Raise the ringbuffer cancel flag here so the C producer breaks out
	// promptly and synchronize() can complete. cancel() is safe to call from
	// this (consumer) goroutine: the real classic-espeak backend uses an
	// atomic ringbuffer cancel flag, NOT espeak_Cancel from a non-serializer
	// thread. On the clean-eos path (consumeErr == nil) we skip it — the
	// synth already finished by itself.
	if consumeErr != nil {
		if cerr := e.backend.cancel(); cerr != nil {
			e.logger.Warn("espeak: producer-abort cancel returned error", "err", cerr)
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
// write to pace espeak's worker — no audio is dropped.
//
// Returns nil on clean completion (the SDK ends the stream with EOF), ctx.Err()
// on cancel, the native synth status error when the synchronous C synth returned
// non-OK, or the Sink error verbatim (fails the gRPC stream, §1.6).
func (e *espeakEngine) consume(ctx context.Context, h synthHandle, sink enginesdk.Sink, cmd *synthCmd) error {
	if h == nil {
		return nil
	}
	buf := e.chunkBuf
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
		// Flush pending marks BEFORE PCM so an INDEX MARK precedes the audio that
		// follows it (causal order, §2.4). The SDK's Sink.Mark flushes any buffered
		// PCM first, preserving order on the wire.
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
			// WritePCM may block under gRPC flow control; that is the desired
			// backpressure path. The native rate/channels(1)/format(S16LE) ride
			// every chunk (§2.1).
			if err := sink.WritePCM(buf[:n], e.sampleRate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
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
			// Cancellation wins over any native status error: a user cancel can
			// make espeak_Synth return non-OK, which must surface as CANCELED, not
			// as an engine failure.
			if err := ctx.Err(); err != nil {
				return err
			}
			if cmd != nil && cmd.cancelled() {
				return context.Canceled
			}
			// Wait for the native synth call to return so its final status is
			// recorded: a malformed synth may deliver the final wav==NULL callback
			// (setting eos) and only afterwards return a non-OK status.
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

// Cancel implements enginesdk.Engine (SPEC_V2 §2.3). It is best-effort and
// generation-guarded. The cancel reaches into TWO windows (2026-06-08 port of
// the espeak-ng/rhvoice fix):
//
//  1. SETUP window — any cmd in pendingCmds (registered at Synthesize time,
//     before cmdCh send; deregistered after consumerDone). Cancel closes the
//     cmd's cancelCh so the serializer aborts BEFORE running setVoice /
//     setParams / synth. The pre-port shape silently dropped cancels arriving
//     before the serializer dequeued, under-counting cancelTotal and (on the
//     real backend) letting subsequent voice swaps race with stale C state.
//  2. C-MUTATION window — activeCmd (between armCancel / disarmCancel inside
//     serveCmd). When activeCmd matches we ALSO call backend.cancel so classic
//     libespeak's worker unwinds promptly (the ringbuffer's cancelled flag
//     unblocks voicego_espeakc_write_blocking).
//
// utteranceID matching is best-effort: a match on EITHER window with the
// supplied id (or any cmd if id == "") counts. The SDK ALSO cancels the
// Synthesize ctx, so the consume loop stops regardless.
func (e *espeakEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	// Bump cancelTotal on EVERY Cancel RPC arrival. The counter now reflects
	// "the engine observed a Cancel call", which is the load-bearing event for
	// the cancel-in-setup regression test. The pre-port shape (increment only
	// on activeCmd match) was racy: Cancel can legitimately fire before
	// serveCmd dequeues the cmd, leaving the counter at 0 even when the wiring
	// was correct.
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
		e.logger.Debug("espeak: cancel arrived with no pending cmd",
			"cancel_total", n, "utterance_id", utteranceID)
		return false, nil
	}

	e.logger.Debug("espeak: cancel firing",
		"cancel_total", n,
		"synth_total", e.synthTotal.Load(),
		"utterance_id", utteranceID,
		"active_in_c", e.activeCmd != nil,
	)

	// Only call backend.cancel if a cmd is currently inside its classic-espeak
	// C mutation window AND matches the utteranceID. backend.cancel only raises
	// the active handle's per-utterance ringbuffer cancel flag (it never calls
	// espeak_Cancel or touches global C state); skipping it when nothing is in
	// flight avoids racing with a future synth's fresh handle.
	if e.activeCmd != nil {
		if utteranceID == "" || e.activeCmd.req.GetUtteranceId() == "" ||
			e.activeCmd.req.GetUtteranceId() == utteranceID {
			if err := e.backend.cancel(); err != nil {
				e.logger.Warn("espeak: cancel returned error", "err", err)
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

// cancelled is the non-blocking poll Synthesize / serveCmd use to short-circuit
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
func (e *espeakEngine) Shutdown(_ context.Context) error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(e.quitCh)
	if e.started.Load() {
		select {
		case <-e.serializerDone:
		case <-time.After(5 * time.Second):
			e.logger.Warn("espeak: serializer did not exit within 5s of Shutdown")
		}
	}
	return e.backend.terminate()
}

// serializerLoop is the single-goroutine event loop owning classic libespeak's
// process-global handle for the engine's lifetime. Pinned via LockOSThread
// because espeak keeps TLS state and Go's free scheduler could otherwise route
// serialiser calls across OS threads.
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
// span — voice swap, params, synth, synchronize, release — honouring the
// one-mutex invariant. On setup failure readyErr carries the error and the
// consumer is never engaged. On success readyErr=nil and the Synthesize
// goroutine drains the handle in parallel; serveCmd blocks on synchronize() then
// waits for consumerDone before release.
func (e *espeakEngine) serveCmd(cmd *synthCmd) {
	if err := cmd.ctx.Err(); err != nil {
		cmd.readyErr <- err
		return
	}
	// Cancel-in-setup short-circuit #1 (2026-06-08 port): a Cancel that arrived
	// between Synthesize creating the cmd and the serializer dequeueing it
	// closed cancelCh. Honour it BEFORE taking e.mu / arming / touching the C
	// API — no C work runs, no state mutates, the next synth starts clean.
	if cmd.cancelled() {
		cmd.readyErr <- context.Canceled
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// Open the espeak mutation window BEFORE the first espeak call (setVoice
	// mutates global voice state). Until disarmCancel runs, Cancel may legitimately
	// fire backend.cancel for THIS cmd. Disarm on EVERY exit path.
	e.armCancel(cmd)

	// Cancel-in-setup short-circuit #2: re-poll after arming — a Cancel could
	// have raced between the pre-mu check and armCancel. The same
	// "no-setVoice-no-setParams-no-synth" contract applies.
	if cmd.cancelled() {
		e.disarmCancel(cmd)
		cmd.readyErr <- context.Canceled
		return
	}

	// Voice resolution: ported 1:1 from the espeak-ng sibling on 2026-06-03 in
	// response to a real-Orca params-matrix run where SET LANGUAGE ru +
	// SYNTHESIS_VOICE Russian + SPEAK Russian text produced AUDIBLE but
	// ENGLISH-SOUNDING output through libespeak 1.48 on Debian 13. The owner
	// confirmed at the journal that espeak-ng's "BCP-47 wins over display name"
	// rule (commit 821c6d3, fix/espeak-ng-silent) is also the right call for
	// classic libespeak 1.48: -v Russian on the CLI here likewise picks an
	// English-tinted voice, while -v ru produces the expected Russian audio.
	// resolveVoice implements the espeak-ng algorithm verbatim — see its
	// doc-comment for the five-step decision tree.
	// G5 precedence: explicit Voice > VOICE_TYPE > language default > plugin
	// default. A symbolic VOICE_TYPE uses espeak_SetVoiceByProperties; all
	// other requests keep the resolveVoice → SetVoiceByName path.
	if cmd.req.GetVoice() == "" && cmd.req.GetVoiceType() != "" {
		langTok := espeakLangToken(cmd.req.GetLanguage())
		if langTok == "" {
			langTok = espeakLangToken(e.cfg.defaultLanguage)
		}
		voiceType := strings.ToLower(strings.TrimSpace(cmd.req.GetVoiceType()))
		if err := e.backend.setVoiceByType(langTok, voiceType); err != nil {
			if !errors.Is(err, ErrVoiceNotFound) {
				e.disarmCancel(cmd)
				cmd.readyErr <- err
				return
			}
			// G5 precedence: explicit Voice > VOICE_TYPE > language default >
			// plugin default. An unresolved symbolic type falls back to the
			// language default, then the plugin default, and finally keeps
			// the current library voice rather than failing the SPEAK.
			recovered := false
			for _, cand := range e.fallbackVoiceNames(cmd.req.GetLanguage()) {
				if ferr := e.backend.setVoice(cand); ferr == nil {
					recovered = true
					break
				}
			}
			e.logger.Warn("espeak: VOICE_TYPE unresolved; falling back to language/default voice",
				"voice_type", voiceType, "language", cmd.req.GetLanguage(),
				"fallback_applied", recovered, "err", err)
		}
	} else {
		voice := e.resolveVoice(cmd.req.GetVoice(), cmd.req.GetLanguage())
		if voice != "" {
			if err := e.backend.setVoice(voice); err != nil {
				e.disarmCancel(cmd)
				cmd.readyErr <- err
				return
			}
		}
	}

	// Cancel-in-setup short-circuit #3: cancel may have raced INTO setVoice.
	// The C state was mutated (voice loaded) but no synthesis ran yet — the
	// next synth's setVoice will reload its own voice (classic libespeak's
	// SetVoiceByName is idempotent w.r.t. previous loads), so dropping out
	// here is clean.
	if cmd.cancelled() {
		e.disarmCancel(cmd)
		cmd.readyErr <- context.Canceled
		return
	}

	np := mapParamsForRequest(cmd.req.GetRate(), cmd.req.GetPitch(), cmd.req.GetVolume(),
		cmd.req.GetPitchRange(), e.cfg.rateAxis, e.cfg.pitchRangeBaseline)
	if err := e.backend.setParams(np); err != nil {
		e.disarmCancel(cmd)
		cmd.readyErr <- err
		return
	}

	// G2/G3/G4: apply per-request punctuation / capitals / range only when the
	// effective value changed (each classic SetParameter call blocks ~50 ms).
	// Failures degrade with a WARN; never abort the utterance for a display
	// preference.
	if mode := mapPunctuation(cmd.req.GetPunctuation(), e.cfg.punctuation); mode != e.lastPunctuation {
		if err := e.backend.setPunctuation(mode); err != nil {
			// Leave the cache at the previous applied mode so the next
			// request retries the setter instead of assuming it landed.
			e.logger.Warn("espeak: applying punctuation mode failed; continuing", "mode", mode, "err", err)
		} else {
			e.lastPunctuation = mode
		}
	}
	if mode := mapCapLetRecogn(cmd.req.GetCapLetRecogn(), e.cfg.capitals, e.cfg.capitalPitchRise); mode != e.lastCapitals {
		if err := e.backend.setCapitals(mode); err != nil {
			e.logger.Warn("espeak: applying capitals mode failed; continuing", "mode", mode, "err", err)
		} else {
			e.lastCapitals = mode
		}
	}
	if np.Range != e.lastRange {
		if err := e.backend.setRange(np.Range); err != nil {
			e.logger.Warn("espeak: applying pitch range failed; continuing", "range", np.Range, "err", err)
		} else {
			e.lastRange = np.Range
		}
	}

	// Cancel-in-setup short-circuit #4: cancel may have raced INTO setParams.
	// Same rationale — params are idempotent reloads on the next synth.
	if cmd.cancelled() {
		e.disarmCancel(cmd)
		cmd.readyErr <- context.Canceled
		return
	}

	if cmd.req.GetSpelling() && cmd.req.GetSsml() && cmd.req.GetKind() == enginev1.UtteranceKind_UTTERANCE_KIND_TEXT {
		e.logger.Debug("espeak: SPELLING not applied to SSML utterance")
	}
	synthText, synthSSML := prepareUtteranceText(cmd.req.GetText(), cmd.req.GetSsml(),
		cmd.req.GetSpelling(), cmd.req.GetKind(), e.soundIconsDir)
	h, err := e.backend.synth(synthText, synthSSML)
	if err != nil {
		e.disarmCancel(cmd)
		cmd.readyErr <- err
		return
	}

	// Hand the handle to the consumer, then signal success. After this the
	// Synthesize goroutine drains h in parallel with synchronize() below.
	cmd.handleCh <- h
	cmd.readyErr <- nil

	// Block until espeak finishes (or cancel fires). Holding e.mu across
	// synchronize is what makes engine parallelism = 1.
	if syncErr := e.backend.synchronize(); syncErr != nil {
		e.logger.Warn("espeak: synchronize returned error", "err", syncErr)
	}

	// Close the mutation window: espeak has finished touching global state.
	e.disarmCancel(cmd)

	// Wait for the consumer to drain + stop touching the handle before freeing its
	// backing memory.
	<-cmd.consumerDone
	e.backend.release(h)
}

// armCancel opens cmd's espeak mutation window under cancelMu.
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

// bcp47Like matches the conservative subset of BCP-47 tags classic libespeak
// 1.48 accepts directly via espeak_SetVoiceByName: 2-or-3-letter primary tag
// plus zero or more 1..8-character alphanumeric subtags ("ru", "en", "en-us",
// "es-419", "en-us-nyc", "cmn"). Lowercase only. The pattern is intentionally
// strict — it gates the "pass through verbatim" branch of resolveVoice and
// must NEVER match a display name like "Russian".
var bcp47Like = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{1,8})*$`)

// espeakLangToken converts a BCP-47 wire tag into the lower-case internal token
// form classic espeak accepts (canonicalize, then lower-case: "en-US" ->
// "en-us", "es-419" -> "es-419").
func espeakLangToken(tag string) string {
	return strings.ToLower(apitypes.NormalizeLanguageTag(tag))
}

// fallbackVoiceNames returns the G5 language-default and plugin-default voice
// names to try when a symbolic VOICE_TYPE cannot be resolved.
func (e *espeakEngine) fallbackVoiceNames(language string) []string {
	out := make([]string, 0, 2)
	add := func(name string) {
		if name == "" {
			return
		}
		for _, n := range out {
			if n == name {
				return
			}
		}
		out = append(out, name)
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
// PORTED FROM THE ESPEAK-NG SIBLING (commit 821c6d3, fix/espeak-ng-silent).
// The same display-name-vs-BCP-47 hazard exists on classic libespeak 1.48
// (Debian 13) — owner's params-matrix run on 2026-06 reproduced it as audible
// but English-tinted output for Russian text routed via "Russian":
//
//	espeak -v Russian "тест"  →  English-sounding voice (wrong language)
//	espeak -v ru      "тест"  →  Russian voice (correct)
//
// Unlike espeak-ng's silent-synth failure, classic espeak DOES emit audio for
// "Russian" — but the audio is in the wrong language because libespeak 1.48
// falls back to its English variant table when the display-name lookup is
// ambiguous. The BCP-47 path resolves to the correct voice file.
//
// VARIANT HANDLING (2026-06-07, clean-name contract): the catalog encodes the
// !v/ overlays as Voice entries with a non-empty Variant field and a clean
// user-facing Name (e.g. {Name:"f3", Variant:"f3", Language:"ru"}). When the
// resolver sees the wire voice match such an entry under the requested lang,
// it returns "<lang>+<Variant>" — the espeak-native form that
// espeak_SetVoiceByName accepts. The prior "<base_display>+<variant>" form
// (e.g. "russian+f3") is NOT used: it would re-trigger the display-name
// wrong-language path documented above; lang+variant sidesteps it.
//
// Algorithm (ported from espeak-ng sibling):
//  1. voice == "" && lang == "" → cfg.defaultVoice (engine fallback).
//  2. voice == ""               → lang verbatim (caller specified only a lang).
//  3. lang != "" AND catalog has voice under lang with non-empty Variant →
//     "<lang>+<Variant>" (variant-aware BCP-47 win).
//  4. lang != "" AND catalog has the voice under that lang (base voice,
//     Variant=="") → lang (BCP-47 win).
//  5. lang == "" AND voice looks BCP-47 (bcp47Like) → voice verbatim (already
//     in the safe form; no display-name risk).
//  6. else → voice verbatim (legacy fallback; behaviour unchanged for callers
//     whose libespeak builds correctly synthesize display names).
func (e *espeakEngine) resolveVoice(voice, lang string) string {
	if voice == "" && lang == "" {
		return e.resolveNativeBase(e.cfg.defaultVoice)
	}
	if voice == "" {
		return espeakLangToken(lang)
	}
	if lang != "" && e.catalog != nil {
		if v := e.catalog.findVoice(lang, voice); v != nil {
			// Catalog confirms: lang and voice point at the same espeak voice.
			// Return the matched catalogue entry's canonical language in
			// espeak-native lower-case. If it carries a Variant, reconstruct
			// the "<lang>+<variant>" form espeak accepts; otherwise return the
			// bare lang code (the token that resolves to the correct voice
			// file on this platform).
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
