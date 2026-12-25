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
	"voicego/pkg/api/ssml"
	apitypes "voicego/pkg/api/types"
)

// laneCount is the number of priority lanes a worker maintains.
// Indexed by Priority - 1: IMPORTANT=0, MESSAGE=1, TEXT=2,
// NOTIFICATION=3, PROGRESS=4. types.Priority values are 1..5.
const laneCount = 5

// pendingRequest is one admitted-but-not-yet-active request.
type pendingRequest struct {
	req        Request
	seq        uint64
	admittedAt time.Time
	lane       int
}

// activeRequest is the single in-flight request of a triple. cancel cancels
// its per-request context (preemption, STOP/CANCEL, retirement).
type activeRequest struct {
	req    Request
	cancel context.CancelFunc
}

// tripleWorker owns one (ClientID, Engine, Voice) triple's request
// pipeline. Exactly one goroutine — tripleWorker.run — processes requests.
// Public methods called from other goroutines (Enqueue admission, cancel,
// retire) synchronise through d.mu -> stateMu. The pending set lives in the
// five lane slices themselves: pending <= QueueSize at all times.
type tripleWorker struct {
	d   *Dispatcher
	key Triple
	log *slog.Logger

	stateMu sync.Mutex
	lanes   [laneCount][]pendingRequest
	pending int
	nextSeq uint64
	active  *activeRequest
	retired bool

	// alive is true while the worker is willing to accept new admissions.
	// Mutated only under Dispatcher.mu (write lock at spawn/deregister/retire).
	alive bool

	// quit is closed by retire (CancelClient / Shutdown).
	quit     chan struct{}
	quitOnce sync.Once
	// wake carries a one-slot "work available" signal; never blocks senders.
	wake chan struct{}
	// recvTimer is the per-worker reusable bounded-Recv watchdog timer
	// (streamChunks runs sequentially on the worker goroutine).
	recvTimer *time.Timer
	// wrappedEvents is the reused segmentation event wrapper (only used when
	// a request is split into multiple segments).
	wrappedEvents dropBeginAndEndSink
	// attemptSeq is the monotonic Synthesize-attempt counter used for
	// attempt-unique utterance IDs (owner: run goroutine only).
	attemptSeq uint64
}

// requestPauseState carries per-request pause bookkeeping across pause/retry
// attempts and segments (ADR-0008 §2.2). Only the owning triple worker
// goroutine touches it; it is independent of the notification mask (begun
// tracks the 701 transition even when the client did not subscribe).
type requestPauseState struct {
	begun   bool // the message crossed the BEGIN transition
	episode bool // 704 was emitted for the current pause episode
}

func (w *tripleWorker) nextAttemptSeq() uint64 {
	w.attemptSeq++
	return w.attemptSeq
}

func (w *tripleWorker) pauseState() (bool, <-chan struct{}) {
	return w.d.pauseState(w.key.ClientID)
}

// spawnLocked constructs and starts a new tripleWorker for key.
// MUST be called with Dispatcher.mu held in write mode.
func (d *Dispatcher) spawnLocked(key Triple) *tripleWorker {
	w := &tripleWorker{
		d:     d,
		key:   key,
		log:   d.logger.With("triple_client", uint64(key.ClientID), "triple_engine", key.Engine, "triple_voice", key.Voice),
		alive: true,
		quit:  make(chan struct{}),
		wake:  make(chan struct{}, 1),
	}
	d.wg.Add(1)
	go w.run()
	return w
}

func (w *tripleWorker) signalWake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// shouldPreempt is the dispatcher's strict-higher preemption predicate
// (ADR-0002 §2.2 as amended by §7). Equal-priority TEXT/NOTIFICATION
// grouping is handled separately in evicts.
func shouldPreempt(pushed, current types.Priority) bool {
	return pushed < current && types.Preempts(pushed, current)
}

// equalPriorityGrouping reports whether p participates in the ADR-0002 §7.2
// equal-priority grouping rules (TEXT and NOTIFICATION only).
func equalPriorityGrouping(p types.Priority) bool {
	return p == types.PriorityText || p == types.PriorityNotification
}

// evicts reports whether admitting req evicts an existing same-triple request
// (pending or active) under either the unchanged strict-higher rule or the
// ADR-0002 §7.2 equal-priority TEXT/NOTIFICATION grouping rule:
//   - standalone (GroupID == 0) replaces every same-priority request;
//   - a block member keeps same-GroupID requests and evicts different-GroupID
//     requests (including standalone 0).
func evicts(req, existing Request) bool {
	if shouldPreempt(req.Priority, existing.Priority) {
		return true
	}
	if req.Priority != existing.Priority || !equalPriorityGrouping(req.Priority) {
		return false
	}
	if req.GroupID == 0 {
		return true
	}
	return existing.GroupID != req.GroupID
}

func laneIndex(p types.Priority) int {
	idx := int(p) - 1
	if idx < 0 || idx >= laneCount {
		return laneCount - 1
	}
	return idx
}

// admitLocked inserts req if capacity (after any preemptible pending work is
// removed) allows, invokes the admission callback while the state lock is still
// held, and wakes the worker only after the callback has queued the 225 reply.
// It returns the requests whose terminal 703 must be emitted after unlock;
// those are queued victims, plus the incoming notification when the
// immediate-cancel rule applies. Called with stateMu held.
func (w *tripleWorker) admitLocked(req Request, now time.Time, onAdmitted func()) ([]Request, error) {
	// ADR-0002 §7.3: an incoming NOTIFICATION while a non-NOTIFICATION is
	// active is admitted (225 first), never queued, and immediately canceled;
	// every queued pending NOTIFICATION (any GroupID) is canceled as well.
	// This path needs no queue capacity and leaves the active request alone.
	if req.Priority == types.PriorityNotification && w.active != nil && !w.retired &&
		w.active.req.Priority != types.PriorityNotification {
		var removed []Request
		for i := range w.lanes {
			lane := w.lanes[i]
			out := lane[:0]
			for _, p := range lane {
				if p.req.Priority == types.PriorityNotification {
					removed = append(removed, p.req)
					continue
				}
				out = append(out, p)
			}
			for j := len(out); j < len(lane); j++ {
				lane[j] = pendingRequest{}
			}
			w.lanes[i] = out
		}
		if len(removed) > 0 {
			w.pending -= len(removed)
			w.d.metrics.QueueDepthAdd(-int64(len(removed)))
			w.d.metrics.PreemptionQueued(uint64(len(removed)))
		}
		if onAdmitted != nil {
			func() {
				defer recoverEventSink(w.log, "admission_callback")
				onAdmitted()
			}()
		}
		victims := make([]Request, 0, len(removed)+1)
		victims = append(victims, removed...)
		victims = append(victims, req)
		return victims, nil
	}

	// Compute the preemptible set first so a full queue can accept a request
	// with preemptible victims without dropping anything on failure.
	var preempted []Request
	for i := range w.lanes {
		for _, p := range w.lanes[i] {
			if evicts(req, p.req) {
				preempted = append(preempted, p.req)
			}
		}
	}
	if w.pending-len(preempted) >= w.d.cfg.QueueSize {
		return nil, ErrQueueFull
	}
	if len(preempted) > 0 {
		for i := range w.lanes {
			lane := w.lanes[i]
			out := lane[:0]
			for _, p := range lane {
				if evicts(req, p.req) {
					continue
				}
				out = append(out, p)
			}
			for j := len(out); j < len(lane); j++ {
				lane[j] = pendingRequest{}
			}
			w.lanes[i] = out
		}
		w.pending -= len(preempted)
		w.d.metrics.PreemptionQueued(uint64(len(preempted)))
	}
	lane := laneIndex(req.Priority)
	w.lanes[lane] = append(w.lanes[lane], pendingRequest{
		req:        req,
		seq:        w.nextSeq,
		admittedAt: now,
		lane:       lane,
	})
	w.nextSeq++
	w.pending++
	w.d.metrics.QueueDepthAdd(int64(1 - len(preempted)))
	if w.active != nil && !w.retired && evicts(req, w.active.req) && w.active.cancel != nil {
		w.active.cancel()
		w.d.metrics.PreemptionActive()
	}
	if onAdmitted != nil {
		func() {
			defer recoverEventSink(w.log, "admission_callback")
			onAdmitted()
		}()
	}
	return preempted, nil
}

// popNextActive atomically picks the highest-priority pending request
// (declared lane adjusted by aging, FIFO by admission sequence), installs it
// as the active request with a fresh cancellable context, and returns it.
func (w *tripleWorker) popNextActive() (Request, context.Context, context.CancelFunc, bool) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	if w.pending == 0 {
		return Request{}, nil, nil, false
	}
	now := w.d.nowFunc()
	bestLane, bestIdx := -1, -1
	bestEff := laneCount
	bestSeq := ^uint64(0)
	for li := range w.lanes {
		for pi, p := range w.lanes[li] {
			eff := effectiveLane(p.req.Priority, p.admittedAt, now, w.d.agingStepOrZero())
			if eff < bestEff || (eff == bestEff && p.seq < bestSeq) {
				bestEff = eff
				bestLane = li
				bestIdx = pi
				bestSeq = p.seq
			}
		}
	}
	if bestLane < 0 {
		return Request{}, nil, nil, false
	}
	p := w.lanes[bestLane][bestIdx]
	lane := w.lanes[bestLane]
	copy(lane[bestIdx:], lane[bestIdx+1:])
	lane[len(lane)-1] = pendingRequest{}
	w.lanes[bestLane] = lane[:len(lane)-1]
	w.pending--
	w.d.metrics.QueueDepthAdd(-1)
	reqCtx, cancel := context.WithCancel(w.d.rootCtx)
	w.active = &activeRequest{req: p.req, cancel: cancel}
	return p.req, reqCtx, cancel, true
}

// finishActive clears the active request after process returns and cancels
// its context.
func (w *tripleWorker) finishActive(cancel context.CancelFunc) {
	w.stateMu.Lock()
	w.active = nil
	w.stateMu.Unlock()
	cancel()
}

func (w *tripleWorker) retire() {
	var removed []Request
	w.d.mu.Lock()
	if !w.alive {
		w.d.mu.Unlock()
		return
	}
	w.alive = false
	if cur, ok := w.d.workers[w.key]; ok && cur == w {
		delete(w.d.workers, w.key)
	}
	w.stateMu.Lock()
	if w.retired {
		w.stateMu.Unlock()
		w.d.mu.Unlock()
		return
	}
	w.retired = true
	for i := range w.lanes {
		for _, p := range w.lanes[i] {
			removed = append(removed, p.req)
		}
		w.lanes[i] = nil
	}
	if len(removed) > 0 {
		w.pending = 0
		w.d.metrics.QueueDepthAdd(-int64(len(removed)))
	}
	if w.active != nil && w.active.cancel != nil {
		w.active.cancel()
	}
	w.stateMu.Unlock()
	w.d.mu.Unlock()
	w.quitOnce.Do(func() { close(w.quit) })
	for _, req := range removed {
		safeOnCancel(req.Events, req.MessageID, w.log)
	}
}

// activeDone reports whether this worker currently has no in-flight request.
func (w *tripleWorker) activeDone() bool {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	return w.active == nil
}

// cancelQueued drops every pending request from the lanes and emits the
// terminal 703 CANCELED event for each, leaving the active request and the
// worker goroutine untouched (Dispatcher.Drain semantics).
func (w *tripleWorker) cancelQueued() {
	var removed []Request
	w.stateMu.Lock()
	for i := range w.lanes {
		for _, p := range w.lanes[i] {
			removed = append(removed, p.req)
		}
		w.lanes[i] = nil
	}
	if len(removed) > 0 {
		w.pending = 0
		w.d.metrics.QueueDepthAdd(-int64(len(removed)))
	}
	w.stateMu.Unlock()
	for _, req := range removed {
		safeOnCancel(req.Events, req.MessageID, w.log)
	}
}

// stopActive cancels only the currently active request's context. Pending
// lanes and the worker goroutine remain, so queued messages survive and run
// after the active one unwinds (SSIP STOP semantics).
func (w *tripleWorker) stopActive() {
	w.stateMu.Lock()
	active := w.active
	w.stateMu.Unlock()
	if active != nil && active.cancel != nil {
		active.cancel()
	}
}

// cancelClient retires the worker (CANCEL/cleanup/shutdown semantics).
func (w *tripleWorker) cancelClient() { w.retire() }

func (w *tripleWorker) cancelMessage(msgID types.MessageID) {
	var removed []Request
	w.stateMu.Lock()
	for i := range w.lanes {
		lane := w.lanes[i]
		out := lane[:0]
		for _, p := range lane {
			if p.req.MessageID == msgID {
				removed = append(removed, p.req)
				continue
			}
			out = append(out, p)
		}
		for j := len(out); j < len(lane); j++ {
			lane[j] = pendingRequest{}
		}
		w.lanes[i] = out
	}
	if len(removed) > 0 {
		w.pending -= len(removed)
		w.d.metrics.QueueDepthAdd(-int64(len(removed)))
	}
	if w.active != nil && w.active.req.MessageID == msgID && w.active.cancel != nil {
		w.active.cancel()
	}
	w.stateMu.Unlock()
	for _, req := range removed {
		safeOnCancel(req.Events, req.MessageID, w.log)
	}
}

func resetIdleTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func (w *tripleWorker) tryIdleExit() bool {
	w.d.mu.Lock()
	defer w.d.mu.Unlock()
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	if w.pending > 0 || w.active != nil {
		return false
	}
	w.alive = false
	if cur, ok := w.d.workers[w.key]; ok && cur == w {
		delete(w.d.workers, w.key)
	}
	return true
}

// run is the worker's owning goroutine. It pops the highest-priority pending
// request, processes it, and blocks on the wake signal / quit / idle timer
// when the lanes are empty.
func (w *tripleWorker) run() {
	defer w.d.wg.Done()
	defer w.drainLanesOnExit()
	defer safego.Recover(w.log, "dispatch.worker.run", func(any) {
		w.d.deregister(w.key, w)
	})

	idle := time.NewTimer(w.d.cfg.IdleTTL)
	defer idle.Stop()

	for {
		select {
		case <-w.quit:
			w.d.deregister(w.key, w)
			return
		default:
		}
		// Pause gate (ADR-0008 §2.2): while the client is paused, do not pop
		// pending requests; wait on the pause transition channel, quit, or the
		// idle timer (an idle worker with no pending work may still exit).
		if paused, ch := w.d.pauseState(w.key.ClientID); paused {
			select {
			case <-w.quit:
				w.d.deregister(w.key, w)
				return
			case <-ch:
			case <-idle.C:
				if w.tryIdleExit() {
					return
				}
				resetIdleTimer(idle, w.d.cfg.IdleTTL)
			}
			continue
		}
		if req, reqCtx, cancel, ok := w.popNextActive(); ok {
			resetIdleTimer(idle, w.d.cfg.IdleTTL)
			w.processProtected(req, reqCtx, cancel)
			w.finishActive(cancel)
			resetIdleTimer(idle, w.d.cfg.IdleTTL)
			continue
		}
		select {
		case <-w.quit:
			w.d.deregister(w.key, w)
			return
		case <-w.wake:
		case <-idle.C:
			if w.tryIdleExit() {
				return
			}
			resetIdleTimer(idle, w.d.cfg.IdleTTL)
		}
	}
}

// drainLanesOnExit emits OnCancel for any queued request left on an abnormal
// exit and adjusts the queue-depth gauge.
func (w *tripleWorker) drainLanesOnExit() {
	w.stateMu.Lock()
	var removed []Request
	for i := range w.lanes {
		for _, p := range w.lanes[i] {
			removed = append(removed, p.req)
		}
		w.lanes[i] = nil
	}
	if len(removed) > 0 {
		w.pending = 0
		w.d.metrics.QueueDepthAdd(-int64(len(removed)))
	}
	w.stateMu.Unlock()
	for _, req := range removed {
		safeOnCancel(req.Events, req.MessageID, w.log)
	}
}

// processProtected runs process and contains a panic to the request that
// caused it: the client gets a terminal error event for that message and the
// worker (and every other triple) keeps running. process's own defers have
// already released the engine gate and cancelled the request context by the
// time this recover runs.
func (w *tripleWorker) processProtected(req Request, reqCtx context.Context, cancel context.CancelFunc) {
	defer safego.Recover(w.log, "dispatch.worker.process", func(v any) {
		safeOnError(req.Events, req.MessageID,
			withErrorClass(fmt.Errorf("dispatch: internal panic: %v", v), metrics.ErrorInternal), w.log)
	})
	w.process(reqCtx, cancel, req)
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
func (w *tripleWorker) process(reqCtx context.Context, cancel context.CancelFunc, req Request) {
	enqueuedAt := req.enqueuedAt
	if enqueuedAt.IsZero() {
		enqueuedAt = time.Now()
	}
	w.d.metrics.ObserveQueueDwell(time.Since(enqueuedAt))
	timing := &requestTiming{enqueuedAt: enqueuedAt}
	if orderingOn() {
		traceOrdering(w.log, "worker.process_enter", req.MessageID, w.key.Engine)
	}
	_ = cancel // run's finishActive cancels after process returns.
	defer func() {
		if orderingOn() {
			traceOrdering(w.log, "worker.process_exit", req.MessageID, w.key.Engine,
				"req_ctx_err", ctxErrString(reqCtx))
		}
	}()

	route, err := w.d.resolveSinkRoute(req.Engine, req.OutputMod)
	if err != nil {
		w.log.Error("dispatch: process: no output module", "msg_id", uint64(req.MessageID), "err", err)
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
	segmented := false
	if os.Getenv("VOICEGO_SEGMENT_SPEAK") == "1" {
		segments = splitSentences(req.Text)
		segmented = len(segments) > 1
	}
	if len(segments) == 0 {
		// Empty / whitespace-only SPEAK: emit one BEGIN / END pair so
		// the FROZEN well-formed-event invariant holds. A request cancelled
		// before any output emits 703 CANCELED only (ADR-0002 §2.4.4).
		if reqCtx.Err() != nil {
			safeOnCancel(req.Events, req.MessageID, w.log)
			return
		}
		safeOnBegin(req.Events, req.MessageID, w.log)
		safeOnEnd(req.Events, req.MessageID, w.log)
		w.d.metrics.ObserveTotal(time.Since(enqueuedAt))
		return
	}
	var wrappedEvents *dropBeginAndEndSink
	if segmented {
		wrappedEvents = &w.wrappedEvents
		wrappedEvents.inner = req.Events
		wrappedEvents.begun = false
		wrappedEvents.ended = false
		wrappedEvents.emitEnd = false
	}
	ps := &requestPauseState{}
	for segIdx, segText := range segments {
		segReq := req
		if segmented {
			wrappedEvents.emitEnd = segIdx == len(segments)-1
			segReq.Events = wrappedEvents
		}
		segReq.Text = segText
		for {
			// Pause between segments (and the race after popping before the
			// first segment starts): once BEGIN crossed, run one 704/705
			// episode around the wait; before BEGIN, park silently.
			if !w.parkIfPaused(reqCtx, segReq.Events, req.MessageID, ps) {
				safeOnCancel(segReq.Events, req.MessageID, w.log)
				return
			}
			outcome := w.processSegment(reqCtx, cancel, segmented, route, segReq, timing, ps)
			if outcome == segPaused {
				if orderingOn() {
					traceOrdering(w.log, "worker.segment_paused_retry", req.MessageID, w.key.Engine)
				}
				continue
			}
			if outcome == segAbort {
				return // cancelled / failed — pending segments dropped
			}
			break
		}
	}
	w.d.metrics.ObserveTotal(time.Since(enqueuedAt))
}

// requestTiming carries per-request timing state from process into
// processSegment/streamChunks so each first-audio clock (synth_start,
// synth_rpc, sink_handoff, first_chunk) is observed at most once per request
// even when sentence segmentation is enabled. All fields are plain values set
// and read only by the owning triple worker goroutine (no allocations).
type requestTiming struct {
	enqueuedAt         time.Time
	firstPCMObserved   bool
	firstPCMAt         time.Time
	segmentSynthSentAt time.Time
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
// forwardMinor2Params populates SynthRequest fields 11..14 (ProtocolMinor 2)
// from the Request snapshot, or clears them with a one-time WARN per feature
// when the target plugin speaks an older minor. Effective minor is
// min(host, plugin); if the catalog/Info is unavailable the host minor is
// assumed (protobuf forward-compatibility makes sending additive fields to an
// older plugin harmless).
func (w *tripleWorker) forwardMinor2Params(dst *enginev1.SynthRequest, req Request) {
	pluginMinor := enginev1.ProtocolMinor
	if cat, ok := w.d.router.Catalog(req.Engine); ok && cat.Info != nil {
		if m := cat.Info.GetProtocolMinor(); m < pluginMinor {
			pluginMinor = m
		}
	}
	if pluginMinor >= 2 {
		dst.PitchRange = int32(req.Params.PitchRange)
		dst.CapLetRecogn = req.CapLetRecogn
		dst.VoiceType = req.VoiceType
		dst.Kind = utteranceKind(req.Kind)
		return
	}
	// Older plugin: fields 11..14 are not understood. Restore the pre-minor-2
	// CHAR/KEY "space" token: the server rewrites "space" -> " " for
	// kind-aware minor-2 plugins, but a minor-1 plugin has no Kind handling
	// and would hand a bare space to its TTS engine (silent on espeak-ng).
	if (req.Kind == types.MsgChar || req.Kind == types.MsgKey) && req.Text == " " {
		dst.Text = "space"
	}
	// Emit a once-per-(engine, feature) WARN only when the client explicitly
	// requested a value the older plugin cannot honour. Fields 9/10
	// (punctuation/spelling) remain on the wire for minor-1 compatibility, but
	// older plugins ignore them; an explicit request still deserves the WARN.
	var dropped []string
	if req.Punctuation != "" {
		dropped = append(dropped, "punctuation")
	}
	if req.Spelling {
		dropped = append(dropped, "spelling")
	}
	if req.Params.PitchRange != 0 {
		dropped = append(dropped, "pitch_range")
	}
	if req.CapLetRecogn != "" {
		dropped = append(dropped, "cap_let_recogn")
	}
	if req.VoiceType != "" {
		dropped = append(dropped, "voice_type")
	}
	if req.Kind != types.MsgSpeak {
		dropped = append(dropped, "kind")
	}
	for _, feature := range dropped {
		w.warnDroppedFeature(feature, req.Engine, pluginMinor)
	}
}

// warnDroppedFeature logs at WARN once per (engine, feature) when a parameter
// is not forwarded because the plugin's protocol minor is below 2. The latch
// lives on the Dispatcher so workers spawned for different clients or voices
// targeting the same engine do not repeat the warning.
func (w *tripleWorker) warnDroppedFeature(feature, engine string, pluginMinor uint32) {
	if !w.d.markFeatureWarned(engine, feature) {
		return
	}
	w.log.Warn("dispatch: parameter not forwarded; engine speaks older protocol minor",
		"engine", engine,
		"feature", feature,
		"plugin_minor", pluginMinor,
		"host_minor", enginev1.ProtocolMinor)
}

// markFeatureWarned records engine+feature as warned and reports whether this
// call was the first for the pair.
func (d *Dispatcher) markFeatureWarned(engine, feature string) bool {
	d.warnMu.Lock()
	defer d.warnMu.Unlock()
	key := engine + "\x00" + feature
	if _, seen := d.warnedFeatures[key]; seen {
		return false
	}
	d.warnedFeatures[key] = struct{}{}
	return true
}

// utteranceKind maps the SSIP verb kind snapshot onto the proto enum.
func utteranceKind(k types.MessageKind) enginev1.UtteranceKind {
	switch k {
	case types.MsgChar:
		return enginev1.UtteranceKind_UTTERANCE_KIND_CHAR
	case types.MsgKey:
		return enginev1.UtteranceKind_UTTERANCE_KIND_KEY
	case types.MsgSoundIcon:
		return enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON
	default:
		return enginev1.UtteranceKind_UTTERANCE_KIND_TEXT
	}
}

type segOutcome int

const (
	segContinue segOutcome = iota // segment completed; continue to the next
	segAbort                      // terminal event already emitted; abort request
	segPaused                     // paused before any audio; retry after resume
)

// attemptPause watches the client pause gate for one pre-Write attempt
// (ADR-0008 §2.2). Before the first Write it cancels attemptCtx when paused;
// enterAudio transitions the attempt to in-audio atomically with respect to
// the watcher and joins the watcher goroutine.
type attemptPause struct {
	mu       sync.Mutex
	inAudio  bool
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func (w *tripleWorker) startAttemptPause(ctx context.Context, cancel context.CancelFunc) *attemptPause {
	ap := &attemptPause{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(ap.done)
		defer safego.Recover(w.log, "dispatch.pause_watcher", nil)
		for {
			paused, ch := w.d.pauseState(w.key.ClientID)
			if paused {
				ap.mu.Lock()
				if !ap.inAudio {
					cancel()
				}
				ap.mu.Unlock()
				return
			}
			select {
			case <-ap.stop:
				return
			case <-ctx.Done():
				return
			case <-ch:
			}
		}
	}()
	return ap
}

// enterAudio disables pause-abort cancellation and joins the watcher. It
// reports false when the watcher already cancelled the attempt because of a
// pause (ctx is done while the outer request context is live).
func (ap *attemptPause) enterAudio(ctx context.Context) bool {
	ap.mu.Lock()
	ok := ctx.Err() == nil
	ap.inAudio = true
	ap.mu.Unlock()
	ap.stopWatcher()
	return ok
}

func (ap *attemptPause) stopWatcher() {
	ap.stopOnce.Do(func() { close(ap.stop) })
	<-ap.done
}

// parkIfPaused waits while the client's pause gate is set (ADR-0008 §2.2).
// When the message already crossed BEGIN (ps.begun), the wait is wrapped in
// one 704/705 episode; before BEGIN it parks silently. Returns false if the
// request was cancelled while parked (caller emits the single 703).
func (w *tripleWorker) parkIfPaused(reqCtx context.Context, es EventSink, msgID types.MessageID, ps *requestPauseState) bool {
	if reqCtx.Err() != nil {
		return false
	}
	paused := false
	for {
		p, ch := w.d.pauseState(w.key.ClientID)
		if !p {
			break
		}
		paused = true
		if reqCtx.Err() != nil {
			return false
		}
		if ps.begun && !ps.episode {
			ps.episode = true
			safeOnPause(es, msgID, w.log)
		}
		select {
		case <-reqCtx.Done():
			return false
		case <-w.quit:
			return false
		case <-ch:
		}
	}
	if reqCtx.Err() != nil {
		return false
	}
	if paused && ps.episode {
		ps.episode = false
		safeOnResume(es, msgID, w.log)
	}
	return true
}

func (w *tripleWorker) processSegment(reqCtx context.Context, reqCancel context.CancelFunc, ownCtx bool, route sinkRoute, req Request, timing *requestTiming, ps *requestPauseState) segOutcome {
	if orderingOn() {
		traceOrdering(w.log, "worker.segment_enter", req.MessageID, w.key.Engine,
			"req_ctx_err", ctxErrString(reqCtx))
	}
	// A request already cancelled (STOP/CANCEL/preemption/retirement) must
	// not take the engine gate or reach the engine: cancel before any output
	// is terminal 703 only (ADR-0002 §2.4.4).
	if reqCtx.Err() != nil {
		if orderingOn() {
			traceOrdering(w.log, "worker.cancelled_before_gate", req.MessageID, w.key.Engine)
		}
		safeOnCancel(req.Events, req.MessageID, w.log)
		return segAbort
	}
	synthReq := &enginev1.SynthRequest{
		Text:        req.Text,
		Voice:       req.Voice,
		Language:    req.Language,
		Rate:        int32(req.Params.Rate),
		Pitch:       int32(req.Params.Pitch),
		Volume:      int32(req.Params.Volume),
		Ssml:        req.SSML,
		UtteranceId: utteranceID(req.ClientID, req.MessageID, w.nextAttemptSeq()),
		Punctuation: req.Punctuation,
		Spelling:    req.Spelling,
	}

	// Single-segment requests reuse the request context directly (no child
	// context allocation per utterance); segmented requests still derive a
	// per-segment context so cancelling one segment does not cancel the
	// request for the next. The request's cancel func is also handed to the
	// lease so preemption can revoke it without another derived context.
	streamCtx := reqCtx
	streamCancel := reqCancel
	if ownCtx {
		streamCtx, streamCancel = context.WithCancel(reqCtx)
		defer streamCancel()
	}
	outerCtx := streamCtx

	// Attempt context (ADR-0008 §2.2): derived from the request/segment ctx;
	// the pause watcher cancels it only while pre-Write. Every blocking step
	// before the first successful Write observes it. Cancellation of outerCtx
	// (STOP/CANCEL/preemption/quit) is always treated as cancellation, never
	// as a pause abort.
	attemptCtx, attemptCancel := context.WithCancel(outerCtx)
	defer attemptCancel()
	ap := w.startAttemptPause(attemptCtx, attemptCancel)
	defer ap.stopWatcher()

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
	gateRelease := w.d.acquireEngineGate(req.Engine, attemptCtx, attemptCancel)
	defer gateRelease()

	if orderingOn() {
		traceOrdering(w.log, "worker.gate_acquired", req.MessageID, w.key.Engine,
			"req_ctx_err", ctxErrString(reqCtx),
			"stream_ctx_err", ctxErrString(streamCtx))
	}
	// Cancellation delivered while waiting on the gate: emit terminal 703
	// without resolving or opening a Synthesize stream.
	if outerCtx.Err() != nil || reqCtx.Err() != nil {
		safeOnCancel(req.Events, req.MessageID, w.log)
		return segAbort
	}
	// Pause delivered while waiting on the gate: abort the attempt silently;
	// the caller parks and retries with a fresh attempt after resume.
	if attemptCtx.Err() != nil {
		return segPaused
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
	client, err := w.d.router.EnsureReady(attemptCtx, req.Engine)
	if err != nil {
		// Outer cancellation always wins. A pre-Write pause cancels attemptCtx
		// and commonly surfaces as context.Canceled from EnsureReady; classify
		// that as a silent pause abort, not a terminal 703.
		if outerCtx.Err() != nil || reqCtx.Err() != nil {
			safeOnCancel(req.Events, req.MessageID, w.log)
			return segAbort
		}
		if attemptCtx.Err() != nil {
			return segPaused
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			safeOnCancel(req.Events, req.MessageID, w.log)
			return segAbort
		}
		switch {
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
		return segAbort
	}

	// Capability snapshot (contract v1.3): taken once per segment after
	// EnsureReady from the cached catalog so every decision for this segment
	// (Cancel RPC gating, SSML stripping, spelling clearing, index-mark /
	// progress filtering, reentrant notice) uses one generation's caps. No
	// gRPC call is made; a respawn refreshes the catalog and the next segment
	// picks up the new bits.
	caps := w.d.capsFor(req.Engine)

	// ProtocolMinor 2 gating: the new per-request fields (pitch_range,
	// cap_let_recogn, voice_type, kind) are only forwarded when the plugin
	// advertised minor >= 2 (effective minor = min(host, plugin)). Older
	// plugins would ignore unknown fields anyway, but dropping them explicitly
	// keeps the wire contract honest and WARNs once if the client actually
	// asked for a value the engine cannot understand.
	w.forwardMinor2Params(synthReq, req)

	// Capability enforcement on the outbound Synthesize request (ADR-0014
	// §2.2): engines advertising supports_ssml=false get text stripped via
	// pkg/api/ssml.Strip and ssml=false (each segment is stripped as its own
	// piece); engines advertising supports_spelling=false get spelling=false.
	// Both WARN once per (engine, feature) when the client actually asked.
	// Plain CHAR/KEY/SOUND_ICON requests never carry ssml=true.
	if !caps.SSML && synthReq.Ssml {
		w.d.warnCapabilityOnce(req.Engine, "ssml")
		synthReq.Text = ssml.Strip(synthReq.Text)
		synthReq.Ssml = false
	}
	if !caps.Spelling && synthReq.Spelling {
		w.d.warnCapabilityOnce(req.Engine, "spelling")
		synthReq.Spelling = false
	}

	// Timestamp the Synthesize call so synth_rpc can measure pure
	// gRPC+engine synthesis for the segment that delivers the first PCM.
	if timing != nil {
		timing.segmentSynthSentAt = time.Now()
	}
	stream, err := client.Synthesize(attemptCtx, synthReq)
	if orderingOn() {
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		traceOrdering(w.log, "worker.synthesize_return", req.MessageID, w.key.Engine,
			"err", errStr,
			"stream_ctx_err", ctxErrString(attemptCtx))
	}
	if err != nil {
		// Cancellation (outer/req ctx, cancelled status) always wins over a
		// concurrent pause.
		st, isGRPC := grpcStatus(err)
		outerCancelled := outerCtx.Err() != nil || reqCtx.Err() != nil
		if outerCancelled || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			(isGRPC && st == grpcCodeCancelled) {
			if !outerCancelled && attemptCtx.Err() != nil {
				// Pause cancellation surfaces as a gRPC CANCELLED status.
				w.cancelPluginUtterance(client, synthReq.UtteranceId, req, caps)
				return segPaused
			}
			// 2026-06-07 plugin Cancel RPC fix: streamCtx is done, but the
			// plugin may have started its backend (CGo backend.synth) before
			// returning the stream. Issue Cancel so its serializer can
			// release before we drop the gate. See cancelPluginUtterance
			// for the dispatcher↔plugin Cancel contract. Skipped entirely when
			// the engine advertises supports_cancel=false (contract 1.3).
			w.cancelPluginUtterance(client, synthReq.UtteranceId, req, caps)
			safeOnCancel(req.Events, req.MessageID, w.log)
			return segAbort
		}
		if attemptCtx.Err() != nil {
			w.cancelPluginUtterance(client, synthReq.UtteranceId, req, caps)
			return segPaused
		}
		wrapped := fmt.Errorf("dispatch: synthesize: %w", err)
		w.log.Error("dispatch: synthesize", "err", err, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSynthesize), w.log)
		return segAbort
	}

	res, lease := w.streamChunks(attemptCtx, outerCtx, streamCancel, stream, client, route, req, timing, ps, ap, attemptCancel, caps)
	if lease != nil {
		defer lease.Release()
	}
	switch res {
	case streamPaused:
		// Pre-Write pause abort (ADR-0008 §2.2 case 1): no terminal event was
		// emitted. Cancel the plugin utterance (old attempt ID), cancel and
		// release any acquired-but-unwritten lease, and let the process loop
		// park/retry after resume. Cancellation racing the abort wins.
		w.cancelPluginUtterance(client, synthReq.UtteranceId, req, caps)
		if lease != nil && (!leasePreempted(lease) || leaseWorkerTerminalCancel(lease)) {
			w.cancelLease(lease, req.MessageID)
		}
		ap.stopWatcher()
		if outerCtx.Err() != nil || reqCtx.Err() != nil || leasePreempted(lease) {
			safeOnCancel(req.Events, req.MessageID, w.log)
			return segAbort
		}
		return segPaused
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
		w.cancelPluginUtterance(client, synthReq.UtteranceId, req, caps)
		// Residual audio must be dropped before the next utterance can
		// write. A preempted lease already has its residual Cancel owned
		// by the arbiter (which runs it before granting the next lease);
		// every other cancellation runs the terminal Cancel here, while
		// still holding the lease, with a fresh bounded background ctx.
		if lease != nil && (!leasePreempted(lease) || leaseWorkerTerminalCancel(lease)) {
			w.cancelLease(lease, req.MessageID)
		}
		return segAbort // OnCancel already emitted; abort segment loop.
	case streamFailed:
		// 2026-06-07 plugin Cancel RPC fix: best-effort cancel on the
		// failure path too. The bounded-Recv wedge branch in
		// streamChunks already called RestartOnWedge which respawns
		// the plugin (Cancel would no-op on a dead client), but the
		// non-wedge stream errors (Recv error / sink write error /
		// 502-class status) leave the plugin alive with a backend that
		// may still be running — we want it to release ASAP so the
		// next SPEAK on this engine doesn't wait on the gate. Skipped when the
		// engine advertises supports_cancel=false (stream ctx cancellation is
		// the guaranteed stop, contract 1.3).
		w.cancelPluginUtterance(client, synthReq.UtteranceId, req, caps)
		// Teardown the sink on failure too: PCM already handed to the device
		// (ALSA hardware buffer / JACK ring) must not keep playing under the
		// next utterance after the engine failed mid-stream.
		if lease != nil && (!leasePreempted(lease) || leaseWorkerTerminalCancel(lease)) {
			w.cancelLease(lease, req.MessageID)
		}
		return segAbort // OnError/format-mismatch already emitted; abort.
	}
	// streamDone for THIS segment. Drain the sink so the segment audio fully
	// plays out before we issue the next Synthesize — keeps the inter-segment
	// gap silent (engine plugin not racing with audio still in the ring).
	// safeOnEnd via the wrapped sink fires for the FINAL segment only.
	if lease != nil {
		if leasePreempted(lease) {
			if leaseWorkerTerminalCancel(lease) {
				w.cancelLease(lease, req.MessageID)
			}
			safeOnCancel(req.Events, req.MessageID, w.log)
			return segAbort
		}
		// Once Drain starts, terminal wins: a PAUSE arriving during Drain does
		// not emit 704/705 and does not defer END (the pause gate remains set
		// for the client's future messages).
		if err := lease.Drain(reqCtx); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
				leasePreempted(lease) || reqCtx.Err() != nil {
				if !leasePreempted(lease) || leaseWorkerTerminalCancel(lease) {
					w.cancelLease(lease, req.MessageID)
				}
				safeOnCancel(req.Events, req.MessageID, w.log)
				return segAbort
			}
			wrapped := fmt.Errorf("dispatch: drain: %w", err)
			w.log.Error("dispatch: drain", "err", err, "msg_id", uint64(req.MessageID))
			w.cancelLease(lease, req.MessageID)
			if errors.Is(err, ErrSinkStuck) {
				safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorInternal), w.log)
			} else {
				safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSink), w.log)
			}
			return segAbort
		}
	}
	// Re-check cancellation after a nil Drain (or a no-PCM streamDone): a
	// sink such as the null sink ignores the context and returns nil, so a
	// cancellation delivered during Drain would otherwise end in 702 END
	// instead of the mandated 703 CANCELED. Drain already completed the
	// lease's single terminal call, so no extra Cancel is issued here.
	if reqCtx.Err() != nil || leasePreempted(lease) {
		if orderingOn() {
			traceOrdering(w.log, "worker.cancelled_before_end", req.MessageID, w.key.Engine)
		}
		safeOnCancel(req.Events, req.MessageID, w.log)
		return segAbort
	}
	// Emit END through req.Events — if it's a dropBeginAndEndSink, the
	// final-segment flag (emitEnd) decides whether to forward to the inner
	// EventSink, so a non-final segment is silent here.
	safeOnEnd(req.Events, req.MessageID, w.log)
	return segContinue
}

func leasePreempted(l Lease) bool {
	if l == nil {
		return false
	}
	select {
	case <-l.Preempted():
		return true
	default:
		return false
	}
}

// leaseWorkerTerminalCancel reports whether a preempted lease expects the
// owning worker to issue the terminal Stream.Cancel/Close itself (ADR-0016
// per-stream ownership). Legacy arbiter leases keep the arbiter-owned residual
// Cancel barrier and return false.
func leaseWorkerTerminalCancel(l Lease) bool {
	if l == nil {
		return false
	}
	type terminalCanceller interface {
		WorkerTerminalCancel() bool
	}
	if tc, ok := l.(terminalCanceller); ok {
		return tc.WorkerTerminalCancel()
	}
	return false
}

func (w *tripleWorker) cancelLease(l Lease, msgID types.MessageID) {
	if l == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), residualCancelTimeout)
	defer cancel()
	if err := l.Cancel(ctx); err != nil {
		w.log.Warn("dispatch: sink Cancel", "err", err, "msg_id", uint64(msgID))
	}
}

// pluginCancelTimeout caps the fire-and-forget Cancel RPC. A wedged
// plugin must not be allowed to delay the worker's gate release — we
// dispatch Cancel asynchronously and a hung RPC is upgraded into a
// wedge by the next SPEAK's bounded-Recv watchdog (which then calls
// RestartOnWedge). 500ms is comfortably above a healthy UDS gRPC
// round-trip and below the watchdog's interChunkDeadline.
const pluginCancelTimeout = 500 * time.Millisecond

// cancelPluginUtterance dispatches the plugin's Cancel RPC for
// utteranceID (SPEC_V2 §2.3) FIRE-AND-FORGET, only when the segment's
// capability snapshot advertises supports_cancel=true (contract v1.3; see
// ADR-0014 §2.2 — supports_cancel=false engines rely solely on
// stream-context cancellation and gate release). It is the dispatcher↔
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
func (w *tripleWorker) cancelPluginUtterance(client SynthClient, utteranceID string, req Request, caps engineCaps) {
	// supports_cancel=false (contract 1.3): NEVER call the Cancel RPC on any
	// path. Stream-context cancellation (already cancelled by the caller on
	// every cancel-class exit) plus the engine-gate release are the guaranteed
	// stop; compliant engines respond to context cancellation.
	if !caps.Cancel {
		return
	}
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
	streamPaused                        // pre-Write pause abort; no terminal emitted.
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
// recvPump is the single bounded-Recv helper goroutine for one stream. It is
// a method (not a closure) so starting it does not allocate a closure object
// per utterance. A panic inside Recv (or a misbehaving stream adapter) becomes
// a stream error for this request instead of killing the process.
func (w *tripleWorker) recvPump(ctx context.Context, stream SynthStream, recvCh chan recvResult) {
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
}

// streamChunks pumps the gRPC Synthesize stream into the sink. attemptCtx is
// cancelled by the pre-Write pause watcher; outerCtx is the request/segment
// context whose cancellation means STOP/CANCEL/preemption. Pause before the
// first successful Write aborts the attempt (streamPaused); pause once audio
// has been written is handled inside this loop via the lease Pause/Resume API
// (ADR-0008 §2.2 case 3).
func (w *tripleWorker) streamChunks(
	attemptCtx context.Context,
	outerCtx context.Context,
	streamCancel context.CancelFunc,
	stream SynthStream,
	client SynthClient,
	route sinkRoute,
	req Request,
	timing *requestTiming,
	ps *requestPauseState,
	ap *attemptPause,
	attemptCancel context.CancelFunc,
	caps engineCaps,
) (streamResult, Lease) {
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
	firstChunkDeadline := w.d.cfg.FirstChunkDeadline
	if firstChunkDeadline <= 0 {
		firstChunkDeadline = 12 * time.Second
	}
	interChunkDeadline := w.d.cfg.InterChunkDeadline
	if interChunkDeadline <= 0 {
		interChunkDeadline = 3 * time.Second
	}
	recvTimer := w.recvTimer
	if recvTimer == nil {
		recvTimer = time.NewTimer(firstChunkDeadline)
		w.recvTimer = recvTimer
	} else {
		resetIdleTimer(recvTimer, firstChunkDeadline)
	}
	defer stopTimer(recvTimer)
	begun := ps.begun
	var lease Lease // acquired lazily on the first PCM chunk
	wrote := false
	var pinned apitypes.PCMFormat
	var hasPinned bool
	defer func() {
		if r := recover(); r != nil {
			if lease != nil {
				lease.Release()
			}
			panic(r)
		}
	}()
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
	go w.recvPump(attemptCtx, stream, recvCh)

	var stashed *recvResult
	for {
		// Pause check at the top of every iteration (before selecting on the
		// next Recv). While paused with a lease the worker does not read
		// recvCh; HTTP/2 flow control stalls the engine and watchdogs are
		// suspended (ADR-0008 §2.2/§2.6).
		if paused, _ := w.pauseState(); paused {
			if !wrote {
				// Pre-Write pause observed before the watcher cancelled the
				// attempt: abort silently with no audio/events.
				if outerCtx.Err() != nil || leasePreempted(lease) {
					if orderingOn() {
						traceOrdering(w.log, "stream.ctx_done", req.MessageID, req.Engine,
							"begun", begun,
							"stream_ctx_err", ctxErrString(outerCtx))
					}
					safeOnCancel(req.Events, req.MessageID, w.log)
					return streamCancelled, lease
				}
				if attemptCancel != nil {
					attemptCancel()
				}
				return streamPaused, lease
			}
			// Suspend the inter-chunk watchdog before the pause wait/Pause
			// call so host-side pause latency is never mistaken for an engine
			// wedge; pauseInAudio re-arms it on resume.
			stopTimer(recvTimer)
			res, done, pending := w.pauseInAudio(outerCtx, attemptCtx, streamCancel, lease, req, ps, recvTimer, interChunkDeadline, recvCh, stashed, client)
			if pending != nil {
				stashed = pending
			}
			if done {
				return res, lease
			}
			continue
		}
		var rr recvResult
		if stashed != nil {
			rr = *stashed
			stashed = nil
		} else {
			var preemptCh <-chan struct{}
			if lease != nil {
				preemptCh = lease.Preempted()
			}
			select {
			case <-attemptCtx.Done():
				if outerCtx.Err() != nil || leasePreempted(lease) {
					if orderingOn() {
						traceOrdering(w.log, "stream.ctx_done", req.MessageID, req.Engine,
							"begun", begun,
							"stream_ctx_err", ctxErrString(outerCtx))
					}
					streamCancel()
					safeOnCancel(req.Events, req.MessageID, w.log)
					return streamCancelled, lease
				}
				if !wrote {
					// Pause watcher cancelled the attempt pre-Write.
					return streamPaused, lease
				}
				// Unexpected cancellation after audio started: cancel path.
				streamCancel()
				safeOnCancel(req.Events, req.MessageID, w.log)
				return streamCancelled, lease
			case <-preemptCh:
				streamCancel()
				safeOnCancel(req.Events, req.MessageID, w.log)
				return streamCancelled, lease
			case <-recvTimer.C:
				// A timer firing concurrently with a pause is discarded, not
				// treated as an engine wedge (ADR-0008 §2.2 case 3).
				if paused, _ := w.pauseState(); paused {
					if wrote {
						// Loop top runs the in-audio pause path; the timer
						// channel was just drained, so re-arm it for the
						// resumed streaming wait in case pause clears before
						// pauseInAudio runs (which resets it again on resume).
						resetIdleTimer(recvTimer, interChunkDeadline)
						continue
					}
					if outerCtx.Err() == nil && !leasePreempted(lease) {
						if attemptCancel != nil {
							attemptCancel()
						}
						continue
					}
				}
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
				// S1/M4: bind the wedge signal to the generation whose stream
				// timed out when the router supports it; fall back to the legacy
				// unbound call only for routers without WedgeRestarter.
				if wr, ok := w.d.router.(WedgeRestarter); ok {
					wr.RestartOnWedgeClient(req.Engine, client)
				} else {
					w.d.router.RestartOnWedge(req.Engine)
				}
				safeOnError(req.Events, req.MessageID,
					withErrorClass(fmt.Errorf("dispatch: engine wedge: stream.Recv exceeded deadline (first=%s inter=%s); engine restart triggered", firstChunkDeadline, interChunkDeadline), metrics.ErrorEngineWedge),
					w.log)
				return streamFailed, lease
			case rr = <-recvCh:
				// A chunk/EOF arriving concurrently with a pause is stashed
				// unprocessed until resume (ADR-0008 §2.2 case 3).
				if paused, _ := w.pauseState(); paused {
					st := rr
					stashed = &st
					continue
				}
			}
		}

		// Both channels can be ready in the same select (a concurrently
		// cancelled request plus a ready Recv result, including io.EOF).
		// Cancellation/preemption wins: emit 703 and never emit 701 or
		// return streamDone for a cancelled request (ADR-0002 §2.4.4).
		if outerCtx.Err() != nil || leasePreempted(lease) {
			if orderingOn() {
				traceOrdering(w.log, "stream.cancelled_on_recv", req.MessageID, req.Engine,
					"begun", begun,
					"stream_ctx_err", ctxErrString(outerCtx),
					"preempted", leasePreempted(lease))
			}
			streamCancel()
			safeOnCancel(req.Events, req.MessageID, w.log)
			return streamCancelled, lease
		}
		if attemptCtx.Err() != nil && !wrote {
			// Pause cancelled the attempt pre-Write; discard any racing result.
			return streamPaused, lease
		}

		// BUG 2 bounded-Recv + ADR-0016 §2.8: the watchdog measures ONLY gaps
		// between chunks of a running Synthesize call. Suspend it while this
		// chunk is processed — lease admission, endpoint open/OpenStream,
		// preemption/slot wait and sink Write are HOST-side waits and must
		// never trip a false engine wedge. It is re-armed at the bottom of
		// the loop, immediately before waiting for the next engine chunk.
		stopTimer(recvTimer)

		if rr.err != nil {
			if errors.Is(rr.err, io.EOF) {
				if !begun {
					// Empty utterance: emit BEGIN so the BEGIN/END pair is
					// always well-formed for the client.
					if orderingOn() {
						traceOrdering(w.log, "stream.eof_empty_begin", req.MessageID, req.Engine)
					}
					safeOnBegin(req.Events, req.MessageID, w.log)
					begun = true
					ps.begun = true
				}
				if orderingOn() {
					traceOrdering(w.log, "stream.eof", req.MessageID, req.Engine, "begun", begun)
				}
				return streamDone, lease
			}
			if orderingOn() {
				traceOrdering(w.log, "stream.recv_err", req.MessageID, req.Engine,
					"err", rr.err.Error(), "begun", begun)
			}
			// Return the opened sink on BOTH outcomes so processSegment can
			// cancel any residual audio (streamFailed) or reset the handle
			// (streamCancelled).
			return w.classifyStreamErr(outerCtx, rr.err, req), lease
		}
		pcm := rr.chunk.GetPcm()
		var format apitypes.PCMFormat
		if len(pcm) > 0 {
			// Strict PCM contract (ADR-0007 §2.5): validate before touching
			// the sink or emitting BEGIN; no zero/unknown defaults and one
			// constant format per Synthesize call.
			var verr error
			format, verr = validateChunkFormat(rr.chunk, &pinned, &hasPinned)
			if verr != nil {
				w.log.Error("dispatch: invalid PCM chunk",
					"err", verr, "msg_id", uint64(req.MessageID), "engine", req.Engine)
				safeOnError(req.Events, req.MessageID, withErrorClass(verr, metrics.ErrorFormatMismatch), w.log)
				return streamFailed, lease
			}
			// First non-empty engine PCM: synth clocks stop at PCM arrival,
			// before 701 BEGIN delivery, lease acquisition and sink write,
			// so a slow event sink does not inflate synth_start and the
			// samples are still recorded if the sink later fails or the
			// request is cancelled after PCM arrival. Empty utterances and
			// cancels before PCM record no sample.
			if timing != nil && !timing.firstPCMObserved {
				now := time.Now()
				timing.firstPCMObserved = true
				timing.firstPCMAt = now
				w.d.metrics.ObserveSynthStart(now.Sub(timing.enqueuedAt))
				if !timing.segmentSynthSentAt.IsZero() {
					w.d.metrics.ObserveSynthRPC(now.Sub(timing.segmentSynthSentAt))
				}
			}
		}
		if !begun {
			// First chunk → 701 BEGIN (host-synthesised, §2.4).
			if orderingOn() {
				traceOrdering(w.log, "stream.first_chunk_begin", req.MessageID, req.Engine,
					"pcm_bytes", len(pcm))
			}
			safeOnBegin(req.Events, req.MessageID, w.log)
			begun = true
			ps.begun = true
		}
		if len(pcm) > 0 {
			if lease == nil {
				// Acquire the output lease on the first PCM chunk, deriving
				// the format from the chunk itself (sample_rate is
				// authoritative per §2.1). Acquire blocks cancellably until
				// the output arbiter grants this utterance the device.
				opened, ok := w.acquireLease(attemptCtx, outerCtx, streamCancel, route, req, format)
				if !ok {
					if outerCtx.Err() != nil || leasePreempted(lease) {
						safeOnCancel(req.Events, req.MessageID, w.log)
						return streamCancelled, nil
					}
					if attemptCtx.Err() != nil {
						return streamPaused, nil
					}
					return streamFailed, nil // acquireLease emitted OnError.
				}
				lease = opened
			}
			if !wrote {
				// Pause during the in-flight first Write is allowed to complete
				// (ADR-0008 §2.2 case 2): transition to in-audio atomically
				// against the pause watcher before touching the sink.
				if !ap.enterAudio(attemptCtx) {
					if outerCtx.Err() != nil || leasePreempted(lease) {
						safeOnCancel(req.Events, req.MessageID, w.log)
						return streamCancelled, lease
					}
					return streamPaused, lease // lease acquired, no audio written.
				}
				if outerCtx.Err() != nil || leasePreempted(lease) {
					safeOnCancel(req.Events, req.MessageID, w.log)
					return streamCancelled, lease
				}
			}
			// Each chunk carries its OWN format (Variant C, §2.1); strict
			// validation has already compared it with the utterance-pinned
			// format. A StreamConfigurable sink reads the per-stream input
			// rate off AudioChunk.Format and resamples to the device rate.
			if err := lease.Write(attemptCtx, apisink.AudioChunk{PCM: pcm, Format: format}); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
					leasePreempted(lease) || outerCtx.Err() != nil {
					safeOnCancel(req.Events, req.MessageID, w.log)
					return streamCancelled, lease
				}
				wrapped := fmt.Errorf("dispatch: write: %w", err)
				w.log.Error("dispatch: write", "err", err, "msg_id", uint64(req.MessageID))
				if errors.Is(err, ErrSinkStuck) {
					w.log.Error("dispatch: write: module stuck", "err", err, "msg_id", uint64(req.MessageID))
					safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorInternal), w.log)
				} else {
					safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSink), w.log)
				}
				return streamFailed, lease
			}
			if !wrote {
				wrote = true
				// First-chunk latency is measured to the first successful
				// sink Write, so lazy sink-open time is included and sink
				// open/cancel/write failures record no sample. 701 BEGIN was
				// emitted earlier on first engine chunk; this is the real
				// first-audio-handoff stop point. sink_handoff isolates the
				// PCM-arrival-to-write portion (lease queue, lazy open,
				// handoff).
				if timing != nil && !timing.firstChunkObserved {
					timing.firstChunkObserved = true
					now := time.Now()
					w.d.metrics.ObserveFirstChunk(now.Sub(timing.enqueuedAt))
					if !timing.firstPCMAt.IsZero() {
						w.d.metrics.ObserveSinkHandoff(now.Sub(timing.firstPCMAt))
					}
				}
			}
			w.d.metrics.AudioBytesWritten(len(pcm))
		}
		// Interleaved IndexMark → 700 INDEX_MARK, AFTER the chunk's PCM was
		// handed to the sink (§2.4 ordering). Engines advertising
		// supports_index_marks=false have their mark events dropped (no 700)
		// with a one-time WARN per engine when an unadvertised mark arrives
		// (contract v1.3, ADR-0014 §2.2).
		if m := rr.chunk.GetMark(); m != nil {
			if caps.IndexMarks {
				safeOnIndexMark(req.Events, req.MessageID, m.GetName(), w.log)
			} else {
				w.d.warnCapabilityOnce(req.Engine, "index_marks")
			}
		}
		// Progress is host-side only (no SSIP progress code exists, §2.4);
		// debug-logged when advertised, dropped with a one-time WARN when the
		// engine did not advertise supports_progress (contract v1.3).
		if pr := rr.chunk.GetProgress(); pr != nil {
			if caps.Progress {
				w.log.Debug("dispatch: engine progress",
					"msg_id", uint64(req.MessageID),
					"engine", req.Engine,
					"percent", pr.GetPercent())
			} else {
				w.d.warnCapabilityOnce(req.Engine, "progress")
			}
		}
		// Host work for this chunk is done; re-arm the inter-chunk watchdog
		// for the wait on the next engine chunk.
		resetIdleTimer(recvTimer, interChunkDeadline)
	}
}

// pauseInAudio runs one in-audio pause episode on the lease (ADR-0008 §2.2
// case 3). It returns (result, done, pending); done=false means the pause
// resolved and the streaming loop continues without emitting events (coalesced
// pause) or after emitting 704 then 705 (observed episode); pending, when
// non-nil, is a stream result received while paused that the caller must
// process on its next loop iteration.
//
// On the resume transition the worker checks whether the engine stream already
// failed or the engine client died while paused. ADR-0008 §2.4 requires an
// engine crash while paused to end in a failure terminal with NO 705; skipping
// Resume/705 also avoids waiting behind buffered chunks that hide the stream
// error: the sink's paused state is cleared by the failure-path lease Cancel
// before the failure terminal is emitted (no 705 is emitted on the error path).
func (w *tripleWorker) pauseInAudio(
	outerCtx context.Context,
	ctx context.Context,
	streamCancel context.CancelFunc,
	lease Lease,
	req Request,
	ps *requestPauseState,
	recvTimer *time.Timer,
	interChunkDeadline time.Duration,
	recvCh <-chan recvResult,
	stashed *recvResult,
	client SynthClient,
) (streamResult, bool, *recvResult) {
	// clearSinkPause clears the sink's paused state synchronously before a
	// terminal event is emitted. The failure/cancel paths in processSegment
	// would otherwise run lease.Cancel only after the terminal event was
	// enqueued, letting a client observe it while the sink is still paused.
	// Preempted legacy leases are cleared by the arbiter's residual Cancel and
	// must not be cancelled here; endpoint leases own their terminal Cancel.
	clearSinkPause := func() {
		if lease != nil && (!leasePreempted(lease) || leaseWorkerTerminalCancel(lease)) {
			w.cancelLease(lease, req.MessageID)
		}
	}
	cancelOut := func() (streamResult, bool, *recvResult) {
		streamCancel()
		clearSinkPause()
		safeOnCancel(req.Events, req.MessageID, w.log)
		return streamCancelled, true, nil
	}
	sinkErr := func(op string, err error) (streamResult, bool, *recvResult) {
		wrapped := fmt.Errorf("dispatch: sink %s: %w", op, err)
		w.log.Error("dispatch: sink "+op, "err", err, "msg_id", uint64(req.MessageID))
		clearSinkPause()
		class := metrics.ErrorSink
		if errors.Is(err, ErrSinkStuck) {
			class = metrics.ErrorInternal
		}
		safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, class), w.log)
		return streamFailed, true, nil
	}
	pending := stashed
	// drainPending inspects at most the single result already ready on recvCh
	// (the worker does not read recvCh while parked, preserving HTTP/2
	// backpressure); more results, if any, stay buffered until the normal loop.
	drainPending := func() {
		if pending != nil {
			return
		}
		select {
		case rr := <-recvCh:
			st := rr
			pending = &st
		default:
		}
	}
	// failPending consumes a pending non-EOF stream error: the stream failed
	// while paused, so emit the failure/cancel terminal and never 705.
	failPending := func() (streamResult, bool) {
		if pending == nil || pending.err == nil || errors.Is(pending.err, io.EOF) {
			return 0, false
		}
		if outerCtx.Err() != nil || leasePreempted(lease) {
			cancelOut()
			return streamCancelled, true
		}
		clearSinkPause()
		return w.classifyStreamErr(outerCtx, pending.err, req), true
	}
	// engineGone reports a crash detected by the supervisor: the stream is
	// dead even if buffered chunks still mask its RPC error. No 705.
	engineGone := func() (streamResult, bool) {
		if w.clientAlive(req.Engine, client) {
			return 0, false
		}
		clearSinkPause()
		wrapped := fmt.Errorf("dispatch: synth stream: engine %s is no longer alive while paused: %w", req.Engine, ErrEngineDead)
		w.log.Error("dispatch: engine died while paused", "engine", req.Engine, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorEngineDead), w.log)
		return streamFailed, true
	}
	if err := lease.Pause(ctx); err != nil {
		if isLeaseCancel(outerCtx, lease, err) {
			return cancelOut()
		}
		return sinkErr("pause", err)
	}
	// Cancellation/preemption can race the Pause call.
	if outerCtx.Err() != nil || leasePreempted(lease) {
		return cancelOut()
	}
	// Coalesced PAUSE->RESUME: the gate is already unpaused when Pause
	// returns; resume the sink and continue without emitting 704/705.
	if paused, _ := w.pauseState(); !paused {
		drainPending()
		if res, failed := failPending(); failed {
			return res, true, nil
		}
		if res, gone := engineGone(); gone {
			return res, true, nil
		}
		if err := lease.Resume(ctx); err != nil {
			if isLeaseCancel(outerCtx, lease, err) {
				return cancelOut()
			}
			return sinkErr("resume", err)
		}
		if outerCtx.Err() != nil || leasePreempted(lease) {
			return cancelOut()
		}
		if res, gone := engineGone(); gone {
			return res, true, nil
		}
		resetIdleTimer(recvTimer, interChunkDeadline)
		return streamDone, false, pending
	}
	if !ps.episode {
		ps.episode = true
		safeOnPause(req.Events, req.MessageID, w.log)
	}
	// Suspend the inter-chunk watchdog while paused; a firing that raced the
	// pause is discarded by stopTimer's drain.
	stopTimer(recvTimer)
	for {
		if outerCtx.Err() != nil || leasePreempted(lease) {
			return cancelOut()
		}
		paused, ch := w.pauseState()
		if !paused {
			break
		}
		select {
		case <-outerCtx.Done():
			return cancelOut()
		case <-lease.Preempted():
			return cancelOut()
		case <-ch:
		}
	}
	if outerCtx.Err() != nil || leasePreempted(lease) {
		return cancelOut()
	}
	drainPending()
	if res, failed := failPending(); failed {
		return res, true, nil
	}
	if res, gone := engineGone(); gone {
		return res, true, nil
	}
	if err := lease.Resume(ctx); err != nil {
		if isLeaseCancel(outerCtx, lease, err) {
			return cancelOut()
		}
		return sinkErr("resume", err)
	}
	if outerCtx.Err() != nil || leasePreempted(lease) {
		// Cancellation raced the Resume: no 705 (ADR-0008 §2.2 case 3).
		return cancelOut()
	}
	// A stream failure or engine crash may have landed while Resume was in
	// flight: still no 705 on the error path.
	drainPending()
	if res, failed := failPending(); failed {
		return res, true, nil
	}
	if res, gone := engineGone(); gone {
		return res, true, nil
	}
	if ps.episode {
		ps.episode = false
		safeOnResume(req.Events, req.MessageID, w.log)
	}
	// Reset the watchdog to the FULL inter-chunk deadline (not the remaining
	// pre-pause budget).
	resetIdleTimer(recvTimer, interChunkDeadline)
	return streamDone, false, pending
}

// clientAlive consults the optional Router extension that tracks whether a
// SynthClient is still backed by a live engine. Routers without it (test
// fakes, minimal adapters) are treated as alive.
func (w *tripleWorker) clientAlive(engine string, client SynthClient) bool {
	sh, ok := w.d.router.(StreamHealth)
	if !ok {
		return true
	}
	return sh.ClientAlive(engine, client)
}

func isLeaseCancel(outerCtx context.Context, lease Lease, err error) bool {
	return outerCtx.Err() != nil || leasePreempted(lease) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// acquireLease asks the output arbiter for the module lease on the first PCM
// chunk. A cancellation while waiting returns ok=false and the caller emits
// 703 without touching the sink; open/format errors emit OnError here.
//
// For an "auto" route the candidate chain is tried in order on eligible
// acquisition/open failures (not cancellation/deadline, not ErrSinkStuck, not
// ErrFormatMismatch): each transition logs one fallback WARN and increments
// voicegod_sink_fallbacks_total{from,to}, and the first success updates the
// source key's sticky choice. Explicit routes have a single candidate and
// never fall back. All candidates failing emits one sink error joining their
// errors.
func (w *tripleWorker) acquireLease(ctx context.Context, outerCtx context.Context, streamCancel context.CancelFunc, route sinkRoute, req Request, pcm apitypes.PCMFormat) (Lease, bool) {
	chain, err := w.d.routeChain(route)
	if err != nil {
		w.log.Error("dispatch: open sink", "err", err, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorSink), w.log)
		return nil, false
	}
	var candErrs []error
	for i, module := range chain {
		a, aerr := w.d.outputOwner(module)
		var lease Lease
		var err error
		if aerr != nil {
			err = aerr
		} else {
			lease, err = a.Acquire(ctx, LeaseRequest{
				Module:    module,
				ClientID:  req.ClientID,
				MessageID: req.MessageID,
				Priority:  req.Priority,
				Format:    pcm,
				cancel:    streamCancel,
			})
		}
		if err == nil {
			if route.auto {
				w.d.setSticky(route.source, module)
			}
			return lease, true
		}
		if ctx.Err() != nil || outerCtx.Err() != nil {
			return nil, false // cancelled/paused while waiting: caller classifies.
		}
		if errors.Is(err, errFormatMismatchInternal) {
			w.log.Error("dispatch: engine/sink PCM format mismatch",
				"err", err, "msg_id", uint64(req.MessageID),
				"chunk_rate", pcm.SampleRate, "chunk_channels", pcm.Channels,
				"chunk_format", uint8(pcm.SampleFormat))
			safeOnError(req.Events, req.MessageID, withErrorClass(ErrFormatMismatch, metrics.ErrorFormatMismatch), w.log)
			return nil, false
		}
		if errors.Is(err, ErrSinkStuck) {
			w.log.Error("dispatch: open sink: module stuck", "err", err, "msg_id", uint64(req.MessageID))
			safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorInternal), w.log)
			return nil, false
		}
		eligibleFallback := route.auto && i+1 < len(chain) &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
		if eligibleFallback {
			w.d.recordFallback(w.log, module, chain[i+1], err)
			candErrs = append(candErrs, fmt.Errorf("%s: %w", module, err))
			continue
		}
		if route.auto && len(candErrs) > 0 {
			candErrs = append(candErrs, fmt.Errorf("%s: %w", module, err))
			finalErr := errors.Join(candErrs...)
			w.log.Error("dispatch: open sink", "err", finalErr, "msg_id", uint64(req.MessageID))
			safeOnError(req.Events, req.MessageID, withErrorClass(finalErr, metrics.ErrorSink), w.log)
			return nil, false
		}
		w.log.Error("dispatch: open sink", "err", err, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorSink), w.log)
		return nil, false
	}
	// Defensive: routeChain is never empty, but treat it as an open failure.
	err = errors.New("dispatch: no output candidate available")
	w.log.Error("dispatch: open sink", "err", err, "msg_id", uint64(req.MessageID))
	safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorSink), w.log)
	return nil, false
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

// safeOnPause/safeOnResume deliver 704/705 to sinks implementing the optional
// PauseEventSink extension; EventSink implementations that do not implement it
// are silently unaffected. Panics are contained like the other safeOn* helpers.
func safeOnPause(es EventSink, id types.MessageID, log *slog.Logger) {
	if es == nil {
		return
	}
	pes, ok := es.(PauseEventSink)
	if !ok {
		return
	}
	defer recoverEventSink(log, "OnPause")
	pes.OnPause(id)
}

func safeOnResume(es EventSink, id types.MessageID, log *slog.Logger) {
	if es == nil {
		return
	}
	pes, ok := es.(PauseEventSink)
	if !ok {
		return
	}
	defer recoverEventSink(log, "OnResume")
	pes.OnResume(id)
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
