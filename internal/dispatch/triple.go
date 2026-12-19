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

// shouldPreempt is the dispatcher's strict-higher preemption predicate.
// Equal-priority rows in types.Preempts (TEXT/TEXT, NOTIFICATION/NOTIFICATION)
// are deliberately not applied until BLOCK group IDs exist: without grouping
// they would cancel a client's pipelined SPEAKs.
func shouldPreempt(pushed, current types.Priority) bool {
	return pushed < current && types.Preempts(pushed, current)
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
// Called with stateMu held.
func (w *tripleWorker) admitLocked(req Request, now time.Time, onAdmitted func()) ([]Request, error) {
	// Compute the preemptible set first so a full queue can accept a
	// strictly-higher-priority request without dropping anything on failure.
	var preempted []Request
	for i := range w.lanes {
		for _, p := range w.lanes[i] {
			if shouldPreempt(req.Priority, p.req.Priority) {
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
				if shouldPreempt(req.Priority, p.req.Priority) {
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
	if w.active != nil && !w.retired && shouldPreempt(req.Priority, w.active.req.Priority) && w.active.cancel != nil {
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
	for segIdx, segText := range segments {
		segReq := req
		if segmented {
			wrappedEvents.emitEnd = segIdx == len(segments)-1
			segReq.Events = wrappedEvents
		}
		segReq.Text = segText
		if w.processSegment(reqCtx, cancel, segmented, outMod, segReq, timing) {
			return // cancelled / failed — pending segments dropped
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

func (w *tripleWorker) processSegment(reqCtx context.Context, reqCancel context.CancelFunc, ownCtx bool, outMod string, req Request, timing *requestTiming) bool {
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
		return true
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
	// Cancellation delivered while waiting on the gate: emit terminal 703
	// without resolving or opening a Synthesize stream.
	if reqCtx.Err() != nil {
		safeOnCancel(req.Events, req.MessageID, w.log)
		return true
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

	// ProtocolMinor 2 gating: the new per-request fields (pitch_range,
	// cap_let_recogn, voice_type, kind) are only forwarded when the plugin
	// advertised minor >= 2 (effective minor = min(host, plugin)). Older
	// plugins would ignore unknown fields anyway, but dropping them explicitly
	// keeps the wire contract honest and WARNs once if the client actually
	// asked for a value the engine cannot understand.
	w.forwardMinor2Params(synthReq, req)

	// Timestamp the Synthesize call so synth_rpc can measure pure
	// gRPC+engine synthesis for the segment that delivers the first PCM.
	if timing != nil {
		timing.segmentSynthSentAt = time.Now()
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

	res, lease := w.streamChunks(streamCtx, streamCancel, stream, outMod, req, timing)
	if lease != nil {
		defer lease.Release()
	}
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
		// Residual audio must be dropped before the next utterance can
		// write. A preempted lease already has its residual Cancel owned
		// by the arbiter (which runs it before granting the next lease);
		// every other cancellation runs the terminal Cancel here, while
		// still holding the lease, with a fresh bounded background ctx.
		if lease != nil && !leasePreempted(lease) {
			w.cancelLease(lease, req.MessageID)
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
		// next utterance after the engine failed mid-stream.
		if lease != nil && !leasePreempted(lease) {
			w.cancelLease(lease, req.MessageID)
		}
		return true // OnError/format-mismatch already emitted; abort.
	}
	// streamDone for THIS segment. Drain the sink so the segment audio fully
	// plays out before we issue the next Synthesize — keeps the inter-segment
	// gap silent (engine plugin not racing with audio still in the ring).
	// safeOnEnd via the wrapped sink fires for the FINAL segment only.
	if lease != nil {
		if leasePreempted(lease) {
			safeOnCancel(req.Events, req.MessageID, w.log)
			return true
		}
		if err := lease.Drain(reqCtx); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
				leasePreempted(lease) || reqCtx.Err() != nil {
				if !leasePreempted(lease) {
					w.cancelLease(lease, req.MessageID)
				}
				safeOnCancel(req.Events, req.MessageID, w.log)
				return true
			}
			wrapped := fmt.Errorf("dispatch: drain: %w", err)
			w.log.Error("dispatch: drain", "err", err, "msg_id", uint64(req.MessageID))
			w.cancelLease(lease, req.MessageID)
			safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSink), w.log)
			return true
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
		return true
	}
	// Emit END through req.Events — if it's a dropBeginAndEndSink, the
	// final-segment flag (emitEnd) decides whether to forward to the inner
	// EventSink, so a non-final segment is silent here.
	safeOnEnd(req.Events, req.MessageID, w.log)
	return false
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

func (w *tripleWorker) streamChunks(ctx context.Context, streamCancel context.CancelFunc, stream SynthStream, outMod string, req Request, timing *requestTiming) (streamResult, Lease) {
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
	begun := false
	var lease Lease // acquired lazily on the first PCM chunk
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
	go w.recvPump(ctx, stream, recvCh)

	for {
		var preemptCh <-chan struct{}
		if lease != nil {
			preemptCh = lease.Preempted()
		}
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
			return streamCancelled, lease
		case <-preemptCh:
			streamCancel()
			safeOnCancel(req.Events, req.MessageID, w.log)
			return streamCancelled, lease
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
			return streamFailed, lease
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
			// Both channels can be ready in the same select (a concurrently
			// cancelled request plus a ready Recv result, including io.EOF).
			// Cancellation/preemption wins: emit 703 and never emit 701 or
			// return streamDone for a cancelled request (ADR-0002 §2.4.4).
			if ctx.Err() != nil || leasePreempted(lease) {
				if orderingOn() {
					traceOrdering(w.log, "stream.cancelled_on_recv", req.MessageID, req.Engine,
						"begun", begun,
						"stream_ctx_err", ctxErrString(ctx),
						"preempted", leasePreempted(lease))
				}
				streamCancel()
				safeOnCancel(req.Events, req.MessageID, w.log)
				return streamCancelled, lease
			}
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
					return streamDone, lease
				}
				if orderingOn() {
					traceOrdering(w.log, "stream.recv_err", req.MessageID, req.Engine,
						"err", rr.err.Error(), "begun", begun)
				}
				// Return the opened sink on BOTH outcomes so processSegment can
				// cancel any residual audio (streamFailed) or reset the handle
				// (streamCancelled).
				return w.classifyStreamErr(ctx, rr.err, req), lease
			}
			pcm := rr.chunk.GetPcm()
			if len(pcm) > 0 {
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
			}
			if len(pcm) > 0 {
				if lease == nil {
					// Acquire the output lease on the first PCM chunk, deriving
					// the format from the chunk itself (sample_rate is
					// authoritative per §2.1). Acquire blocks cancellably until
					// the output arbiter grants this utterance the device.
					opened, ok := w.acquireLease(ctx, streamCancel, outMod, req, rr.chunk)
					if !ok {
						if ctx.Err() != nil {
							safeOnCancel(req.Events, req.MessageID, w.log)
							return streamCancelled, nil
						}
						return streamFailed, nil // acquireLease emitted OnError.
					}
					lease = opened
				}
				// Each chunk carries its OWN format (Variant C, §2.1). A
				// StreamConfigurable sink reads the per-stream input rate off
				// AudioChunk.Format and resamples to the device rate. Pass the
				// chunk's authoritative rate/channels/format through.
				if err := lease.Write(ctx, apisink.AudioChunk{PCM: pcm, Format: chunkFormat(rr.chunk)}); err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
						leasePreempted(lease) || ctx.Err() != nil {
						safeOnCancel(req.Events, req.MessageID, w.log)
						return streamCancelled, lease
					}
					wrapped := fmt.Errorf("dispatch: write: %w", err)
					w.log.Error("dispatch: write", "err", err, "msg_id", uint64(req.MessageID))
					safeOnError(req.Events, req.MessageID, withErrorClass(wrapped, metrics.ErrorSink), w.log)
					return streamFailed, lease
				}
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

// acquireLease asks the output arbiter for the module lease on the first PCM
// chunk. A cancellation while waiting returns ok=false and the caller emits
// 703 without touching the sink; open/format errors emit OnError here.
func (w *tripleWorker) acquireLease(ctx context.Context, streamCancel context.CancelFunc, outMod string, req Request, chunk *enginev1.AudioChunk) (Lease, bool) {
	a, err := w.d.arbiter(outMod)
	if err != nil {
		w.log.Error("dispatch: open sink", "err", err, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorSink), w.log)
		return nil, false
	}
	pcm := chunkFormat(chunk)
	lease, err := a.Acquire(ctx, LeaseRequest{
		Module:    outMod,
		ClientID:  req.ClientID,
		MessageID: req.MessageID,
		Priority:  req.Priority,
		Format:    pcm,
		cancel:    streamCancel,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, false // request cancelled while waiting: caller reports 703.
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
		w.log.Error("dispatch: open sink", "err", err, "msg_id", uint64(req.MessageID))
		safeOnError(req.Events, req.MessageID, withErrorClass(err, metrics.ErrorSink), w.log)
		return nil, false
	}
	return lease, true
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

func safeOnError(es EventSink, id types.MessageID, err error, log *slog.Logger) {
	defer recoverEventSink(log, "OnError")
	es.OnError(id, err)
}

func recoverEventSink(log *slog.Logger, name string) {
	if r := recover(); r != nil {
		safego.Report(log, "dispatch.eventsink."+name, r)
	}
}
