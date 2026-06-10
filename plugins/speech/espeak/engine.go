package espeak

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/engine"
)

// engineImpl is the registered espeak engine. Per SPEC §8.1 there is
// AT MOST one engineImpl per process — libespeak is process-global.
// The factory enforces single instantiation via processEngineGuard.
//
// engineImpl owns:
//   - the backend (libespeak or stub) — opened in Init, closed in
//     Close.
//   - the serializer goroutine — one per engineImpl. Spawn: Init.
//     Stop: Close closes quitCh, the serializer drains pending
//     commands with ErrClosed and exits.
//   - the voice cache — bookkeeping for LRU under e.mu.
//   - the chunk-buffer pool — sync.Pool[*[]byte] used by per-request
//     consumers.
//
// Concurrency model: e.mu is BOTH the voice cache mutex AND the
// serializer's per-request critical-section mutex. Per
// DESIGN_PHASE2.md §2.7 these MUST be the same mutex. e.mu is held
// across one full Synth lifecycle — voice swap, params, synth,
// synchronize. That makes engine-level parallelism = 1, which
// matches libespeak's process-global state.
type engineImpl struct {
	logger  *slog.Logger
	backend backend
	bounds  engine.ParamBounds
	cfg     extraConfig

	// mu guards the voice cache AND serialises the per-request
	// critical section. See §2.7 "ONE mutex" rule.
	mu     sync.Mutex
	cache  *voiceCache
	closed atomic.Bool

	// cancelMu + activeCmd form the generation guard that gates
	// backend.cancel (espeak_Cancel). They are DELIBERATELY a
	// separate lock from mu: the serializer holds mu across the whole
	// in-flight synth, and the watchdog's entire job is to interrupt
	// that in-flight synth from OUTSIDE — so it can never take mu to
	// coordinate. cancelMu protects ONLY the decision "which request,
	// if any, is currently inside its espeak mutation window and may
	// therefore be cancelled".
	//
	// activeCmd == cmd  ⇔  cmd's espeak-global mutation window is open
	// (the serializer has armed it before the first espeak call and
	// has not yet cleared it after espeak_Synchronize returned). The
	// watchdog only calls backend.cancel when activeCmd == its own
	// cmd, which guarantees espeak_Cancel fires if and only if THIS
	// request's synth is the genuinely in-flight one. See watchdog.go
	// and serveCmd's arm/disarm comments.
	cancelMu  sync.Mutex
	activeCmd *synthCmd

	// cmdCh delivers Synth requests to the serializer goroutine.
	// Capacity 1: the engine is process-singleton; backpressure on
	// a full channel is the right signal to the triple worker.
	cmdCh chan *synthCmd

	// quitCh signals the serializer to drain and exit. Closed by
	// Close.
	quitCh chan struct{}

	// serializerDone is closed by the serializer goroutine when it
	// exits. Close blocks on this.
	serializerDone chan struct{}

	// chunkBufPool keeps per-request consumer scratch off the
	// allocator hot path. Each *[]byte is sized to
	// defaultRingbufferCap and shared between successive
	// Synthesize calls. See DESIGN_PHASE2.md §7.
	chunkBufPool sync.Pool

	// cmdPool reuses synthCmd structs (and the channels they
	// embed) across Synthesize calls. The serializer/consumer/
	// watchdog protocol uses send/recv (never close) on the inner
	// channels so they round-trip safely through the pool.
	cmdPool sync.Pool

	// timerPool reuses time.Timer instances for the consumer's
	// poll cadence. time.NewTimer allocates ~3 objects per call
	// (Timer struct + internal runtime nodes); pooling brings the
	// consumer's hot-path allocs to near zero.
	timerPool sync.Pool
}

// synthCmd is one queued command for the serializer goroutine. The
// serializer owns the lifecycle of one of these from cmdCh receive
// through release.
//
// All channels are buffered (capacity 1) one-shot signals: the
// sender sends exactly once, the receiver receives exactly once.
// We do NOT close them — that would prevent re-use across pool
// cycles. The out chan is the lone exception; it is closed by the
// consumer (its lifecycle matches the request, not the pool).
//
// Pooled via engineImpl.cmdPool so steady-state Synthesize calls
// do not allocate the scaffolding. Channels live inside the pooled
// struct and are reused as-is.
type synthCmd struct {
	ctx context.Context
	req engine.SynthRequest

	// out is the per-request AudioChunk channel returned to the
	// caller. Unbuffered: the chunk buffer is reused across
	// consumer iterations so the receiver MUST finish with each
	// chunk before the next read overwrites it. Re-created on
	// pool acquire (we cannot reuse a closed channel).
	out chan engine.AudioChunk

	// handleCh delivers the per-request synthHandle from the
	// serializer to the consumer goroutine. Buffered 1, one-shot:
	// serializer sends once after backend.synth returns; consumer
	// receives once. Receiver MUST recv exactly once per request
	// so the channel is empty by next pool acquire.
	handleCh chan synthHandle

	// readyErr signals "setup complete" to Synthesize. Buffered
	// 1, one-shot: serializer sends either the setup error or
	// nilReadyErr (sentinel) on success. Synthesize receives once.
	readyErr chan error

	// done signals "serializer's per-request critical section
	// finished" to the watchdog. Buffered 1, one-shot.
	done chan struct{}

	// consumerDone signals "consumer drained and exited" to the
	// serializer. Buffered 1, one-shot.
	consumerDone chan struct{}
}

// The "ready" signal value on synthCmd.readyErr is plain nil — we
// send-to-channel rather than close-channel so the channel is
// reusable across pool cycles. Receivers branch on err != nil.

// processEngineGuard enforces "one engineImpl per process". The
// vanilla espeak C API has a process-global state machine; a second
// engineImpl would call espeak_Initialize a second time and corrupt
// the first.
var processEngineGuard atomic.Bool

// New is the registered engine.Factory. It refuses a second
// instantiation in the same process and refuses unknown
// EngineConfig.Extra keys via parseExtra.
func New(cfg engine.EngineConfig, logger *slog.Logger) (engine.Engine, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if !processEngineGuard.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("%w: second engineImpl in same process",
			ErrEspeakInit)
	}
	extra, err := parseExtra(cfg)
	if err != nil {
		processEngineGuard.Store(false)
		return nil, err
	}
	bounds := resolveBounds(cfg)
	poolSize := cfg.PoolSize
	if poolSize <= 0 {
		poolSize = 1
	}
	e := &engineImpl{
		logger:         logger,
		backend:        defaultBackend(logger),
		bounds:         bounds,
		cfg:            extra,
		cache:          newVoiceCache(poolSize),
		cmdCh:          make(chan *synthCmd, 1),
		quitCh:         make(chan struct{}),
		serializerDone: make(chan struct{}),
	}
	e.chunkBufPool.New = func() any {
		b := make([]byte, defaultRingbufferCap)
		return &b
	}
	e.cmdPool.New = func() any {
		return &synthCmd{
			handleCh:     make(chan synthHandle, 1),
			readyErr:     make(chan error, 1),
			done:         make(chan struct{}, 1),
			consumerDone: make(chan struct{}, 1),
		}
	}
	e.timerPool.New = func() any {
		// Stopped on creation; consumer Reset()s before each
		// select-with-deadline.
		t := time.NewTimer(time.Hour)
		t.Stop()
		return t
	}
	return e, nil
}

// Name implements engine.Engine.
func (*engineImpl) Name() string { return engineName }

// engineName is the registry key. Kept as a const so tests can
// avoid stringly-typed duplication.
const engineName = "espeak"

// Capabilities implements engine.Engine.
func (*engineImpl) Capabilities() engine.EngineCaps { return defaultCaps }

// ParamBounds implements engine.Engine.
func (e *engineImpl) ParamBounds() engine.ParamBounds { return e.bounds }

// Init implements engine.Engine. Initialises the backend, then
// spawns the serializer goroutine. Safe to call only once per
// engineImpl — a second Init panics (programmer error: New +
// dispatcher already wired this for you).
func (e *engineImpl) Init(ctx context.Context) error {
	_ = ctx
	if e.closed.Load() {
		return ErrClosed
	}
	if err := e.backend.init(e.cfg.BuflenMS, e.cfg.VoiceDataPath); err != nil {
		return err
	}
	// Spawn serializer. Owner: engineImpl. Stop: Close closes
	// quitCh; serializer drains cmdCh with ErrClosed and exits.
	// Observation point: serializer.run for-select loop.
	go e.serializerLoop()
	return nil
}

// Close implements engine.Engine. Idempotent: a second call returns
// nil. Sequence:
//
//  1. Flip closed; new Synthesize/Preload return ErrClosed.
//  2. Close quitCh; serializer drains cmdCh with ErrClosed.
//  3. Wait for serializer to exit (serializerDone).
//  4. Terminate backend (espeak_Terminate or stub teardown).
func (e *engineImpl) Close() error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(e.quitCh)
	// Drain timeout — bound by SPEC §13 "fast shutdown". If the
	// serializer is stuck inside a Synth that won't return, the
	// 5-second timeout matches the architect's §2.9 wording.
	select {
	case <-e.serializerDone:
	case <-time.After(5 * time.Second):
		e.logger.Warn("espeak: serializer did not exit within 5s of Close")
	}
	err := e.backend.terminate()
	// Allow a second engineImpl to be created (e.g. test
	// teardown/restart cycles); paired with processEngineGuard.
	processEngineGuard.Store(false)
	return err
}

// Languages implements engine.Engine. Derived from the voice
// catalogue: each unique BCP-47 tag yields one entry.
func (e *engineImpl) Languages(ctx context.Context) ([]string, error) {
	_ = ctx
	voices, err := e.listVoicesLocked("")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(voices))
	out := make([]string, 0, len(voices))
	for _, v := range voices {
		if v.Language == "" {
			continue
		}
		if _, dup := seen[v.Language]; dup {
			continue
		}
		seen[v.Language] = struct{}{}
		out = append(out, v.Language)
	}
	sort.Strings(out)
	return out, nil
}

// Voices implements engine.Engine. Filters by lang (empty = all).
func (e *engineImpl) Voices(ctx context.Context, lang string) ([]engine.Voice, error) {
	_ = ctx
	voices, err := e.listVoicesLocked(lang)
	if err != nil {
		return nil, err
	}
	out := make([]engine.Voice, len(voices))
	for i, v := range voices {
		out[i] = engine.Voice{
			Name:     v.Name,
			Language: v.Language,
			Variant:  v.Variant,
			Gender:   v.Gender,
		}
	}
	return out, nil
}

// listVoicesLocked takes e.mu around the backend call. Voice
// enumeration touches process-global libespeak state (voice catalogue
// scan), so it must serialise with synth.
func (e *engineImpl) listVoicesLocked(lang string) ([]voiceInfo, error) {
	if e.closed.Load() {
		return nil, ErrClosed
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.backend.listVoices(lang)
}

// Preload implements engine.PreloadingEngine. For each name it
// performs the equivalent of one Synth setup (SetVoiceByName +
// cache touch) so the voice's tables are warm when the first real
// Synth arrives. Errors are joined.
func (e *engineImpl) Preload(ctx context.Context, voices []string) error {
	_ = ctx
	if e.closed.Load() {
		return ErrClosed
	}
	var errs []error
	for _, v := range voices {
		if v == "" {
			continue
		}
		e.mu.Lock()
		e.cache.touchLocked(v)
		if err := e.backend.setVoice(v); err != nil {
			errs = append(errs, fmt.Errorf("preload %s: %w", v, err))
		}
		e.mu.Unlock()
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// Synthesize implements engine.Engine. The triple worker calls
// this; the returned channel is owned by the consumer goroutine
// (closed when synth completes or ctx is cancelled).
//
// Sequence:
//
//  1. Build a synthCmd, allocate out chan, handleCh, readyErr, done.
//  2. Send to serializer via cmdCh (ctx-cancellable).
//  3. Spawn consumer goroutine (parks on handleCh).
//  4. Spawn watchdog goroutine (parks on ctx.Done vs done).
//  5. Return out chan to the caller.
//
// The serializer pushes the per-request handle to the consumer once
// backend.synth returns, then waits for synchronize and signals
// done. The consumer drains the ringbuffer and closes out when
// (eos && empty) or ctx.Done fires.
func (e *engineImpl) Synthesize(ctx context.Context, req engine.SynthRequest) (<-chan engine.AudioChunk, error) {
	if ctx == nil {
		return nil, fmt.Errorf("espeak: Synthesize: nil ctx")
	}
	if e.closed.Load() {
		return nil, ErrClosed
	}
	cmd := e.cmdPool.Get().(*synthCmd)
	cmd.ctx = ctx
	cmd.req = req
	// out is freshly allocated each request because the consumer
	// closes it (a closed channel cannot be reused). The other
	// synthCmd channels round-trip through the pool — they use
	// send/recv (never close) so they stay reusable.
	//
	// Unbuffered: the chunk buffer is reused across consumer
	// iterations so the receiver MUST finish with each chunk
	// before the next read overwrites it. An unbuffered channel
	// makes this a synchronous handoff per the engine.AudioChunk
	// contract.
	cmd.out = make(chan engine.AudioChunk)
	// Enqueue the command. Block on backpressure but respect ctx
	// and engine shutdown.
	select {
	case e.cmdCh <- cmd:
	case <-ctx.Done():
		// We never published cmd to the serializer, so no signals
		// will arrive. Recycle directly.
		e.recycleCmd(cmd)
		return nil, ctx.Err()
	case <-e.quitCh:
		e.recycleCmd(cmd)
		return nil, ErrClosed
	}

	// Wait for the serializer to either kick off backend.synth
	// (nil sent on readyErr) or report a setup failure. We have
	// to know before returning to the caller because the caller's
	// out-channel close path is the only signal a setup failure
	// would otherwise have.
	//
	// The serializer ALWAYS sends exactly one value on readyErr
	// (nil on success, err on failure) so receiving here cannot
	// deadlock once cmd has been accepted by the serializer.
	//
	// We do NOT race ctx vs readyErr — the serializer's critical
	// section is short (bounded by espeak_Synth queue time) and
	// the watchdog will handle in-flight cancellation once we
	// have spawned it. Racing ctx here would leave the serializer
	// signalling into a chan no-one is reading.
	err := <-cmd.readyErr
	if err != nil {
		// Setup failure. serializer's failSetup also signalled
		// done + consumerDone, so the cmd's pool-resident chans
		// are empty. Recycle directly — no consumer/watchdog to
		// spawn.
		<-cmd.done
		<-cmd.consumerDone
		e.recycleCmd(cmd)
		return nil, err
	}

	// Setup succeeded. Spawn the consumer + watchdog; both
	// observe ctx so cancellation after this point is handled
	// asynchronously without blocking Synthesize. The watchdog
	// owns recycling cmd into the pool — see watchdog.go.
	bufPtr := e.chunkBufPool.Get().(*[]byte)
	go e.consume(cmd, bufPtr)
	go e.watch(cmd)

	return cmd.out, nil
}

// armCancel opens cmd's espeak-global mutation window: from now until
// disarmCancel runs, a watchdog whose ctx fires may legitimately call
// backend.cancel for THIS cmd. Called by the serializer under
// cancelMu, immediately before the first espeak call of the request
// (setVoice) so the window covers espeak's entire mutation span.
func (e *engineImpl) armCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	e.activeCmd = cmd
	// Optional test instrumentation: keep the stub's window view in
	// lock-step with the guard. No-op for the real backend. Under
	// cancelMu so it is ordered with the watchdog's guarded check.
	if obs, ok := e.backend.(cancelObserver); ok {
		obs.markWindowOpen()
	}
	e.cancelMu.Unlock()
}

// disarmCancel closes cmd's espeak-global mutation window. Called by
// the serializer under cancelMu, immediately after synchronize()
// returns (the last espeak call for this utterance) and before
// release. After this, a watchdog's ctx.Done branch will observe
// activeCmd != cmd and MUST NOT call backend.cancel — espeak is no
// longer touching this request's global state, so a stale cancel
// could only collide with a later request's synth (the heap-corruption
// bug this guard exists to prevent).
//
// We clear activeCmd unconditionally only when it still points at cmd;
// a real cancel may have already advanced state, but in this design
// the serializer is the sole writer of activeCmd between its own arm
// and disarm, so the pointer is still cmd here.
func (e *engineImpl) disarmCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	if e.activeCmd == cmd {
		e.activeCmd = nil
		// Close the stub's window in the SAME critical section that
		// clears activeCmd, so the observation boundary is exactly the
		// guard boundary. No-op for the real backend.
		if obs, ok := e.backend.(cancelObserver); ok {
			obs.markWindowClose()
		}
	}
	e.cancelMu.Unlock()
}

// recycleCmd resets the synthCmd to a clean state and returns it
// to the pool. Channels are NOT closed (the pool round-trips them);
// any stale values are drained defensively.
func (e *engineImpl) recycleCmd(cmd *synthCmd) {
	cmd.ctx = nil
	cmd.req = engine.SynthRequest{}
	cmd.out = nil
	// Defensive drain — the protocol guarantees each chan holds
	// at most one stale value at any handoff point.
	drainChan(cmd.handleCh)
	drainErrChan(cmd.readyErr)
	drainSignalChan(cmd.done)
	drainSignalChan(cmd.consumerDone)
	e.cmdPool.Put(cmd)
}

func drainChan(c chan synthHandle) {
	select {
	case <-c:
	default:
	}
}

func drainErrChan(c chan error) {
	select {
	case <-c:
	default:
	}
}

func drainSignalChan(c chan struct{}) {
	select {
	case <-c:
	default:
	}
}

// drainCmdCh is used by Close: after quitCh fires the serializer
// drains any commands queued but not yet picked up, returning
// ErrClosed on their readyErr channels so callers don't park
// forever.
func (e *engineImpl) drainCmdCh() {
	for {
		select {
		case cmd, ok := <-e.cmdCh:
			if !ok {
				return
			}
			cmd.readyErr <- ErrClosed
			close(cmd.readyErr)
			close(cmd.out)
			close(cmd.done)
			close(cmd.consumerDone)
		default:
			return
		}
	}
}
