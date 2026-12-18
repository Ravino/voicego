package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"voicego/internal/metrics"
	"voicego/internal/safego"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// laneCount is the number of priority lanes a worker maintains.
// Indexed by Priority - 1: IMPORTANT=0, MESSAGE=1, TEXT=2,
// NOTIFICATION=3, PROGRESS=4. types.Priority values are 1..5.
const laneCount = 5

// tripleWorker owns one (ClientID, Engine, Voice) triple's request
// pipeline. Exactly one goroutine — tripleWorker.run — owns the lanes
// slice and the worker-local request lifecycle. Public methods called
// from other goroutines (cancelClient, cancelMessage, the ch send in
// Enqueue) interact via channels.
//
// Lifecycle:
//   - Spawn: Dispatcher.spawnLocked, under Dispatcher.mu write lock.
//   - Owner: Dispatcher (entry in workers map).
//   - Stop: (a) idle timer fire → deregister + exit;
//     (b) quit chan close from cancelClient/Shutdown.
//   - Observation point: tripleWorker.run select loop.
type tripleWorker struct {
	d   *Dispatcher
	key Triple
	log *slog.Logger

	// ch is the bounded inbound channel. Enqueue does a non-blocking
	// select-default send onto this; full chan yields ErrQueueFull.
	ch chan Request

	// quit is closed by cancelClient (also called by Shutdown) to
	// terminate the worker after draining pending lanes.
	quit     chan struct{}
	quitOnce sync.Once

	// cancelMsgCh carries CancelMessage requests so the owning
	// goroutine can mutate lanes without external locking. Buffered
	// so non-owner callers never block on the worker.
	cancelMsgCh chan types.MessageID

	// active tracks the currently in-flight request's MessageID and
	// the func that cancels its per-request context. Written only by
	// the worker goroutine; read under activeMu by cancelMessage.
	activeMu     sync.Mutex
	activeMsgID  types.MessageID
	activeCancel context.CancelFunc
	activeBusy   bool

	// lanes is the priority queue of pending requests. Owned by the
	// run goroutine — never touched from another goroutine.
	lanes [laneCount][]Request

	// alive is true while the worker is willing to accept new sends
	// on w.ch. Mutated only under Dispatcher.mu (write lock at spawn
	// and at deregister). Read by Enqueue under RLock.
	alive bool
}

// spawnLocked constructs and starts a new tripleWorker for key.
// MUST be called with Dispatcher.mu held in write mode.
func (d *Dispatcher) spawnLocked(key Triple) *tripleWorker {
	w := &tripleWorker{
		d:           d,
		key:         key,
		log:         d.logger.With("triple_client", uint64(key.ClientID), "triple_engine", key.Engine, "triple_voice", key.Voice),
		ch:          make(chan Request, d.cfg.QueueSize),
		quit:        make(chan struct{}),
		cancelMsgCh: make(chan types.MessageID, d.cfg.QueueSize),
		alive:       true,
	}
	d.wg.Add(1)
	// run is the worker's single goroutine. Owner: Dispatcher (via
	// workers map). Stop: quit chan close OR idle timer fire.
	// Observation point: tripleWorker.run select loop.
	go w.run()
	return w
}

// cancelClient closes the quit chan; idempotent thanks to sync.Once.
// Workers respond by draining pending lanes (emitting OnCancel for
// each) and cancelling any in-flight request context.
func (w *tripleWorker) cancelClient() {
	// Retire the worker BEFORE signalling quit. Under d.mu the worker is
	// marked not-alive and removed from the workers map, so any Enqueue
	// that follows (a SPEAK pipelined behind STOP, or sent after the 210)
	// spawns a fresh worker instead of landing on this dying one, whose
	// queue is drained as CANCELLED once the in-flight request unwinds.
	// Requests already accepted before this point are still drained as
	// cancelled, which is the intended STOP semantics.
	w.d.deregister(w.key, w)
	w.quitOnce.Do(func() {
		close(w.quit)
	})
	// Best-effort: also cancel any active request immediately so the
	// engine sees ctx.Done before the worker observes quit.
	w.activeMu.Lock()
	active := w.activeBusy
	activeID := w.activeMsgID
	if w.activeBusy && w.activeCancel != nil {
		w.activeCancel()
	}
	w.activeMu.Unlock()
	if orderingOn() {
		traceOrdering(w.log, "worker.cancel_client_fired_active", activeID, w.key.Engine,
			"active", active)
	}
}

// cancelMessage hands a MessageID off to the worker for cancellation.
// Non-blocking; if the cancel chan is full (cap = QueueSize, same as
// inbound), the message simply isn't cancelled — backpressure-safe
// rather than dropping cancels silently is a Phase 2 concern, but
// in practice the worker drains cancelMsgCh on every loop iteration
// so saturation would require a CancelMessage flood unrelated to
// the in-flight set.
func (w *tripleWorker) cancelMessage(msgID types.MessageID) {
	// Active-request fast path: cancel ctx directly so the engine
	// stops producing before the worker even reads the chan.
	w.activeMu.Lock()
	if w.activeBusy && w.activeMsgID == msgID && w.activeCancel != nil {
		w.activeCancel()
	}
	w.activeMu.Unlock()
	select {
	case w.cancelMsgCh <- msgID:
	default:
	}
}

// run is the worker's owning goroutine. It accumulates inbound
// requests into per-priority lanes and pops the highest-priority lane
// before reading the inbound chan again — keeping PROGRESS from
// starving IMPORTANT.
//
// Exit paths all deregister BEFORE wg.Done so Dispatcher.Shutdown
// (which waits on wg) sees an empty workers map. Idle exit holds
// d.mu for the dereg-and-check-empty step; cancelClient/Shutdown
// paths dereg unconditionally because there's nothing to preserve.
func (w *tripleWorker) run() {
	defer w.d.wg.Done()
	defer w.drainLanesOnExit()
	// A panic in the worker loop itself (lane bookkeeping, not a request)
	// retires this worker only. Deregister first so the next Enqueue spawns a
	// fresh one; drainLanesOnExit then reports queued requests as cancelled.
	defer safego.Recover(w.log, "dispatch.worker.run", func(any) {
		w.d.deregister(w.key, w)
	})

	idle := time.NewTimer(w.d.cfg.IdleTTL)
	defer idle.Stop()

	for {
		// Check quit before any work so a cancelClient call
		// terminates the worker promptly rather than draining the
		// next lane request.
		select {
		case <-w.quit:
			w.d.deregister(w.key, w)
			return
		default:
		}

		// Process all lanes before reading more, but check inbound
		// chan first non-blockingly so a flood of low-priority work
		// can't starve a high-priority arrival that just landed on
		// the chan.
		w.drainCancelChan()
		w.drainInboundNonBlocking()

		if req, ok := w.popHighestLane(); ok {
			w.d.metrics.QueueDepthAdd(-1)
			// Reset idle timer because we have work.
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			w.processProtected(req)
			idle.Reset(w.d.cfg.IdleTTL)
			continue
		}

		// No lane work — block until something arrives, quit, or idle.
		select {
		case req := <-w.ch:
			appendLane(&w.lanes, req)
		case msgID := <-w.cancelMsgCh:
			w.handleCancelMessageID(msgID)
		case <-w.quit:
			w.d.deregister(w.key, w)
			return
		case <-idle.C:
			// Take d.mu write-mode so any concurrent Enqueue that
			// snapshotted us blocks on its RLock until we either
			// commit to exit (deregister + alive=false) or commit
			// to staying alive. The Enqueue side then either sees
			// !alive (respawn) or successfully sends on a worker
			// that is still reading w.ch.
			w.d.mu.Lock()
			select {
			case req := <-w.ch:
				appendLane(&w.lanes, req)
				idle.Reset(w.d.cfg.IdleTTL)
				w.d.mu.Unlock()
			default:
				// Inlined deregister so we don't re-enter the
				// lock.
				w.alive = false
				if cur, ok := w.d.workers[w.key]; ok && cur == w {
					delete(w.d.workers, w.key)
				}
				w.d.mu.Unlock()
				return
			}
		}
	}
}

// drainLanesOnExit emits OnCancel for every queued request and any
// in-flight ctx is cancelled by the caller (cancelClient). Also drains
// the inbound chan so producers blocked on a buffered send unblock.
// Called from run's defer.
func (w *tripleWorker) drainLanesOnExit() {
	// Note any pending CancelMessage IDs so we don't double-emit
	// OnCancel — those were already emitted (or will be) when the
	// lane scan finds them.
	cancelled := make(map[types.MessageID]struct{})
	for {
		select {
		case msgID := <-w.cancelMsgCh:
			cancelled[msgID] = struct{}{}
		default:
			goto drainInbound
		}
	}
drainInbound:
	// Non-blockingly drain the inbound chan into lanes.
	for {
		select {
		case req := <-w.ch:
			appendLane(&w.lanes, req)
		default:
			goto emit
		}
	}
emit:
	var removed int64
	for i := range w.lanes {
		for _, req := range w.lanes[i] {
			removed++
			if _, skip := cancelled[req.MessageID]; skip {
				continue
			}
			safeOnCancel(req.Events, req.MessageID, w.log)
		}
		w.lanes[i] = nil
	}
	w.d.metrics.QueueDepthAdd(-removed)
}

// processProtected runs process and contains a panic to the request that
// caused it: the client gets a terminal error event for that message and the
// worker (and every other triple) keeps running. process's own defers have
// already released the engine gate and cancelled the request context by the
// time this recover runs.
func (w *tripleWorker) processProtected(req Request) {
	defer safego.Recover(w.log, "dispatch.worker.process", func(v any) {
		safeOnError(req.Events, req.MessageID,
			withErrorClass(fmt.Errorf("dispatch: internal panic: %v", v), metrics.ErrorInternal), w.log)
	})
	w.process(req)
}

// process runs one request end-to-end (Phase 4.4 plugin routing): acquire the
// READY plugin (router.EnsureReady — the natural-blocking SPEAK path, SPEC_V2
// §3.1), open the sink at the engine's PCM format, start the gRPC Synthesize
// stream (§2.1), pump chunks → sink + interleaved IndexMark events → SSIP 700
// (§2.4), Drain, and emit lifecycle events. The per-(client,engine,voice)
// sequencing + priority-lane model is unchanged from Phase 1–3: only the synth
// source moved from the in-process engine to the plugin's gRPC stream.
//
// gRPC status → SSIP mapping (§1.6): EnsureReady ErrEngineDead → 503; any other
// acquisition or stream failure → 502; ctx cancellation (STOP) → 703 CANCELLED.
func (w *tripleWorker) process(req Request) {
	enqueuedAt := req.enqueuedAt
	if enqueuedAt.IsZero() {
		enqueuedAt = time.Now()
	}
	w.d.metrics.ObserveQueueDwell(time.Since(enqueuedAt))
	timing := &requestTiming{enqueuedAt: enqueuedAt}
	if orderingOn() {
		traceOrdering(w.log, "worker.process_enter", req.MessageID, w.key.Engine)
	}
	reqCtx, cancel := context.WithCancel(w.d.rootCtx)
	w.activeMu.Lock()
	w.activeMsgID = req.MessageID
	w.activeCancel = cancel
	w.activeBusy = true
	// A STOP that arrived after the run loop's quit check but before this
	// request became active found nothing to cancel, and the worker is already
	// out of the workers map so a second STOP cannot reach it either. Honour
	// the quit signal here, under the same lock cancelClient takes.
	select {
	case <-w.quit:
		cancel()
	default:
	}
	w.activeMu.Unlock()
	defer func() {
		w.activeMu.Lock()
		w.activeBusy = false
		w.activeCancel = nil
		w.activeMu.Unlock()
		cancel()
		if orderingOn() {
			traceOrdering(w.log, "worker.process_exit", req.MessageID, w.key.Engine,
				"req_ctx_err", ctxErrString(reqCtx))
		}
	}()

	outMod := req.OutputMod
	if outMod == "" {
		outMod = w.d.defaults.OutputModule
	}
	if outMod == "" {
		err := errors.New("dispatch: no output module configured")
		w.log.Error("dispatch: process: no output module", "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorInternal), w.log)
		return
	}

	// Stale-client micro-fix (2026-06-07): EnsureReady was previously called
	// here, BEFORE the per-engine acquireEngineGate barrier inside
	// processSegment. Under a wedge → restart-on-wedge → respawn sequence,
	// a SPEAK that landed during the respawn window could resolve the stale
	// cached SynthClient — then wait on the gate — and finally call
	// Synthesize on a handle the supervisor had already swapped. The
	// resolve now lives inside processSegment, AFTER acquireEngineGate, so
	// the client we use is the one current at stream-open time. Cost is at
	// most one extra hashmap read per segment (EnsureReady on a READY
	// engine is a fast-path supervisor lookup); cold-start spawn paths
	// already happened inside the same gate-protected window via per-
	// engine serialisation, so adding the resolve there does not widen the
	// blocking window.

	// BUG 2 sentence-split mitigation (2026-06-05): cut req.Text into
	// utterance-sized segments and synthesise them sequentially.
	//
	// OWNER-DEPLOY TOGGLE (2026-06-06): segmentation is OPT-IN via the
	// VOICEGO_SEGMENT_SPEAK env var while a regression (3 spurious
	// 502s at low cancel rate, not engine wedge — race in wrapper
	// teardown suspected) is still under investigation. The default is
	// OFF so the production deploy goes out without segmentation in
	// the path, matching the prior shipping behaviour exactly. The
	// segmentation code paths (segment.go, processSegment) stay
	// compiled so they remain test-coverable and a single env flag
	// enables them once the 502 regression is fixed.
	segments := []string{req.Text}
	if os.Getenv("VOICEGO_SEGMENT_SPEAK") == "1" {
		segments = splitSentences(req.Text)
	}
	if len(segments) == 0 {
		// Empty / whitespace-only SPEAK: emit one BEGIN / END pair so
		// the FROZEN well-formed-event invariant holds.
		safeOnBegin(req.Events, req.MessageID, w.log)
		safeOnEnd(req.Events, req.MessageID, w.log)
		w.d.metrics.ObserveTotal(time.Since(enqueuedAt))
		return
	}
	wrappedEvents := &dropBeginAndEndSink{inner: req.Events}
	for segIdx, segText := range segments {
		isLast := segIdx == len(segments)-1
		wrappedEvents.emitEnd = isLast
		segReq := req
		segReq.Events = wrappedEvents
		segReq.Text = segText
		if w.processSegment(reqCtx, outMod, segReq, timing) {
			return // cancelled / failed — pending segments dropped
		}
	}
	w.d.metrics.ObserveTotal(time.Since(enqueuedAt))
}

// requestTiming carries per-request timing state from process into
// processSegment/streamChunks so the first-chunk sample (recorded after the
// first successful sink Write) is observed at most once per request even when
// sentence segmentation is enabled.
type requestTiming struct {
	enqueuedAt         time.Time
	firstChunkObserved bool
}

// processSegment runs ONE Synthesize → drain → END cycle. Resolves the
// READY plugin AFTER acquireEngineGate (2026-06-07 stale-client micro-fix
// — see process()) so a respawn that happens while we wait on the gate
// barrier is reflected in the SynthClient we use. Returns true if the
// outer loop must abort (cancel / error — pending segments are dropped).
// The bounded-Recv / streamCancel machinery lives here so each segment
// gets its OWN watchdog scope and helper goroutine — no leaked Recv loops
// across segments.
func (w *tripleWorker) processSegment(reqCtx context.Context, outMod string, req Request, timing *requestTiming) bool {
	if orderingOn() {
		traceOrdering(w.log, "worker.segment_enter", req.MessageID, w.key.Engine,
			"req_ctx_err", ctxErrString(reqCtx))
	}
	synthReq := &enginev1.SynthRequest{
		Text:        req.Text,
		Voice:       req.Voice,
		Language:    req.Language,
		Rate:        int32(req.Params.Rate),
		Pitch:       int32(req.Params.Pitch),
		Volume:      int32(req.Params.Volume),
		Ssml:        req.SSML,
		UtteranceId: utteranceID(req.ClientID, req.MessageID),
		Punctuation: req.Punctuation,
		Spelling:    req.Spelling,
	}

	streamCtx, streamCancel := context.WithCancel(reqCtx)
	defer streamCancel()

	if orderingOn() {
		traceOrdering(w.log, "worker.gate_acquire_start", req.MessageID, w.key.Engine)
	}

	// Per-engine serialisation gate (2026-06-07 lang-switch silent-fail fix):
	// cancels any in-flight stream on this engine and waits for it to
	// unwind before we open the next Synthesize. See Dispatcher.engineGates
	// docstring + Dispatcher.acquireEngineGate for the cancel-before-barrier
	// semantics. Must be acquired AFTER streamCancel is created (we publish
	// it as the gate's activeCancel) and AFTER reqCtx.Err() has been
	// checked above so a cancelled request doesn't take the gate just to
	// drop it.
	gateRelease := w.d.acquireEngineGate(req.Engine, streamCtx, streamCancel)
	defer gateRelease()

	if orderingOn() {
		traceOrdering(w.log, "worker.gate_acquired", req.MessageID, w.key.Engine,
			"req_ctx_err", ctxErrString(reqCtx),
			"stream_ctx_err", ctxErrString(streamCtx))
	}

	// Stale-client micro-fix (2026-06-07): resolve the SynthClient AFTER
	// the gate barrier. Any restart-on-wedge respawn driven by the
	// previous owner has now completed (the supervisor's swap is
	// synchronous w.r.t. EnsureReady on a READY engine), so this
	// EnsureReady picks up the FRESH gRPC client instead of the stale
	// pointer cached at SPEAK-enqueue time. Errors are routed exactly as
	// they were when this call lived in process(): cancellation → 703,
	// DEAD engine → 503 (ErrEngineDead), anything else → 502. The gate
	// release defer above fires on every return path below — gateRelease
	// was acquired before this call, so its unlock cannot be skipped on
	// the EnsureReady error path.
	client, err := w.d.router.EnsureReady(streamCtx, req.Engine)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			safeOnCancel(req.Events, req.MessageID, w.log)
		case IsEngineDead(err):
			w.log.Warn("dispatch: SPEAK to dead engine", "engine", req.Engine, "msg_id", uint64(req.MessageID), "err", err)
			safeOnError(req.Events, req.MessageID,
				withErrorClass(fmt.Errorf("%w: %s", ErrEngineDead, req.Engine), metrics.ErrorEngineDead), w.log)
		case errors.Is(err, ErrEngineExcluded):
			w.log.Warn("dispatch: SPEAK to excluded engine", "engine", req.Engine, "msg_id", uint64(req.MessageID), "err", err)
			safeOnError(req.Events, req.MessageID,
				withErrorClass(fmt.Errorf("dispatch: ensure ready: %w", err), metrics.ErrorEngineExcluded), w.log)
		default:
			w.log.Error("dispatch: engine not ready", "engine", req.Engine, "msg_id", uint64(req.MessageID), "err", err)
			safeOnError(req.Events, req.MessageID,
				withErrorClass(fmt.Errorf("dispatch: ensure ready: %w", err), metrics.ErrorSynthesize), w.log)
		}
		return true
	}

	stream, err := client.Synthesize(streamCtx, synthReq)
	if orderingOn() {
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		traceOrdering(w.log, "worker.synthesize_return", req.MessageID, w.key.Engine,
			"err", errStr,
			"stream_ctx_err", ctxErrString(streamCtx))
	}
	if err != nil {
		// A STOP that lands while the Synthesize RPC is starting surfaces as a
		// gRPC status error (code Canceled), which does not wrap
		// context.Canceled; classify it by the stream context and the status.
		if st, ok := grpcStatus(err); streamCtx.Err() != nil || (ok && st == grpcCodeCancelled) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// 2026-06-07 plugin Cancel RPC fix: streamCtx is done, but the
			// plugin may have started its backend (CGo backend.synth) before
			// returning the stream. Issue Cancel so its serializer can
			// release before we drop the gate. See cancelPluginUtterance
			// for the dispatcher↔plugin Cancel contract.
			w.cancelPluginUtterance(client, synthReq.UtteranceId, req)
			safeOnCancel(req.Events, req.MessageID, w.log)
			return true
		}
		wrapped := fmt.Errorf("dispatch: synthesize: %w", err)
		w.log.Error("dispatch: synthesize", "err", err, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSynthesize), w.log)
		return true
	}

	res, s := w.streamChunks(streamCtx, streamCancel, stream, outMod, req, timing)
	switch res {
	case streamCancelled:
		// 2026-06-07 plugin Cancel RPC fix: the host consumer stopped
		// reading chunks. For CGo plugins (espeak-ng, rhvoice) the
		// backend's audio-callback is parked inside
		// voicego_rb_write_blocking — only backend.cancel() (driven by
		// the plugin's Cancel RPC handler → ringbuffer cancelled flag)
		// unparks it. Without this call the plugin's serializerLoop
		// stays wedged forever, the gate barrier holds at mu.Lock for
		// the next SPEAK, and 0 BEGINs are emitted under a CANCEL
		// storm. See cancelPluginUtterance docstring for the contract.
		w.cancelPluginUtterance(client, synthReq.UtteranceId, req)
		// BUG 1 fix (2026-06-04): teardown the sink BEFORE returning, so
		// the next utterance does NOT play residual of the cancelled one
		// interleaved with the new audio (the "speech-like noise" the
		// owner reported under live navigation). When PCM ever reached
		// the sink, s is non-nil; Cancel discards any in-flight audio
		// (snd_pcm_drop on ALSA; setActive(false) → RT-side ring drain
		// on JACK) and resets the per-utterance state (resampler, stream
		// flags, prepare-on-reuse marker).
		//
		// Use context.Background — reqCtx is already cancelled (that is
		// why we are on this branch), and the teardown itself is
		// non-blocking (microseconds on JACK; one snd_pcm_drop syscall
		// on ALSA) so a context-less call is safe and intended.
		if s != nil {
			if err := s.Cancel(context.Background()); err != nil {
				w.log.Warn("dispatch: sink Cancel",
					"err", err, "msg_id", uint64(req.MessageID))
			}
		}
		return true // OnCancel already emitted; abort segment loop.
	case streamFailed:
		// 2026-06-07 plugin Cancel RPC fix: best-effort cancel on the
		// failure path too. The bounded-Recv wedge branch in
		// streamChunks already called RestartOnWedge which respawns
		// the plugin (Cancel would no-op on a dead client), but the
		// non-wedge stream errors (Recv error / sink write error /
		// 502-class status) leave the plugin alive with a backend that
		// may still be running — we want it to release ASAP so the
		// next SPEAK on this engine doesn't wait on the gate.
		w.cancelPluginUtterance(client, synthReq.UtteranceId, req)
		// Teardown the sink on failure too: PCM already handed to the device
		// (ALSA hardware buffer / JACK ring) must not keep playing under the
		// next utterance after the engine failed mid-stream. Write-error and
		// drain-error paths already cancel before invalidating and return a
		// nil sink; this covers Recv errors and the wedge timer, where the
		// handle stays cached.
		if s != nil {
			if cerr := s.Cancel(context.Background()); cerr != nil {
				w.log.Warn("dispatch: sink Cancel on stream failure",
					"err", cerr, "msg_id", uint64(req.MessageID))
			}
		}
		return true // OnError/format-mismatch already emitted; abort.
	}
	// streamDone for THIS segment. Drain the sink so the segment audio fully
	// plays out before we issue the next Synthesize — keeps the inter-segment
	// gap silent (engine plugin not racing with audio still in the ring).
	// safeOnEnd via the wrapped sink fires for the FINAL segment only.
	if s != nil {
		if err := s.Drain(reqCtx); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				// A cancelled Drain still tears the sink down: the sink may
				// hold buffered PCM (ALSA hardware buffer / JACK ring) that
				// would otherwise keep playing under the next utterance.
				// Cancel is sequenced AFTER the cancelled Drain has returned
				// (the sink contract allows Cancel immediately after an
				// in-flight call returned with ctx.Err). Use
				// context.Background because reqCtx is already done; the
				// teardown itself is non-blocking by contract.
				if cerr := s.Cancel(context.Background()); cerr != nil {
					w.log.Warn("dispatch: sink Cancel after cancelled drain",
						"err", cerr, "msg_id", uint64(req.MessageID))
				}
				safeOnCancel(req.Events, req.MessageID, w.log)
				return true
			}
			wrapped := fmt.Errorf("dispatch: drain: %w", err)
			w.log.Error("dispatch: drain", "err", err, "msg_id", uint64(req.MessageID))
			if cerr := s.Cancel(context.Background()); cerr != nil {
				w.log.Warn("dispatch: sink Cancel", "err", cerr, "msg_id", uint64(req.MessageID))
			}
			w.d.sinkCache.invalidate(outMod, s, err)
			safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSink), w.log)
			return true
		}
	}
	// Emit END through req.Events — if it's a dropBeginAndEndSink, the
	// final-segment flag (emitEnd) decides whether to forward to the inner
	// EventSink, so a non-final segment is silent here.
	safeOnEnd(req.Events, req.MessageID, w.log)
	return false
}

// pluginCancelTimeout caps the fire-and-forget Cancel RPC. A wedged
// plugin must not be allowed to delay the worker's gate release — we
// dispatch Cancel asynchronously and a hung RPC is upgraded into a
// wedge by the next SPEAK's bounded-Recv watchdog (which then calls
// RestartOnWedge). 500ms is comfortably above a healthy UDS gRPC
// round-trip and below the watchdog's interChunkDeadline.
const pluginCancelTimeout = 500 * time.Millisecond

// cancelPluginUtterance dispatches the plugin's Cancel RPC for
// utteranceID (SPEC_V2 §2.3) FIRE-AND-FORGET. It is the dispatcher↔
// plugin handshake that unblocks the plugin's BACKEND cancel state —
// most importantly the CGo ringbuffer-write-blocking callback in
// espeak-ng / rhvoice that parks once the host stops Recv'ing chunks.
// Without this call:
//
//   - The plugin's serializerLoop stays parked on the wedged callback,
//   - The next Synthesize blocks on the plugin's serializer mu,
//   - acquireEngineGate on the next SPEAK eventually times out (its
//     own ctx fires before the previous owner releases),
//   - 0 BEGINs are emitted under CANCEL storms (Z1 diagnosis 2026-06-07).
//
// Fire-and-forget is deliberate: the caller is on the
// gateRelease-deferred return path, so a synchronous Cancel RPC would
// hold the engine gate mutex through a full RPC round-trip — under
// CANCEL storms that compounds across workers and turns the gate into
// a serial gRPC chain. Spawning a goroutine lets release run
// immediately while the Cancel signal still reaches the plugin BEFORE
// the next Synthesize handshake completes inside the plugin process
// (the plugin's serializer mu serialises Synthesize handlers, so
// Cancel arriving "soon after" the prev stream tear-down is exactly
// what the wedged backend.cancel() needs to fire).
//
// Goroutine lifecycle: ctx is a fresh background-derived timeout (NOT
// the worker's reqCtx — by definition the worker is unwinding from a
// cancel-class path). Owner: dispatcher process. Stop: client.Cancel
// returns or pluginCancelTimeout fires. Observation point: the cancel
// RPC handler in the plugin process. No worker-state writes from the
// goroutine, so races against the worker's defer chain are
// impossible. Cannot leak because the bounded ctx tears the RPC down
// at the transport layer even if a plugin's adapter.Cancel ignores
// it.
func (w *tripleWorker) cancelPluginUtterance(client SynthClient, utteranceID string, req Request) {
	if client == nil || utteranceID == "" {
		return
	}
	engine := req.Engine
	msgID := req.MessageID
	log := w.log
	go func() {
		defer safego.Recover(log, "dispatch.plugin_cancel", nil)
		ctx, cancel := context.WithTimeout(context.Background(), pluginCancelTimeout)
		defer cancel()
		if err := client.Cancel(ctx, utteranceID); err != nil {
			log.Warn("dispatch: plugin Cancel RPC failed",
				"err", err,
				"engine", engine,
				"msg_id", uint64(msgID),
				"utterance_id", utteranceID)
			return
		}
		if orderingOn() {
			traceOrdering(log, "worker.plugin_cancel_sent", msgID, engine,
				"utterance_id", utteranceID)
		}
	}()
}

// streamResult is the outcome of streamChunks.
type streamResult int

const (
	streamDone      streamResult = iota // clean EOF; caller drains + emits END.
	streamCancelled                     // ctx cancelled / CANCELLED status; OnCancel emitted.
	streamFailed                        // stream/sink error; OnError emitted.
)

// streamChunks pumps the gRPC Synthesize stream into the sink (SPEC_V2 §2.1,
// §2.4). It emits 701 BEGIN on the first chunk (host-synthesised, §2.4), opens
// the sink lazily on the first PCM chunk (deriving the format from that chunk —
// AudioChunk.sample_rate is authoritative per §2.1), writes each chunk's PCM,
// and emits 700 INDEX_MARK for each IndexMark event in stream order (after the
// chunk's PCM is handed to the sink). Returns (streamDone, sink) on clean EOF
// (sink nil if no PCM ever arrived), (streamCancelled, nil) on ctx cancel or a
// CANCELLED status, (streamFailed, nil) on any other stream/sink error
// (§1.6 → 502; a sink format-mismatch → ErrFormatMismatch).
//
// gRPC HTTP/2 flow control is the backpressure mechanism (§2.5): when the sink
// blocks on a full backend buffer, the host stops calling Recv, the HTTP/2
// window closes, and the engine's synth loop back-pressures — no unbounded
// buffer in between. Recv runs in a helper goroutine so the worker can still
// service ctx cancellation + sibling CancelMessage promptly while a slow engine
// is mid-Recv.
func (w *tripleWorker) streamChunks(ctx context.Context, streamCancel context.CancelFunc, stream SynthStream, outMod string, req Request, timing *requestTiming) (streamResult, apisink.Plugin) {
	// BUG 2 wedge instrumentation (2026-06-05): bounded-resource counter
	// for in-flight streamChunks. atomic.AddInt64 +1 on entry, -1 via
	// defer on every exit path. If post-wedge probe sees this counter
	// >0 while writer's bytes_in is static, the wedge is in stream.Recv
	// (engine plugin not delivering chunks). If counter == 0 yet probe
	// still silent, wedge is downstream (handoff or sink reference).
	w.d.streamsInFlight.Add(1)
	defer w.d.streamsInFlight.Add(-1)

	// BUG 2 bounded-Recv fix (2026-06-05): split receive deadlines so a
	// generous cold-start (the engine loads voices/models on first
	// SPEAK) is not killed as wedge, but a mid-stream pause beyond the
	// FROZEN sink + RT budget IS killed promptly.
	//
	//   firstChunkDeadline — from Synthesize-OK to FIRST chunk on the
	//     stream. Generous: piper sherpa-onnx cold-loads its model on
	//     first use (measured up to ~6 s on the owner's box for a fresh
	//     voice), rhvoice loads voice tables (~600–1000 ms). 12 s upper
	//     bound covers worst-case cold start without false killing.
	//
	//   interChunkDeadline — between any TWO subsequent chunks on the
	//     same stream. Tight: a healthy mid-stream gap should not exceed
	//     a few hundred ms (engines emit ~10–50 ms chunks). 3 s is two
	//     orders of magnitude over the healthy interval; anything beyond
	//     is the CGo wedge class (espeak-ng silent mid-synthesis, etc).
	//
	// On timer fire → streamCancel() → helper Recv returns ctx.Canceled
	// → main loop maps to streamFailed → worker exits → dispatcher
	// serves the next request. Helper goroutine leak verified absent
	// 2026-06-05 with 20 successive timeouts (goroutines 79→79, no
	// stuck stream.Recv frames).
	const (
		firstChunkDeadline = 12 * time.Second
		interChunkDeadline = 3 * time.Second
	)
	recvTimer := time.NewTimer(firstChunkDeadline)
	defer recvTimer.Stop()
	begun := false
	var s apisink.Plugin // opened lazily on first PCM chunk
	recvCh := make(chan recvResult)
	// recvPump: one helper goroutine that blocks on stream.Recv and forwards the
	// result. Owner: streamChunks. Stop: stream EOF/error (cancelling ctx tears
	// the gRPC stream so Recv returns), then it sends its last result and
	// returns. Observation point: the select below drains recvCh until a
	// terminal result, and on the cancel path keeps the channel buffered enough
	// that the pump never blocks after we stop reading (we read exactly one more
	// after requesting cancel). recvCh is unbuffered: the pump only issues the
	// next Recv after we consume the previous result, so at most one Recv is
	// outstanding and the pump cannot leak (ctx cancel unblocks the in-flight
	// Recv).
	go func() {
		// A panic inside Recv (or a misbehaving stream adapter) becomes a
		// stream error for this request instead of killing the process.
		defer safego.Recover(w.log, "dispatch.recv_pump", func(v any) {
			select {
			case recvCh <- recvResult{err: fmt.Errorf("dispatch: recv pump panic: %v", v)}:
			case <-ctx.Done():
			}
		})
		var seq int64
		for {
			chunk, err := stream.Recv()
			if err == nil {
				seq++
				streamDebugRecv(w.log, seq, len(chunk.GetPcm()))
			}
			select {
			case recvCh <- recvResult{chunk: chunk, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			if orderingOn() {
				traceOrdering(w.log, "stream.ctx_done", req.MessageID, req.Engine,
					"begun", begun,
					"stream_ctx_err", ctxErrString(ctx))
			}
			safeOnCancel(req.Events, req.MessageID, w.log)
			// BUG 1 fix (2026-06-04): return the opened sink (may be nil
			// if PCM never arrived) so the dispatcher's streamCancelled
			// arm can tear it down with sink.Cancel — without this the
			// next utterance would play residual + new-data interleaved.
			return streamCancelled, s
		case <-recvTimer.C:
			// BUG 2 bounded-Recv fix (2026-06-05): the engine plugin has
			// stopped delivering chunks within recvDeadline. Cancel the
			// stream ctx so the helper Recv unblocks; emit ErrEngineWedge
			// as a SPEAK-time failure (mapped to 503 by the session). The
			// worker exits → dispatcher keeps responding on other
			// (engine, voice) triples + next SPEAK on this triple gets a
			// FRESH stream (the cached SynthClient stays — gRPC plugin
			// supervisor will restart the subprocess only on a hard
			// failure, NOT on per-request ctx cancel).
			w.log.Error("dispatch: stream.Recv timeout — engine wedge suspected",
				"msg_id", uint64(req.MessageID),
				"first_chunk_deadline", firstChunkDeadline,
				"inter_chunk_deadline", interChunkDeadline,
				"engine", req.Engine,
				"voice", req.Voice)
			streamCancel()
			// BLOCK 3 self-heal (2026-06-05): kill+respawn the engine
			// subprocess and invalidate the cached SynthClient so the
			// NEXT SPEAK on this engine gets a fresh subprocess (kill
			// recovery verified manually 2026-06-05). Non-blocking;
			// the supervisor's manager handles the synthetic crash on
			// its next iteration.
			w.d.metrics.EngineRestart()
			w.d.router.RestartOnWedge(req.Engine)
			safeOnError(req.Events, req.MessageID,
				withErrorClass(fmt.Errorf("dispatch: engine wedge: stream.Recv exceeded deadline (first=%s inter=%s); engine restart triggered", firstChunkDeadline, interChunkDeadline), metrics.ErrorEngineWedge),
				w.log)
			return streamFailed, s
		case msgID := <-w.cancelMsgCh:
			if msgID == req.MessageID {
				// In-flight cancel: activeCancel already fired via
				// Dispatcher.CancelMessage; ctx.Done picks it up next iteration.
				continue
			}
			w.drainInboundNonBlocking()
			w.handleCancelMessageID(msgID)
		case rr := <-recvCh:
			// BUG 2 bounded-Recv: progress observed → re-arm with the
			// TIGHTER inter-chunk deadline (the first-chunk-grace-period
			// is consumed; subsequent gaps signal wedge much sooner).
			if !recvTimer.Stop() {
				select {
				case <-recvTimer.C:
				default:
				}
			}
			recvTimer.Reset(interChunkDeadline)
			if rr.err != nil {
				if errors.Is(rr.err, io.EOF) {
					if !begun {
						// Empty utterance: emit BEGIN so the BEGIN/END pair is
						// always well-formed for the client.
						if orderingOn() {
							traceOrdering(w.log, "stream.eof_empty_begin", req.MessageID, req.Engine)
						}
						safeOnBegin(req.Events, req.MessageID, w.log)
					}
					if orderingOn() {
						traceOrdering(w.log, "stream.eof", req.MessageID, req.Engine, "begun", begun)
					}
					return streamDone, s
				}
				if orderingOn() {
					traceOrdering(w.log, "stream.recv_err", req.MessageID, req.Engine,
						"err", rr.err.Error(), "begun", begun)
				}
				// Return the opened sink on BOTH outcomes so processSegment can
				// cancel any residual audio (streamFailed) or reset the handle
				// (streamCancelled).
				return w.classifyStreamErr(ctx, rr.err, req), s
			}
			if !begun {
				// First chunk → 701 BEGIN (host-synthesised, §2.4). This is the
				// first-chunk-latency stop point (§10).
				if orderingOn() {
					traceOrdering(w.log, "stream.first_chunk_begin", req.MessageID, req.Engine,
						"pcm_bytes", len(rr.chunk.GetPcm()))
				}
				safeOnBegin(req.Events, req.MessageID, w.log)
				begun = true
			}
			if pcm := rr.chunk.GetPcm(); len(pcm) > 0 {
				if s == nil {
					// Open the sink on the first PCM chunk, deriving the format
					// from the chunk itself (sample_rate is authoritative per
					// §2.1). The null sink (integration-test sink) ignores it.
					opened, ok := w.openSink(ctx, outMod, rr.chunk, req)
					if !ok {
						if ctx.Err() != nil {
							// STOP arrived while the sink was opening; the
							// open itself carries on in the background.
							safeOnCancel(req.Events, req.MessageID, w.log)
							return streamCancelled, nil
						}
						return streamFailed, nil // openSink emitted OnError.
					}
					s = opened
				}
				// Each chunk carries its OWN format (Variant C, §2.1). A
				// StreamConfigurable sink reads the per-stream input rate off
				// AudioChunk.Format and resamples to the device rate. Pass the
				// chunk's authoritative rate/channels/format through.
				if err := s.Write(ctx, apisink.AudioChunk{PCM: pcm, Format: chunkFormat(rr.chunk)}); err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						safeOnCancel(req.Events, req.MessageID, w.log)
						// BUG 1 fix: return s so dispatcher tears down sink.
						return streamCancelled, s
					}
					wrapped := fmt.Errorf("dispatch: write: %w", err)
					w.log.Error("dispatch: write", "err", err, "msg_id", uint64(req.MessageID))
					// Discard any residual audio before dropping/or closing the
					// handle (the cancel runs before invalidate's async Close).
					if cerr := s.Cancel(context.Background()); cerr != nil {
						w.log.Warn("dispatch: sink Cancel", "err", cerr, "msg_id", uint64(req.MessageID))
					}
					// The device may be gone (audio server restart, unplug):
					// drop this handle so the next SPEAK reopens it.
					w.d.sinkCache.invalidate(outMod, s, err)
					safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSink), w.log)
					return streamFailed, nil
				}
				// First-chunk latency is measured to the first successful
				// sink Write, so lazy sink-open time is included and sink
				// open/cancel/write failures record no sample.
				if timing != nil && !timing.firstChunkObserved {
					timing.firstChunkObserved = true
					w.d.metrics.ObserveFirstChunk(time.Since(timing.enqueuedAt))
				}
				w.d.metrics.AudioBytesWritten(len(pcm))
			}
			// Interleaved IndexMark → 700 INDEX_MARK, AFTER the chunk's PCM was
			// handed to the sink (§2.4 ordering). Progress is host-side only (no
			// FROZEN SSIP progress code, §2.4) — logged, not emitted.
			if m := rr.chunk.GetMark(); m != nil {
				safeOnIndexMark(req.Events, req.MessageID, m.GetName(), w.log)
			}
		}
	}
}

// openSink opens (or reuses the cached) sink for outMod at the PCM format of the
// first chunk (SPEC_V2 §2.1 — the chunk carries the authoritative rate/channels/
// format). It returns ok=false after emitting the appropriate OnError: a cached
// sink pinned to a different format yields ErrFormatMismatch (the 4.5 sink
// refactor removes this pin; the integration-test null sink is format-agnostic
// so the pin never bites there).
func (w *tripleWorker) openSink(ctx context.Context, outMod string, chunk *enginev1.AudioChunk, req Request) (apisink.Plugin, bool) {
	pcm := chunkFormat(chunk)
	s, err := w.d.sinkCache.getOrOpen(ctx, outMod, pcm)
	if err != nil {
		if errors.Is(err, errFormatMismatchInternal) {
			w.log.Error("dispatch: engine/sink PCM format mismatch",
				"err", err, "msg_id", uint64(req.MessageID),
				"chunk_rate", pcm.SampleRate, "chunk_channels", pcm.Channels,
				"chunk_format", uint8(pcm.SampleFormat))
			safeOnError(req.Events, req.MessageID, withErrorClass(ErrFormatMismatch, metrics.ErrorFormatMismatch), w.log)
			return nil, false
		}
		if ctx.Err() != nil {
			return nil, false // cancelled while opening; the caller reports it.
		}
		w.log.Error("dispatch: open sink", "err", err, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorSink), w.log)
		return nil, false
	}
	return s, true
}

// classifyStreamErr maps a non-EOF Synthesize stream error to a streamResult and
// emits the corresponding SSIP event (SPEC_V2 §1.6). A CANCELLED status (or a
// local ctx cancellation that surfaced as the stream error) → 703 CANCELLED; any
// other status (INTERNAL/INVALID_ARGUMENT/UNAVAILABLE/DEADLINE_EXCEEDED) →
// 502 ERR INTERNAL.
func (w *tripleWorker) classifyStreamErr(ctx context.Context, err error, req Request) streamResult {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		safeOnCancel(req.Events, req.MessageID, w.log)
		return streamCancelled
	}
	if st, ok := grpcStatus(err); ok && st == grpcCodeCancelled {
		safeOnCancel(req.Events, req.MessageID, w.log)
		return streamCancelled
	}
	wrapped := fmt.Errorf("dispatch: synth stream: %w", err)
	w.log.Error("dispatch: synth stream", "err", err, "msg_id", uint64(req.MessageID))
	safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSynthesize), w.log)
	return streamFailed
}

// recvResult carries one stream.Recv outcome from the recvPump goroutine.
type recvResult struct {
	chunk *enginev1.AudioChunk
	err   error
}

// drainCancelChan applies pending CancelMessage requests to lanes.
// Called from the owning goroutine only.
func (w *tripleWorker) drainCancelChan() {
	for {
		select {
		case msgID := <-w.cancelMsgCh:
			w.handleCancelMessageID(msgID)
		default:
			return
		}
	}
}

// drainInboundNonBlocking moves all currently-available inbound
// requests into lanes. Stops as soon as the chan would block.
func (w *tripleWorker) drainInboundNonBlocking() {
	for {
		select {
		case req := <-w.ch:
			appendLane(&w.lanes, req)
		default:
			return
		}
	}
}

// handleCancelMessageID removes any queued request matching msgID from
// the worker's lanes and emits OnCancel for each. If the in-flight
// request matches, its ctx has already been cancelled by the
// dispatcher's CancelMessage fast-path; this function is a no-op in
// that case (no queued copy to find).
func (w *tripleWorker) handleCancelMessageID(msgID types.MessageID) {
	removed := cancelInLanes(&w.lanes, msgID, req2EventNotifier)
	w.d.metrics.QueueDepthAdd(-int64(removed))
}

// popHighestLane is the method-bound shim over popHighest for clarity
// at call sites that read w.lanes.
func (w *tripleWorker) popHighestLane() (Request, bool) {
	return popHighest(&w.lanes)
}

// appendLane places req in its priority lane. Lane index = Priority-1
// for the canonical values 1..5; out-of-range priorities go to the
// lowest (PROGRESS) lane to avoid panics on garbage input.
func appendLane(lanes *[laneCount][]Request, req Request) {
	idx := int(req.Priority) - 1
	if idx < 0 || idx >= laneCount {
		idx = laneCount - 1
	}
	lanes[idx] = append(lanes[idx], req)
}

// popHighest returns the next request in priority order and removes it
// from its lane. ok=false if all lanes are empty.
func popHighest(lanes *[laneCount][]Request) (Request, bool) {
	for i := 0; i < laneCount; i++ {
		if len(lanes[i]) == 0 {
			continue
		}
		req := lanes[i][0]
		lanes[i] = lanes[i][1:]
		// Reset slice header to free backing array when fully drained,
		// avoiding unbounded growth from append.
		if len(lanes[i]) == 0 {
			lanes[i] = nil
		}
		return req, true
	}
	return Request{}, false
}

// cancelInLanes removes any queued request with msgID and notifies via
// onCancel. Returns the number of removed requests so the caller can adjust
// the queue-depth gauge. Called from the worker goroutine only.
func cancelInLanes(lanes *[laneCount][]Request, msgID types.MessageID, notify func(Request)) int {
	removed := 0
	for i := range lanes {
		lane := lanes[i]
		w := 0
		for _, req := range lane {
			if req.MessageID == msgID {
				removed++
				notify(req)
				continue
			}
			lane[w] = req
			w++
		}
		// Zero out the dropped tail for GC.
		for j := w; j < len(lane); j++ {
			lane[j] = Request{}
		}
		lanes[i] = lane[:w]
	}
	return removed
}

// req2EventNotifier emits OnCancel using nil-safe wrapper. Kept as a
// package-level var to avoid allocating a closure per lane scan.
var req2EventNotifier = func(req Request) {
	if req.Events == nil {
		return
	}
	defer recoverEventSink(nil, "OnCancel")
	req.Events.OnCancel(req.MessageID)
}

// safe* helpers wrap EventSink callbacks so a misbehaving session
// implementation (panic) doesn't poison the worker goroutine.
func safeOnBegin(es EventSink, id types.MessageID, log *slog.Logger) {
	defer recoverEventSink(log, "OnBegin")
	es.OnBegin(id)
}

func safeOnEnd(es EventSink, id types.MessageID, log *slog.Logger) {
	defer recoverEventSink(log, "OnEnd")
	es.OnEnd(id)
}

func safeOnCancel(es EventSink, id types.MessageID, log *slog.Logger) {
	if es == nil {
		return
	}
	defer recoverEventSink(log, "OnCancel")
	es.OnCancel(id)
}

func safeOnIndexMark(es EventSink, id types.MessageID, name string, log *slog.Logger) {
	defer recoverEventSink(log, "OnIndexMark")
	es.OnIndexMark(id, name)
}

func safeOnError(es EventSink, id types.MessageID, err error, log *slog.Logger) {
	defer recoverEventSink(log, "OnError")
	es.OnError(id, err)
}

func recoverEventSink(log *slog.Logger, name string) {
	if r := recover(); r != nil {
		safego.Report(log, "dispatch.eventsink."+name, r)
	}
}
