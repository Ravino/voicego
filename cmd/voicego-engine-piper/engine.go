package main

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// engineName is the engine id advertised in EngineInfo.name. MUST equal the
// <name> in the binary "voicego-engine-<name>" (SPEC_V2 §4.1) — the host rejects
// a mismatch.
const engineName = "piper"

// pluginVersion is the semver of this plugin BINARY.
const pluginVersion = "1.0.0"

// shutdownWait is the deadline the engine gives the serializer goroutine to
// exit after Shutdown closes quitCh; matches the 4.7/4.8 pattern.
const shutdownWait = 5 * time.Second

// queuePurgeWindow (K) is the live-tail width preserved on dequeue. A cmd is
// dropped with ErrSuperseded if its stamped epoch is older than
// (latestEpoch - K) — i.e. cmds with epoch in the closed range
// [latest - K, latest] survive; everything older is shed BEFORE serveCmd
// opens any per-request lock or touches a model handle.
//
// Trade-off:
//   - K = 0 (formula: epoch < latest) lets ONLY the literal latest run; even
//     a single SPEAK behind a still-resolving cold load gets purged when a
//     newer one arrives. Very aggressive — a normal bursty client (no real
//     cancel intent) sounds broken.
//   - K = 2 (chosen) lets the latest + 2 most recent survive. Under an Orca
//     keystroke storm, a queue of 50 SPEAKs collapses to the most recent 3:
//     the in-flight cmd can finish its tail, the user's current focus runs,
//     and the immediately-preceding navigation step still plays.
//     "Snappy without sounding broken" beats "rigidly latest-only".
//   - K ≥ 4 starts undoing the cancel-storm fix — deeper tails drain
//     through cold-load that the AND-gate then has to abort mid-load.
//
// The window is COMPLEMENTARY to the cold-load grace AND-gate (epoch check
// inside emit, P5): purge sheds STALE-ENQUEUED cmds before they even start;
// the AND-gate aborts a STALE-MID-LOAD cmd already past the dequeue.
const queuePurgeWindow int64 = 2

// catalogueFallbackRate is the sample-rate stamp the catalogue advertises for
// a bundle whose .onnx.json sidecar lacks a sample_rate hint. The per-chunk
// stamp on the wire still comes from the loaded handle's sherpa-reported rate
// (Variant C), so this only affects the EngineInfo / ListVoices catalogue.
const catalogueFallbackRate uint32 = 16000

// piperEngine is the backend-agnostic EngineService implementation (it
// implements enginesdk.Engine).
//
// CONCURRENCY MODEL (DIFFERS from rhvoice/espeak whose play_speech /
// SynthCallback fire on a worker thread): sherpa-onnx OfflineTts
// GenerateWithCallback fires its per-segment callback SYNCHRONOUSLY on the
// calling goroutine. The serializer therefore drives generate() directly and
// pushes each segment from inside the emit closure to the SDK Sink — no
// producer-consumer pair, no ringbuffer. Backpressure is implicit: the SDK
// Sink's WritePCM blocks under HTTP/2 flow control inside emit, so a slow
// consumer naturally throttles sherpa's per-sentence loop.
//
// Owns:
//   - the backend (real sherpa-onnx or stub) — opened in newEngine, closed in
//     Shutdown.
//   - the per-voice LRU of OfflineTts handles (lazyVoiceCache) — protected by
//     mu; eviction closes the evicted handle's OfflineTts.
//   - the serializer goroutine — one per engine. Spawn: init. Stop: Shutdown
//     closes quitCh; the serializer drains pending commands with ErrClosed and
//     exits.
//   - the cached catalog (built once in init from the models_path scan;
//     read-only thereafter — lock-free reads on the control plane).
type piperEngine struct {
	logger  *slog.Logger
	backend backend
	cfg     *parsedConfig

	libVersion       string   // backend.version(), cached in init
	catalog          *catalog // built once in init; read-only
	resolvedModelDir string   // models_path actually used (after candidates fallback)

	// mu serialises the per-request critical section (LRU lookup/load,
	// generate, sink emit). Held across one full synth lifecycle, making
	// engine-level parallelism = 1.
	mu sync.Mutex

	// lru is the per-voice OfflineTts handle cache. Insertions/lookups are
	// always under mu (the serializer is the only mutator).
	lru *lazyVoiceCache

	// cancelMu + activeCmd are the generation guard gating the cooperative
	// cancel — kept separate from mu because Cancel is called from OUTSIDE the
	// serializer and would deadlock if it took mu.
	cancelMu  sync.Mutex
	activeCmd *synthCmd

	cmdCh          chan *synthCmd
	quitCh         chan struct{}
	serializerDone chan struct{}

	closed  atomic.Bool
	started atomic.Bool

	// latestEpoch is bumped by every Synthesize entry; the value at bump time
	// is stamped onto the synthCmd. The cold-load grace path checks
	// latestEpoch against cmd.epoch inside the emit closure — combined with
	// a cmd.ctx.Err() check, a NEWER SPEAK having arrived while the original
	// caller is gone (the screen-reader cancel-storm pattern) aborts the
	// stale cold-load via ErrSuperseded. Either signal alone is insufficient:
	// a lone cancelled-ctx cold-load (no successor) still drains under
	// grace, and concurrent independent streams (TestSerializeConcurrent)
	// all complete because their ctx's are live. Monotonic; never reset.
	latestEpoch atomic.Int64

	// warner emits the once-per-process WARN for unsupported pitch/volume knobs.
	warner unsupportedKnobWarner
}

// synthCmd is one queued command for the serializer goroutine. The serializer
// owns it from cmdCh receive through done close.
type synthCmd struct {
	ctx  context.Context
	req  *enginev1.SynthRequest
	sink enginesdk.Sink

	// done carries the synth result back to the Synthesize goroutine. The
	// serializer sends exactly once.
	done chan error

	// trace is the diagnostic first-chunk-latency context (nil unless
	// VOICEGO_TRACE_FIRSTCHUNK=1 was set at process start). Threaded from
	// Synthesize through serveCmd → generate emit so every stage stamps the
	// same id.
	trace *traceCtx

	// epoch is the engine.latestEpoch snapshot at Synthesize entry. The
	// cold-load grace path compares it against engine.latestEpoch.Load()
	// inside emit: a NEWER cmd having arrived (epoch < latest) means the
	// user navigated further and this synth is stale — emit returns false
	// and the cold-load synth aborts without playing audio the user no
	// longer wants.
	epoch int64
}

var _ enginesdk.Engine = (*piperEngine)(nil)

// newEngine constructs the engine over the build-tag-selected backend. It does
// NOT scan models_path or load any voice; init() does.
func newEngine(cfg *parsedConfig, logger *slog.Logger) *piperEngine {
	if logger == nil {
		logger = slog.Default()
	}
	if defaultBackendCtor == nil {
		// Defensive — both backend_stub.go and backend_real.go must register
		// one via init(). A nil here means a build-tag misconfiguration.
		panic("piper: no backend constructor registered (build tag misconfiguration)")
	}
	return &piperEngine{
		logger:         logger,
		backend:        defaultBackendCtor(logger),
		cfg:            cfg,
		libVersion:     "unknown",
		lru:            newLazyVoiceCache(cfg.voiceLRUCap),
		cmdCh:          make(chan *synthCmd),
		quitCh:         make(chan struct{}),
		serializerDone: make(chan struct{}),
	}
}

// init resolves models_path, scans for voice bundles, builds the catalog, and
// spawns the serializer goroutine. Called once by main BEFORE Serve so an init
// failure prevents the handshake. Returns an error that main turns into a
// non-zero exit.
func (e *piperEngine) init() error {
	dir := resolveModelsPath(e.cfg.modelsPath)
	if dir == "" {
		return fmt.Errorf("%w: models_path not set and no candidate exists (tried: %v)",
			ErrPiperInit, modelsPathCandidates)
	}
	bundles, err := scanModelsPath(dir)
	if err != nil {
		return err // already wrapped with ErrPiperInit
	}
	if len(bundles) == 0 {
		return fmt.Errorf("%w: no usable VITS bundles under %q (expected subdir with <voice>.onnx + tokens.txt + espeak-ng-data/)",
			ErrPiperInit, dir)
	}
	e.resolvedModelDir = dir

	// Build the catalog from the scan. The default catalog rate is the rate of
	// the alphabetically-first bundle as a best-effort advertisement; the
	// per-chunk rate stamp on the wire comes from the loaded handle.
	defaultRate := bundles[0].SampleRateHint
	if defaultRate == 0 {
		// catalogueFallbackRate is a sane non-zero advertisement for bundles
		// that lack a sidecar sample_rate. 16000 matches Piper's "low" tier
		// (the research voice vits-piper-en_US-amy-low).
		defaultRate = catalogueFallbackRate
	}
	e.catalog = newCatalog(bundles, defaultRate)

	if v := e.backend.version(); v != "" {
		e.libVersion = v
	}

	// Validate the configured default voice against the catalogue so a typo
	// fails the handshake (actionable) rather than failing the first SPEAK.
	if e.cfg.defaultVoice != "" && !e.catalog.hasVoice(e.cfg.defaultVoice) {
		return fmt.Errorf("%w: default_voice %q not in catalogue from models_path %q",
			ErrPiperInit, e.cfg.defaultVoice, dir)
	}

	e.logger.Info("piper: catalogue ready",
		"models_path", dir, "bundles", len(bundles),
		"languages", len(e.catalog.listLanguages()),
		"num_threads", e.cfg.numThreads, "voice_lru_cap", e.cfg.voiceLRUCap)

	// Operator-config sanity WARNs. These do NOT block init — the owner may
	// have intentional reasons (memory-tight box, contention with other CGo
	// plugins) — but a misconfigured production install silently defeats the
	// round-2 latency work (lru_cap=1 reloads the model on every lang switch;
	// NT < num_cpu/2 underutilises hybrid CPUs). Surface the regression at
	// handshake time so the owner sees one actionable line in journalctl
	// instead of debugging a "piper feels slow" report blind.
	e.warnSuboptimalConfig()

	// Warm the LRU with operator-configured (or catalogue-default) preload
	// voices BEFORE we accept any SPEAK. The cost is paid here, before the
	// handshake completes — the first SPEAK against every preloaded voice is
	// then warm. preloadVoices() never returns an error: a missing voice
	// logs a WARN and is skipped, an open() failure logs a WARN and is
	// skipped (the engine still starts; the failing voice will retry on
	// the next SPEAK against it).
	e.preloadVoices()

	// Spawn serializer. Owner: this engine. Stop: Shutdown closes quitCh; the
	// serializer drains cmdCh with ErrClosed and exits, closing serializerDone.
	// Observation point: serializerLoop's for-select.
	go e.serializerLoop()
	e.started.Store(true)
	return nil
}

// preloadVoices warms the LRU with the configured (or catalogue-default)
// preload list. Runs BEFORE the serializer goroutine is spawned so we own
// the LRU without lock contention. Logged once per voice with the load
// duration. Errors are downgraded to WARN — the engine must start even if
// one voice's bundle is broken.
//
// CONFIG MEANING (set in normalize):
//   - preloadDefault=true: TOML omitted preload_voices → preload the first
//     preloadDefaultCount catalogue voices (in catalogue order, deterministic).
//   - preloadDefault=false + preloadVoices=[]: operator explicitly disabled
//     preload (strictly lazy) → no-op.
//   - preloadDefault=false + preloadVoices=[…]: operator-named voices →
//     each is looked up in the catalogue; unknown names WARN-and-skip.
func (e *piperEngine) preloadVoices() {
	want := e.cfg.preloadVoices
	if e.cfg.preloadDefault {
		// Pick the first preloadDefaultCount voices from the catalogue —
		// catalogue order is name-sorted (deterministic).
		all := e.catalog.listVoices("")
		n := preloadDefaultCount
		if n > len(all) {
			n = len(all)
		}
		if n > e.cfg.voiceLRUCap {
			n = e.cfg.voiceLRUCap
		}
		want = make([]string, 0, n)
		for i := 0; i < n; i++ {
			want = append(want, all[i].GetName())
		}
	}
	if len(want) == 0 {
		return
	}
	e.logger.Info("piper: preloading voices",
		"voices", want, "count", len(want))
	for _, name := range want {
		bundle := e.catalog.bundleFor(name)
		if bundle == nil {
			e.logger.Warn("piper: preload skip — voice not in catalogue",
				"voice", name)
			continue
		}
		t0 := time.Now()
		_, err := e.lru.getOrOpenLocked(name, func() (handle, error) {
			return e.backend.open(openSpec{
				VoiceName:       bundle.Name,
				ModelPath:       bundle.ModelPath,
				TokensPath:      bundle.TokensPath,
				DataDir:         bundle.DataDir,
				NumThreads:      e.cfg.numThreads,
				MaxNumSentences: e.cfg.maxNumSentences,
				Provider:        e.cfg.provider,
			})
		})
		dur := time.Since(t0)
		if err != nil {
			e.logger.Warn("piper: preload failed — voice will lazy-load on first SPEAK",
				"voice", name, "err", err, "load_dur", dur)
			continue
		}
		e.logger.Info("piper: preloaded voice",
			"voice", name, "load_dur", dur)
	}
}

// warnSuboptimalConfig surfaces operator-config choices that silently defeat
// the round-2 latency work. Two checks:
//
//  1. voice_lru_cap < 4 — the default (4) was bumped from 1 specifically to
//     stop reloading the OfflineTts handle on every screen-reader language
//     flip. cap=1 forces a ~1 s onnxruntime model load on EVERY lang switch
//     (a measured 22 % BEGIN-rate under the 70 %-cancel lang-switch storm
//     against the >=80 % budget). The plugin keeps running — the owner may
//     have a one-voice deployment — but a value below 4 in a multi-voice
//     install is almost always a stale TOML left over from before C2.
//
//  2. num_threads < num_cpu/2 — the default (8) was tuned for the owner's
//     hybrid i7-1355U (4P+8E); NT=8 measured first-chunk ~56 ms vs ~74 ms at
//     NT=4. NT below num_cpu/2 underutilises the onnxruntime intra-op pool;
//     contention with other CGo plugins is a legitimate reason to override
//     downward, but the silent case (owner forgot to update the TOML after
//     the default bumped) is the common one.
//
// Both are WARN, not FAIL: the engine still starts. Logged once, at handshake
// time, so the line appears alongside "catalogue ready" in journalctl.
func (e *piperEngine) warnSuboptimalConfig() {
	if e.cfg.voiceLRUCap < defaultVoiceLRUCap {
		e.logger.Warn(
			fmt.Sprintf("piper: voice_lru_cap=%d defeats latency optimisation — recommend >=%d; lang-switch will reload model on every voice change",
				e.cfg.voiceLRUCap, defaultVoiceLRUCap),
			"voice_lru_cap", e.cfg.voiceLRUCap,
			"recommended", defaultVoiceLRUCap,
		)
	}
	numCPU := runtime.NumCPU()
	if e.cfg.numThreads < numCPU/2 {
		e.logger.Warn(
			fmt.Sprintf("piper: num_threads=%d underutilises CPU (have %d cores); P5 default is %d for i7-1355U-class hybrid; set to %d or num_cpu/2 for fast first-chunk",
				e.cfg.numThreads, numCPU, defaultNumThreads, defaultNumThreads),
			"num_threads", e.cfg.numThreads,
			"num_cpu", numCPU,
			"recommended", defaultNumThreads,
		)
	}
}

// Info implements enginesdk.Engine. The SDK stamps protocol/sdk versions; we
// supply identity + caps + default format.
func (e *piperEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  pluginVersion,
		LibraryVersion: e.libVersion,
		Caps: &enginev1.Capabilities{
			SupportsCancel:       true,
			SupportsIndexMarks:   false, // VITS has no SSML mark surface
			SupportsSsml:         false, // plain text in, plain text synthesised
			SupportsProgress:     false,
			ReentrantSynthesis:   false, // sherpa OfflineTts not documented concurrent-safe
			SharingMode:          enginev1.SharingMode_SHARING_SHARED,
			SupportsPunctuation:  false,
			SupportsCapLetRecogn: false,
			SupportsPitchRange:   false,
			SupportsVoiceType:    false, // catalogue has no gender metadata
			SupportsSpelling:     false,
		},
		DefaultFormat: enginev1.PCMFormat_PCM_S16LE,
		// v2.0.3 (Bug #6): report the plugin's per-config defaults so voicegod's
		// catalog-aware fallback can substitute a valid voice when the client
		// requests one outside this plugin's catalog.
		DefaultVoice:    e.cfg.defaultVoice,
		DefaultLanguage: e.cfg.defaultLanguage,
		// DefaultPunctuation is intentionally empty: piper has no native
		// punctuation mode (host GET PUNCTUATION reports none).
		DefaultPunctuation: "",
	}, nil
}

// Languages implements enginesdk.Engine (cached, lock-free).
func (e *piperEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return e.catalog.listLanguages(), nil
}

// Voices implements enginesdk.Engine (cached, lock-free). language is a wire
// code; "" = all voices.
func (e *piperEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.catalog.listVoices(language), nil
}

// Validate implements enginesdk.Engine (SPEC_V2 §7.1 cascade). Empty
// voice+language validates the engine overall (catalogue non-empty). A supplied
// voice/language is checked against the cached catalogue with an actionable
// detail/missing payload.
func (e *piperEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()

	if voice == "" && lang == "" {
		if len(e.catalog.listVoices("")) == 0 {
			return &enginev1.ValidationResult{
				Valid:   false,
				Detail:  fmt.Sprintf("piper: empty voice catalogue (models_path=%q)", e.resolvedModelDir),
				Missing: []string{"piper VITS voice bundles"},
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
			Detail:  fmt.Sprintf("piper: not in catalogue: voice=%q language=%q", voice, lang),
			Missing: missing,
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

// Synthesize implements enginesdk.Engine. The SDK calls it per stream
// goroutine; it does NOT serialise concurrent calls, so we hand the request to
// the serializer goroutine which owns the per-voice handle LRU + drives
// GenerateWithCallback synchronously. Unlike rhvoice/espeak, the serializer is
// ALSO the goroutine that pushes to the sink (sherpa's callback fires inline),
// so there is no consumer goroutine here.
func (e *piperEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if e.closed.Load() {
		return ErrClosed
	}
	// PART 0 breadcrumb (Layer 2): wire shape the plugin received from voicegod.
	// piper has no setVoice C call; the equivalent Layer 3 surface is the
	// bundle-map lookup logged inside serveCmd just before LRU getOrOpen.
	e.logger.Debug("piper: received SynthRequest",
		"voice", req.GetVoice(),
		"lang", req.GetLanguage(),
		"text_len", len(req.GetText()),
		"ssml_flag", req.GetSsml(),
	)
	// When VOICEGO_TRACE_PIPER_TEXT=1 the plugin logs the EXACT request bytes
	// at Debug — used to confirm what Orca / other SSIP clients hand to piper
	// when diagnosing markup-leak bugs (e.g. owner hearing "speak mark name
	// equals X" because the sanitizer's grammar didn't match the client's
	// real SSML shape). The env-gate keeps prose / PII out of production
	// journals; it is OFF by default.
	if tracePiperTextEnabled {
		e.logger.Debug("piper: raw text bytes received",
			"voice", req.GetVoice(),
			"text", req.GetText(),
		)
	}
	tr := newTraceCtx(req.GetText(), req.GetVoice())
	tr.stage(e.logger, "synth_enter")

	// Bump the engine-wide epoch and stamp this SPEAK. A LATER SPEAK will
	// bump again; cold-load emit checks (latestEpoch != cmd.epoch) to detect
	// supersession and abort, restoring cancellability the grace window
	// otherwise blocks.
	epoch := e.latestEpoch.Add(1)

	cmd := &synthCmd{
		ctx:   ctx,
		req:   req,
		sink:  sink,
		done:  make(chan error, 1),
		trace: tr,
		epoch: epoch,
	}

	// Enqueue. Block on backpressure but respect shutdown only — NOT ctx.
	// (2026-06-07 cold-load fix.) An already-cancelled ctx must STILL reach
	// the serializer because serveCmd's cold-load grace decides whether to
	// honour the cancel or run-to-completion. Honouring ctx HERE would
	// silently drop the SPEAK before serveCmd ever sees it. The wait-loop
	// below still respects ctx — caller observes ctx.Err() promptly; the
	// serializer drains the work in the background under the grace window.
	select {
	case e.cmdCh <- cmd:
		tr.stage(e.logger, "cmd_enqueued")
	case <-e.quitCh:
		return ErrClosed
	}

	// Wait for the serializer to run (or fail) this synth. The serializer
	// always sends exactly once on done.
	select {
	case err := <-cmd.done:
		return err
	case <-ctx.Done():
		// ctx fired while the serializer was running this SPEAK. The
		// serializer's emit closure observes synthCtx (cold-load grace) or
		// cmd.ctx (warm path) and returns at its own pace; we return
		// promptly to the caller and drain done in a goroutine so the cmd
		// can deliver its result without blocking. This is the only goroutine
		// we spawn per-SPEAK on the cancel path — bounded by the same
		// generate() lifetime the serializer already governs.
		go func() { <-cmd.done }()
		return ctx.Err()
	}
}

// Cancel implements enginesdk.Engine (SPEC_V2 §2.3). The SDK also cancels the
// Synthesize ctx, which the emit closure observes inside sherpa's callback ⇒
// returns false ⇒ sherpa unwinds at the next segment boundary. There is no
// separate backend.cancel() call (sherpa has no async cancel surface);
// generation-guarded Cancel here is therefore an acknowledgement and a hook
// for future surfaces.
//
// Contract v1.3: only an in-flight utterance may be accepted; empty/unknown
// ids and already finished or cancelled utterances (including one whose
// stream ctx is cancelled while the backend is still unwinding its generate
// callback) return false.
func (e *piperEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	if utteranceID == "" {
		return false, nil
	}
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	cmd := e.activeCmd
	if cmd == nil || cmd.req.GetUtteranceId() != utteranceID {
		return false, nil
	}
	if cmd.ctx.Err() != nil {
		// The Synthesize RPC already returned on ctx cancellation; the
		// serializer may still be draining the backend callback, but the
		// utterance is no longer in flight from the caller's perspective.
		e.activeCmd = nil
		return false, nil
	}
	// Consume the cancel window: a second Cancel for the same id while the
	// backend unwinds must see "already cancelled" and return false.
	e.activeCmd = nil
	return true, nil
}

// Shutdown implements enginesdk.Engine. Stops the serializer goroutine then
// closes every loaded OfflineTts handle. Idempotent.
func (e *piperEngine) Shutdown(_ context.Context) error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(e.quitCh)
	if e.started.Load() {
		select {
		case <-e.serializerDone:
		case <-time.After(shutdownWait):
			e.logger.Warn("piper: serializer did not exit within deadline", "deadline", shutdownWait)
		}
	}
	// Close every resident handle now that the serializer has stopped touching
	// the LRU.
	e.mu.Lock()
	e.lru.closeAllLocked()
	e.mu.Unlock()
	return nil
}

// serializerLoop is the single-goroutine event loop. Pinned via LockOSThread —
// sherpa-onnx's onnxruntime intra-op threads can be sensitive to the caller's
// thread identity (and matches the proven 4.7/4.8 pinning).
//
// Owner: this engine. Stop: Shutdown closes quitCh; the loop drains pending
// commands with ErrClosed and exits, closing serializerDone via defer.
func (e *piperEngine) serializerLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(e.serializerDone)

	for {
		select {
		case cmd := <-e.cmdCh:
			// PRE-DEQUEUE PURGE (R2, 2026-06-08): drop cmds whose stamped
			// epoch is older than (latestEpoch - K). Under a screen-reader
			// fast-navigation storm the cmdCh queue can grow to dozens of
			// SPEAKs; without this gate the serializer would still pay
			// cold-load + grace-window + drop on each one, locking out the
			// truly current SPEAK for seconds. The purge is complementary
			// to the cold-load grace AND-gate (P5): purge sheds stale
			// cmds BEFORE they enter serveCmd; the AND-gate aborts a
			// stale cmd already mid-load. Done with a non-blocking sentinel
			// send because cmd.done is buffered (cap 1).
			if cmd.epoch < e.latestEpoch.Load()-queuePurgeWindow {
				cmd.trace.stage(e.logger, "serializer_purge_stale")
				cmd.done <- ErrSuperseded
				continue
			}
			e.serveCmd(cmd)
		case <-e.quitCh:
			e.drainCmdCh()
			return
		}
	}
}

// serveCmd is the per-request critical section. e.mu is held across the entire
// span — voice LRU lookup/load, generate (which fires the emit closure inline,
// pushing PCM into the Sink). e.warner WARN-once for any unsupported pitch /
// volume knobs the request carries. On any error path the result is delivered
// on cmd.done exactly once.
func (e *piperEngine) serveCmd(cmd *synthCmd) {
	cmd.trace.stage(e.logger, "serializer_dequeue")

	// Sanitize OUTSIDE the per-request lock — pure-function, depends only on
	// the request bytes. Common case (plain text) returns the original string
	// with no allocation.
	cleanText := sanitizeForPiper(cmd.req.GetText())
	cleanText = piperKindText(cleanText, int32(cmd.req.GetKind()))
	cmd.trace.stage(e.logger, "sanitize_done")
	e.warner.warnRequestParams(e.logger, cmd.req.GetPunctuation(), cmd.req.GetCapLetRecogn(),
		cmd.req.GetPitchRange(), cmd.req.GetVoiceType(), cmd.req.GetSpelling())

	e.mu.Lock()
	defer e.mu.Unlock()

	e.armCancel(cmd)
	defer e.disarmCancel(cmd)

	voice := cmd.req.GetVoice()
	// G5 precedence: explicit voice > voice_type > language default > plugin
	// default. Piper has no gender metadata so voice_type is unsupported and
	// no-op (warned above); when no explicit voice arrives, honour the request
	// language with the catalogue's per-language default before falling back to
	// the plugin's configured default (which may be an English voice).
	if voice == "" {
		if lang := cmd.req.GetLanguage(); lang != "" {
			if vs := e.catalog.listVoices(lang); len(vs) > 0 {
				voice = vs[0].GetName()
			}
		}
	}
	if voice == "" {
		voice = e.cfg.defaultVoice
	}
	if voice == "" {
		// No request voice, no language match, no config default — pick the
		// first catalogue voice.
		all := e.catalog.listVoices("")
		if len(all) == 0 {
			cmd.done <- fmt.Errorf("%w: catalogue empty", ErrModelNotFound)
			return
		}
		voice = all[0].GetName()
	}

	// Pre-load ctx gate: if the WARM path applies (voice already resident in
	// LRU) honour an already-cancelled cmd.ctx promptly — caller has moved on,
	// emitting now would speak stale audio. If the COLD path applies (voice
	// not resident) we DELIBERATELY do NOT honour cmd.ctx here — the synth
	// is about to take the cold-load hit and the user is still waiting for
	// audio; the synthCtx grace wrap installed below makes generate() proceed
	// even on a cancelled cmd.ctx. This is the 2026-06-07 fix for the
	// "first SPEAK after lang switch goes silent" bug.
	if e.lru.isResidentLocked(voice) {
		if err := cmd.ctx.Err(); err != nil {
			cmd.done <- err
			return
		}
	}
	// PART 0 breadcrumb (Layer 3 surrogate): piper has no setVoice C call;
	// the equivalent is the bundle-map lookup that decides which .onnx the
	// LRU loads. The "name" field matches the espeak/espeak-ng Layer 3 line
	// so the same grep pulls all four plugins out of the journal.
	e.logger.Debug("piper: setVoice → C library", "name", voice)
	bundle := e.catalog.bundleFor(voice)
	if bundle == nil {
		cmd.done <- fmt.Errorf("%w: %s", ErrModelNotFound, voice)
		return
	}

	// LRU lookup — separate the hit and miss paths so the trace decomposes the
	// onnx-load cost on cold and shows a zero on warm. The closure only runs
	// on a miss; we wrap it to time the model open.
	var loadDur time.Duration
	hit := e.lru.isResidentLocked(voice)
	h, err := e.lru.getOrOpenLocked(voice, func() (handle, error) {
		t0 := time.Now()
		h, err := e.backend.open(openSpec{
			VoiceName:       bundle.Name,
			ModelPath:       bundle.ModelPath,
			TokensPath:      bundle.TokensPath,
			DataDir:         bundle.DataDir,
			NumThreads:      e.cfg.numThreads,
			MaxNumSentences: e.cfg.maxNumSentences,
			Provider:        e.cfg.provider,
		})
		loadDur = time.Since(t0)
		return h, err
	})
	if err != nil {
		cmd.done <- err
		return
	}
	if hit {
		cmd.trace.stage(e.logger, "lru_hit")
	} else {
		cmd.trace.stageDur(e.logger, "lru_miss_model_load_done", loadDur)
	}

	np := mapParams(cmd.req.GetRate(), cmd.req.GetPitch(), cmd.req.GetVolume())
	e.warner.warnIfSeen(e.logger, np)

	// Cold-load grace (2026-06-07): a SPEAK that hit a cold LRU miss has
	// already paid ~1.6 s of wall-clock to onnxruntime — the request context
	// is very likely cancelled by now (Orca / SDK timeout on slow SPEAKs).
	// Honouring that cancel here returns ctx.Err() and the user hears
	// silence. Instead we synthesise on a context that ignores cancel for
	// coldLoadGrace, so the user hears what they asked for. After the grace
	// window or once generate() finishes, the original ctx semantics
	// resume. Warm SPEAKs always use cmd.ctx unchanged.
	//
	// Round-2 (2026-06-08): unconditional grace blocked cancellation
	// entirely — bad UX for cancel-storms where a LATER SPEAK arrives
	// while a cold-load is mid-flight (the user navigated past this entry,
	// the in-flight synth is genuinely stale). The emit closure below
	// gates on (engine.latestEpoch != cmd.epoch) so a newer SPEAK aborts
	// this one inside grace; spurious early ctx fires from the original
	// request's own cancellation still get masked.
	synthCtx := cmd.ctx
	coldLoad := !hit
	if coldLoad {
		graceCtx, graceCancel := context.WithTimeout(
			context.WithoutCancel(cmd.ctx), coldLoadGrace)
		defer graceCancel()
		synthCtx = graceCtx
	}

	rate := h.sampleRate()
	gain := np.Gain
	emitErr := error(nil)
	firstCallbackSeen := false
	firstWriteSeen := false
	cmd.trace.stage(e.logger, "generate_start")
	gerr := h.generate(synthCtx, cleanText, np.Speed, func(samples []float32) bool {
		if !firstCallbackSeen {
			firstCallbackSeen = true
			cmd.trace.stageBytes(e.logger, "first_pcm_callback", len(samples)*4)
		}
		// Supersession check (round-2): on the COLD-LOAD path the grace
		// window masks cmd.ctx, but a NEWER SPEAK arriving while THIS
		// request's own ctx is dead means the user navigated past it —
		// the grace would otherwise play ~2.8 s of stale audio. We yield
		// only when BOTH conditions hold:
		//   1. cmd.ctx is cancelled (the caller has moved on);
		//   2. engine.latestEpoch != cmd.epoch (a newer SPEAK is queued
		//      or running — the screen reader has a fresh utterance to
		//      replace this one).
		// Either alone is insufficient: a lone cold-load with dead ctx
		// (the original 2026-06-07 fix) should still play; concurrent
		// independent streams with live ctx (TestSerializeConcurrent)
		// must all complete. Warm path skips entirely — warm cmd.ctx
		// observation a few lines down already aborts promptly.
		if coldLoad && cmd.ctx.Err() != nil && e.latestEpoch.Load() != cmd.epoch {
			emitErr = ErrSuperseded
			return false
		}
		// Use synthCtx (NOT cmd.ctx) so the cold-load grace window — when
		// active — masks an already-cancelled cmd.ctx. After grace expires
		// synthCtx fires its own Deadline error and emit aborts normally.
		if err := synthCtx.Err(); err != nil {
			emitErr = err
			return false
		}
		pcm := float32ToS16LEGain(samples, gain)
		if err := cmd.sink.WritePCM(pcm, rate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			emitErr = err
			return false
		}
		if !firstWriteSeen {
			firstWriteSeen = true
			cmd.trace.stageBytes(e.logger, "first_write_pcm", len(pcm))
		}
		return true
	})

	switch {
	case emitErr != nil:
		// Sink / ctx error inside the emit closure takes precedence — generate
		// returned cleanly because it honoured our false return.
		cmd.done <- emitErr
	case gerr != nil:
		cmd.done <- gerr
	default:
		cmd.done <- nil
	}
}

// armCancel opens cmd's cancel window under cancelMu.
func (e *piperEngine) armCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	e.activeCmd = cmd
	e.cancelMu.Unlock()
}

// disarmCancel closes cmd's cancel window under cancelMu.
func (e *piperEngine) disarmCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	if e.activeCmd == cmd {
		e.activeCmd = nil
	}
	e.cancelMu.Unlock()
}

// drainCmdCh runs after quitCh fires: it returns ErrClosed on any queued
// commands' done channels so callers don't park forever.
func (e *piperEngine) drainCmdCh() {
	for {
		select {
		case cmd := <-e.cmdCh:
			cmd.done <- ErrClosed
		default:
			return
		}
	}
}

// float32ToS16LE converts normalised float32 [-1, 1] samples to little-endian
// signed 16-bit PCM bytes. Clamps to int16 range to avoid wrap on values that
// briefly overshoot (sherpa-onnx VITS output is mostly inside [-1, 1] but the
// underlying mixer can clip slightly above; the clamp avoids audible wrap).
//
// HOT PATH: invoked once per emitted segment (per sentence under
// MaxNumSentences=1). Allocates one []byte per call sized 2× the input — the
// SDK chunker re-frames to 20 ms target chunks downstream. A sync.Pool for
// these buffers is plausible future work; today the alloc is one per sentence
// (not per sample) and dwarfed by VITS inference.
func float32ToS16LE(samples []float32) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		switch {
		case s > 1:
			s = 1
		case s < -1:
			s = -1
		}
		v := int16(s * 32767)
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

// float32ToS16LEGain is float32ToS16LE with a linear gain applied to each
// sample BEFORE the [-1,1] clamp. Used by the synth hot path to apply the
// wire volume (mapParams → piperNativeParams.Gain). gain == 1.0 hits the
// existing unscaled path; any other gain runs the scale loop inline. The
// clamp at ±1 keeps amplification (gain > 1) from wrapping int16 — a
// hard-clip; acceptable for a screen-reader voice per params.go's
// volume-gain note.
func float32ToS16LEGain(samples []float32, gain float32) []byte {
	if gain == 1.0 {
		return float32ToS16LE(samples)
	}
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		s *= gain
		switch {
		case s > 1:
			s = 1
		case s < -1:
			s = -1
		}
		v := int16(s * 32767)
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

// lazyVoiceCache is a tiny LRU of loaded OfflineTts handles, keyed by voice
// name. It is NOT a general-purpose data structure: every method is "Locked",
// meaning the caller is required to hold the owning engine's mu. Eviction
// closes the evicted handle's OfflineTts to free the model's RSS.
type lazyVoiceCache struct {
	cap     int
	order   *list.List // front = most recent; values are *cacheEntry
	entries map[string]*list.Element
}

type cacheEntry struct {
	name string
	h    handle
}

func newLazyVoiceCache(cap int) *lazyVoiceCache {
	if cap <= 0 {
		cap = 1
	}
	return &lazyVoiceCache{
		cap:     cap,
		order:   list.New(),
		entries: make(map[string]*list.Element, cap),
	}
}

// isResidentLocked reports whether name is currently in the cache WITHOUT
// touching LRU order. Used by the trace decomposition to decide whether the
// next call will hit or miss BEFORE getOrOpenLocked moves the entry to the
// front. Caller must hold the owning engine's mu.
func (c *lazyVoiceCache) isResidentLocked(name string) bool {
	_, ok := c.entries[name]
	return ok
}

// getOrOpenLocked returns the resident handle for name, lazy-loading via open
// on a miss. Misses evict the LRU tail (closing it) if the cache is at cap.
// Returns the handle + nil on success, or nil + the open error verbatim.
func (c *lazyVoiceCache) getOrOpenLocked(name string, open func() (handle, error)) (handle, error) {
	if el, ok := c.entries[name]; ok {
		c.order.MoveToFront(el)
		return el.Value.(*cacheEntry).h, nil
	}
	h, err := open()
	if err != nil {
		return nil, err
	}
	if c.order.Len() >= c.cap {
		if back := c.order.Back(); back != nil {
			ent := back.Value.(*cacheEntry)
			c.order.Remove(back)
			delete(c.entries, ent.name)
			ent.h.close()
		}
	}
	el := c.order.PushFront(&cacheEntry{name: name, h: h})
	c.entries[name] = el
	return h, nil
}

// closeAllLocked closes every resident handle and empties the cache. Called
// from Shutdown after the serializer has stopped.
func (c *lazyVoiceCache) closeAllLocked() {
	for el := c.order.Front(); el != nil; el = el.Next() {
		el.Value.(*cacheEntry).h.close()
	}
	c.order.Init()
	c.entries = make(map[string]*list.Element, c.cap)
}
