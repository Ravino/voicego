package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/metrics"
	"voicego/internal/safego"
	itypes "voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// endpointRuntime owns one configured output endpoint and its single shared
// backend session (ADR-0016). The controller goroutine owns the state machine;
// stream methods are executed by the owning triple workers, one stream per
// worker, never under a host lock.
type endpointRTSstate uint8

const (
	epClosed endpointRTSstate = iota
	epOpening
	epReady
	epRecovering
	epClosing
	epFinal
)

type endpointOpenAttempt struct {
	id          uint64
	plugin      apisink.Plugin
	endpoint    apisink.Endpoint
	cfg         apisink.Config
	pcm         apitypes.PCMFormat
	owned       bool
	startedAt   time.Time
	prewarmOnly bool
	openCancel  context.CancelFunc
	resultCh    chan error
}

type endpointLateOpen struct {
	attempt *endpointOpenAttempt
	err     error
}

type endpointSession struct {
	rt                 *endpointRuntime
	plugin             apisink.Plugin
	endpoint           apisink.Endpoint
	format             apitypes.PCMFormat
	streamConfigurable bool
	shared             bool
	maxStreams         int // 0 = unbounded (only valid when shared)
	active             map[*endpointLease]struct{}
	pending            map[*epWaiter]struct{}
	recovering         bool
	closing            bool
	closeStarted       bool
	closeErr           error
	events             <-chan apisink.Event
	done               chan struct{}
	doneOnce           sync.Once
	unknownEventLog    bool
}

func (s *endpointSession) finish() {
	if s != nil && s.done != nil {
		s.doneOnce.Do(func() { close(s.done) })
	}
}

type epReqKind uint8

const (
	epReqAcquire epReqKind = iota
	epReqAbandonAcquire
	epReqPrewarm
	epReqAbandonPrewarm
	epReqRelease
	epReqStuck
	epReqStuckDone
	epReqLost
	epReqTeardownFailed
	epReqClose
	epReqWaiters
	epReqPrewarms
)

type epRequest struct {
	kind       epReqKind
	ctx        context.Context
	req        LeaseRequest
	format     apitypes.PCMFormat
	waiter     *epWaiter
	prewarm    *epPrewarmWaiter
	lease      *endpointLease
	sess       *endpointSession
	cause      error
	ack        chan struct{}
	reply      chan int
	closeReply chan error
}

type epAcquireReply struct {
	lease Lease
	err   error
}

type epWaiter struct {
	req         LeaseRequest
	seq         uint64
	admitTime   time.Time
	ctx         context.Context
	done        chan epAcquireReply
	abandonAck  chan struct{}
	abandonOnce sync.Once
	cancelled   atomic.Bool
	opening     bool
	openCancel  context.CancelFunc
	lease       *endpointLease // controller-owned; set on grant
	// waitForSlot marks a waiter requeued by ErrBusy demotion: it waits for an
	// active slot to free instead of preempting in-flight streams.
	waitForSlot bool
	// sharedOpen records that the current OpenStream attempt was issued while
	// the session was shared, so concurrent ErrBusy results completing after
	// another open already triggered demotion still requeue.
	sharedOpen bool
}

type epPrewarmWaiter struct {
	format      apitypes.PCMFormat
	seq         uint64
	admitTime   time.Time
	ctx         context.Context
	done        chan error
	abandonAck  chan struct{}
	abandonOnce sync.Once
	cancelled   atomic.Bool
}

type epStreamResult struct {
	waiter   *epWaiter
	session  *endpointSession
	stream   apisink.Stream
	err      error
	streamID uint64
}

type epCloseResult struct {
	session *endpointSession
	err     error
	errText string
}

type epStuckDone struct {
	lease      *endpointLease
	cleanupErr error
}

type endpointRuntime struct {
	d        *Dispatcher
	module   string
	kind     string
	cfg      apisink.Config
	configed apisink.Plugin
	logger   *slog.Logger
	metrics  *metrics.Registry
	rootCtx  context.Context

	factory        func(string) (apisink.Plugin, error)
	openTimeout    time.Duration
	closeWait      time.Duration
	backoff        func(int) time.Duration
	lateGrace      time.Duration
	teardownBudget time.Duration

	reqCh         chan epRequest
	streamCh      chan epStreamResult
	lateCh        chan endpointLateOpen
	opDoneCh      chan epStuckDone
	closeResCh    chan epCloseResult
	discardDoneCh chan struct{}
	stopCh        chan struct{}
	done          chan struct{}
	startOnce     sync.Once

	// controller-owned state
	state           endpointRTSstate
	sess            *endpointSession
	opening         *endpointOpenAttempt
	openTimer       *time.Timer
	closeTimer      *time.Timer
	fenceTimer      *time.Timer
	lateOpens       int
	lateAt          time.Time
	used            bool
	failures        int
	nextTry         time.Time
	lastErr         error
	waiters         []*epWaiter
	prewarms        []*epPrewarmWaiter
	nextSeq         uint64
	nextStream      uint64
	nextAttempt     uint64
	closeErrors     []error
	closeWaiters    []chan error
	discards        atomic.Int64
	demoted         bool
	demoteWarned    bool
	streamCfgWarned bool
	resetRate       int
}

func newEndpointRuntime(d *Dispatcher, module, kind string, cfg apisink.Config, plugin apisink.Plugin, logger *slog.Logger, ctx context.Context) *endpointRuntime {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	openTimeout := d.cfg.SinkOpenTimeout
	if openTimeout <= 0 {
		openTimeout = defaultSinkOpenTimeout
	}
	if kind == "" {
		kind = cfg.Name
	}
	if kind == "" {
		kind = module
	}
	return &endpointRuntime{
		d:              d,
		module:         module,
		kind:           kind,
		cfg:            cfg,
		configed:       plugin,
		logger:         logger,
		metrics:        d.metrics,
		rootCtx:        ctx,
		factory:        d.cfg.SinkFactory,
		openTimeout:    openTimeout,
		closeWait:      sinkCloseWait,
		backoff:        defaultSinkBackoff,
		lateGrace:      lateOpenGrace,
		teardownBudget: defaultTeardownBudget,
		reqCh:          make(chan epRequest),
		streamCh:       make(chan epStreamResult),
		lateCh:         make(chan endpointLateOpen),
		opDoneCh:       make(chan epStuckDone),
		closeResCh:     make(chan epCloseResult),
		discardDoneCh:  make(chan struct{}),
		stopCh:         make(chan struct{}),
		done:           make(chan struct{}),
		state:          epClosed,
	}
}

func (rt *endpointRuntime) now() time.Time { return rt.d.nowFunc() }

func (rt *endpointRuntime) ensureStarted() {
	rt.startOnce.Do(func() { go rt.run() })
}

func (rt *endpointRuntime) run() {
	defer close(rt.done)
	defer safego.Recover(rt.logger, "dispatch.endpoint_runtime", nil)
	for {
		var eventCh <-chan apisink.Event
		if rt.sess != nil && rt.sess.events != nil && !rt.sess.recovering && !rt.sess.closing {
			eventCh = rt.sess.events
		}
		var openResultCh <-chan error
		if rt.opening != nil {
			openResultCh = rt.opening.resultCh
		}
		var openTimerC <-chan time.Time
		if rt.openTimer != nil {
			openTimerC = rt.openTimer.C
		}
		var closeTimerC <-chan time.Time
		if rt.closeTimer != nil {
			closeTimerC = rt.closeTimer.C
		}
		var fenceTimerC <-chan time.Time
		if rt.fenceTimer != nil {
			fenceTimerC = rt.fenceTimer.C
		}
		select {
		case <-rt.stopCh:
			return
		case req := <-rt.reqCh:
			rt.handleRequest(req)
		case res := <-rt.streamCh:
			rt.handleStreamResult(res)
		case res := <-rt.lateCh:
			rt.handleLateOpen(res)
		case done := <-rt.opDoneCh:
			rt.handleStuckDone(done)
		case res := <-rt.closeResCh:
			rt.handleCloseResult(res)
		case <-rt.discardDoneCh:
			rt.discards.Add(-1)
		case err := <-openResultCh:
			rt.handleOpenResult(rt.opening, err)
		case ev, ok := <-eventCh:
			if !ok {
				if rt.sess != nil {
					rt.sess.events = nil
				}
			} else {
				rt.handleDeviceEvent(ev)
			}
		case <-openTimerC:
			rt.handleOpenTimeout()
		case <-closeTimerC:
			rt.handleCloseTimeout()
		case <-fenceTimerC:
			rt.handleCloseFenceTimeout()
		}
		rt.drive()
		if rt.state == epFinal {
			return
		}
	}
}

func (rt *endpointRuntime) drive() {
	if rt.state == epFinal {
		return
	}
	rt.pruneWaiters()
	for i := 0; i < 128; i++ {
		if !rt.stepOnce() {
			return
		}
	}
}

func (rt *endpointRuntime) stepOnce() bool {
	switch rt.state {
	case epClosed:
		if len(rt.waiters) > 0 || len(rt.prewarms) > 0 {
			return rt.maybeStartOpen()
		}
	case epReady:
		return rt.admitReady()
	case epRecovering:
		return rt.stepRecovery()
	case epClosing:
		return rt.stepClosing()
	}
	return false
}

func (rt *endpointRuntime) pruneWaiters() {
	if len(rt.waiters) > 0 {
		kept := rt.waiters[:0]
		for _, w := range rt.waiters {
			if w.cancelled.Load() || w.ctx.Err() != nil {
				err := w.ctx.Err()
				if err == nil {
					err = context.Canceled
				}
				sendEpAcquire(w.done, epAcquireReply{err: err})
				continue
			}
			kept = append(kept, w)
		}
		for i := len(kept); i < len(rt.waiters); i++ {
			rt.waiters[i] = nil
		}
		rt.waiters = kept
	}
	if len(rt.prewarms) > 0 {
		kept := rt.prewarms[:0]
		for _, pw := range rt.prewarms {
			if pw.cancelled.Load() || pw.ctx.Err() != nil {
				err := pw.ctx.Err()
				if err == nil {
					err = context.Canceled
				}
				sendEpErr(pw.done, err)
				continue
			}
			kept = append(kept, pw)
		}
		for i := len(kept); i < len(rt.prewarms); i++ {
			rt.prewarms[i] = nil
		}
		rt.prewarms = kept
	}
}

func sendEpAcquire(ch chan epAcquireReply, r epAcquireReply) {
	if ch == nil {
		return
	}
	select {
	case ch <- r:
	default:
	}
}

func sendEpErr(ch chan error, err error) {
	if ch == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
}

func (rt *endpointRuntime) Acquire(ctx context.Context, req LeaseRequest) (Lease, error) {
	if ctx == nil {
		return nil, errors.New("dispatch: Acquire: nil ctx")
	}
	if req.Module == "" {
		req.Module = rt.module
	}
	rt.ensureStarted()
	w := &epWaiter{
		req:  req,
		ctx:  ctx,
		done: make(chan epAcquireReply, 1),
	}
	select {
	case rt.reqCh <- epRequest{kind: epReqAcquire, ctx: ctx, req: req, waiter: w}:
	case <-rt.done:
		return nil, ErrShutdown
	}
	select {
	case r := <-w.done:
		if r.err != nil {
			return nil, r.err
		}
		if err := ctx.Err(); err != nil {
			if r.lease != nil {
				abandonLeaseAsync(r.lease)
			}
			return nil, err
		}
		return r.lease, nil
	case <-ctx.Done():
		w.cancelled.Store(true)
		ack := make(chan struct{})
		w.abandonAck = ack
		select {
		case rt.reqCh <- epRequest{kind: epReqAbandonAcquire, waiter: w}:
			select {
			case <-ack:
			case <-rt.done:
			}
		case <-rt.done:
		}
		select {
		case r := <-w.done:
			if r.lease != nil {
				abandonLeaseAsync(r.lease)
			}
		default:
		}
		return nil, ctx.Err()
	case <-rt.done:
		return nil, ErrShutdown
	}
}

func (rt *endpointRuntime) Prewarm(ctx context.Context, _ string, format apitypes.PCMFormat) error {
	if ctx == nil {
		return errors.New("dispatch: Prewarm: nil ctx")
	}
	rt.ensureStarted()
	pw := &epPrewarmWaiter{
		format:     format,
		ctx:        ctx,
		done:       make(chan error, 1),
		abandonAck: make(chan struct{}),
	}
	select {
	case rt.reqCh <- epRequest{kind: epReqPrewarm, ctx: ctx, format: format, prewarm: pw}:
	case <-ctx.Done():
		return ctx.Err()
	case <-rt.done:
		return ErrShutdown
	}
	select {
	case err := <-pw.done:
		return err
	case <-ctx.Done():
		pw.cancelled.Store(true)
		select {
		case rt.reqCh <- epRequest{kind: epReqAbandonPrewarm, prewarm: pw}:
			select {
			case <-pw.abandonAck:
			case <-rt.done:
			}
		case <-rt.done:
		}
		return ctx.Err()
	case <-rt.done:
		return ErrShutdown
	}
}

func (rt *endpointRuntime) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rt.ensureStarted()
	reply := make(chan error, 1)
	select {
	case rt.reqCh <- epRequest{kind: epReqClose, ctx: ctx, closeReply: reply}:
	case <-rt.done:
		return nil
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-rt.done:
		// The control goroutine sends the close result before closing done;
		// when both become ready the select may pick done, so drain reply
		// first instead of discarding a recorded close error.
		select {
		case err := <-reply:
			return err
		default:
			return nil
		}
	}
}

func (rt *endpointRuntime) waitersCount() int {
	rt.ensureStarted()
	reply := make(chan int, 1)
	select {
	case rt.reqCh <- epRequest{kind: epReqWaiters, reply: reply}:
	case <-rt.done:
		return -1
	}
	select {
	case n := <-reply:
		return n
	case <-rt.done:
		return -1
	}
}

func (rt *endpointRuntime) prewarmsCount() int {
	rt.ensureStarted()
	reply := make(chan int, 1)
	select {
	case rt.reqCh <- epRequest{kind: epReqPrewarms, reply: reply}:
	case <-rt.done:
		return -1
	}
	select {
	case n := <-reply:
		return n
	case <-rt.done:
		return -1
	}
}

func (rt *endpointRuntime) sendRequest(req epRequest) bool {
	select {
	case rt.reqCh <- req:
		return true
	case <-rt.done:
		return false
	}
}

func (rt *endpointRuntime) handleRequest(req epRequest) {
	switch req.kind {
	case epReqAcquire:
		rt.handleAcquire(req)
	case epReqAbandonAcquire:
		rt.handleAbandonAcquire(req.waiter)
	case epReqPrewarm:
		rt.handlePrewarm(req)
	case epReqAbandonPrewarm:
		rt.handleAbandonPrewarm(req.prewarm)
	case epReqRelease:
		rt.handleRelease(req.lease)
	case epReqStuck:
		if req.ack != nil {
			close(req.ack)
		}
	case epReqStuckDone:
		rt.handleStuckDone(epStuckDone{lease: req.lease, cleanupErr: req.cause})
	case epReqLost:
		if req.sess != nil && rt.sess == req.sess {
			rt.beginRecovery(req.sess, req.cause, 0)
		}
		if req.ack != nil {
			close(req.ack)
		}
	case epReqTeardownFailed:
		rt.handleTeardownFailed(req.lease, req.cause)
		if req.ack != nil {
			close(req.ack)
		}
	case epReqClose:
		rt.handleCloseRequest(req)
	case epReqWaiters:
		if req.reply != nil {
			select {
			case req.reply <- len(rt.waiters):
			default:
			}
		}
	case epReqPrewarms:
		if req.reply != nil {
			select {
			case req.reply <- len(rt.prewarms):
			default:
			}
		}
	}
}

func (rt *endpointRuntime) handleAcquire(req epRequest) {
	w := req.waiter
	if rt.state == epClosing || rt.state == epFinal {
		sendEpAcquire(w.done, epAcquireReply{err: ErrShutdown})
		return
	}
	if w.ctx.Err() != nil {
		sendEpAcquire(w.done, epAcquireReply{err: w.ctx.Err()})
		return
	}
	w.seq = rt.nextSeq
	w.admitTime = rt.now()
	rt.nextSeq++
	rt.waiters = append(rt.waiters, w)
}

func (rt *endpointRuntime) handleAbandonAcquire(w *epWaiter) {
	if w == nil {
		return
	}
	w.cancelled.Store(true)
	removed := false
	for i, q := range rt.waiters {
		if q == w {
			rt.waiters = append(rt.waiters[:i], rt.waiters[i+1:]...)
			removed = true
			break
		}
	}
	if w.opening && w.openCancel != nil {
		w.openCancel()
	}
	if !removed && w.lease != nil {
		l := w.lease
		w.lease = nil
		abandonLeaseAsync(l)
	}
	if w.abandonAck != nil {
		w.abandonOnce.Do(func() { close(w.abandonAck) })
	}
}

func (rt *endpointRuntime) handlePrewarm(req epRequest) {
	pw := req.prewarm
	if rt.state == epClosing || rt.state == epFinal {
		sendEpErr(pw.done, ErrShutdown)
		return
	}
	if pw.ctx.Err() != nil {
		sendEpErr(pw.done, pw.ctx.Err())
		return
	}
	if rt.state == epReady && rt.sess != nil && !rt.sess.recovering {
		if !rt.sess.shared && !rt.sess.streamConfigurable &&
			!formatCompatible(rt.sess.format, rt.sess.streamConfigurable, pw.format) {
			rt.settlePrewarm(pw, formatMismatchError(rt.module, rt.sess.format, rt.sess.streamConfigurable, pw.format))
			return
		}
		rt.settlePrewarm(pw, nil)
		return
	}
	pw.seq = rt.nextSeq
	pw.admitTime = rt.now()
	rt.nextSeq++
	rt.prewarms = append(rt.prewarms, pw)
}

func (rt *endpointRuntime) handleAbandonPrewarm(pw *epPrewarmWaiter) {
	if pw == nil {
		return
	}
	pw.cancelled.Store(true)
	for i, q := range rt.prewarms {
		if q == pw {
			rt.prewarms = append(rt.prewarms[:i], rt.prewarms[i+1:]...)
			break
		}
	}
	if pw.abandonAck != nil {
		pw.abandonOnce.Do(func() { close(pw.abandonAck) })
	}
}

func (rt *endpointRuntime) settlePrewarm(pw *epPrewarmWaiter, err error) {
	if pw == nil || pw.cancelled.Load() || pw.ctx.Err() != nil {
		return
	}
	if err == nil {
		rt.metrics.SinkPrewarmOK()
	} else if !prewarmAborted(err) {
		rt.metrics.SinkPrewarmFail()
	}
	sendEpErr(pw.done, err)
}

func (rt *endpointRuntime) settlePrewarms(err error) {
	if len(rt.prewarms) == 0 {
		return
	}
	for _, pw := range rt.prewarms {
		rt.settlePrewarm(pw, err)
	}
	for i := range rt.prewarms {
		rt.prewarms[i] = nil
	}
	rt.prewarms = nil
}

func (rt *endpointRuntime) failAllWaiters(err error) {
	for _, w := range rt.waiters {
		sendEpAcquire(w.done, epAcquireReply{err: err})
	}
	rt.waiters = nil
	rt.settlePrewarms(err)
}

func (rt *endpointRuntime) hasLiveWaiters() bool {
	for _, w := range rt.waiters {
		if !w.cancelled.Load() && w.ctx.Err() == nil {
			return true
		}
	}
	return false
}

func (rt *endpointRuntime) nextOpenFormat() (apitypes.PCMFormat, bool) {
	var bestSeq uint64 = ^uint64(0)
	var pcm apitypes.PCMFormat
	found := false
	for _, w := range rt.waiters {
		if w.cancelled.Load() || w.ctx.Err() != nil {
			continue
		}
		if !found || w.seq < bestSeq {
			bestSeq = w.seq
			pcm = w.req.Format
			found = true
		}
	}
	if found {
		return pcm, true
	}
	for _, pw := range rt.prewarms {
		if pw.cancelled.Load() || pw.ctx.Err() != nil {
			continue
		}
		if !found || pw.seq < bestSeq {
			bestSeq = pw.seq
			pcm = pw.format
			found = true
		}
	}
	return pcm, found
}

func (rt *endpointRuntime) openBlockedError(now time.Time) error {
	if rt.lateOpens >= maxLateOpens || (rt.lateOpens > 0 && now.Sub(rt.lateAt) < rt.lateGrace) {
		if rt.lastErr != nil {
			return fmt.Errorf("%w (previous open attempt still pending)", rt.lastErr)
		}
		return fmt.Errorf("dispatch: open sink %q: previous open attempt still pending", rt.module)
	}
	if now.Before(rt.nextTry) {
		wait := rt.nextTry.Sub(now)
		if rt.lastErr != nil {
			return fmt.Errorf("%w (next open attempt in %s)", rt.lastErr, wait.Round(time.Millisecond))
		}
		return fmt.Errorf("dispatch: open sink %q: next open attempt in %s", rt.module, wait.Round(time.Millisecond))
	}
	return nil
}

func (rt *endpointRuntime) maybeStartOpen() bool {
	now := rt.now()
	if err := rt.openBlockedError(now); err != nil {
		rt.failAllWaiters(err)
		return true
	}
	pcm, ok := rt.nextOpenFormat()
	if !ok {
		return false
	}
	var plugin apisink.Plugin
	var err error
	if !rt.used || rt.factory == nil {
		rt.used = true
		plugin = rt.configed
	} else {
		arg := rt.kind
		if arg == "" {
			arg = rt.module
		}
		plugin, err = rt.factory(arg)
		if err != nil {
			ferr := fmt.Errorf("dispatch: rebuild sink %q: %w", rt.module, err)
			if !rt.hasLiveWaiters() {
				rt.handlePrewarmOnlyOpenFailure(ferr, 0)
			} else {
				rt.handleOpenFailure(ferr, 0)
			}
			return true
		}
	}
	if plugin == nil {
		ferr := fmt.Errorf("dispatch: rebuild sink %q: nil plugin", rt.module)
		if !rt.hasLiveWaiters() {
			rt.handlePrewarmOnlyOpenFailure(ferr, 0)
		} else {
			rt.handleOpenFailure(ferr, 0)
		}
		return true
	}
	ep, ok := plugin.(apisink.Endpoint)
	if !ok {
		ferr := fmt.Errorf("dispatch: sink %q does not implement sink.Endpoint", rt.module)
		if !rt.hasLiveWaiters() {
			rt.handlePrewarmOnlyOpenFailure(ferr, 0)
		} else {
			rt.handleOpenFailure(ferr, 0)
		}
		if rt.factory != nil {
			rt.discardPlugin(plugin)
		}
		return true
	}
	cfg := rt.cfg
	if cfg.Name == "" {
		cfg.Name = rt.kind
	}
	if cfg.EndpointID == "" {
		cfg.EndpointID = rt.module
	}
	if cfg.Format.SampleRate <= 0 {
		cfg.Format = pcm
	}
	if rt.resetRate > 0 {
		cfg.Format.SampleRate = rt.resetRate
	}
	rt.nextAttempt++
	att := &endpointOpenAttempt{
		id:          rt.nextAttempt,
		plugin:      plugin,
		endpoint:    ep,
		cfg:         cfg,
		pcm:         cfg.Format,
		owned:       rt.factory != nil,
		startedAt:   time.Now(),
		prewarmOnly: !rt.hasLiveWaiters(),
		resultCh:    make(chan error, 1),
	}
	rt.opening = att
	rt.state = epOpening
	rt.openTimer = time.NewTimer(rt.openTimeout)
	timeout := rt.openTimeout
	root := rt.rootCtx
	if root == nil {
		root = context.Background()
	}
	openCtx, openCancel := context.WithTimeout(root, timeout)
	att.openCancel = openCancel
	rt.logger.Debug("dispatch: endpoint open starting",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.Int("rate", cfg.Format.SampleRate))
	go func() {
		defer openCancel()
		var oerr error
		func() {
			defer safego.Recover(rt.logger, "dispatch.endpoint_open", func(v any) {
				oerr = fmt.Errorf("panic: %v", v)
			})
			oerr = ep.OpenEndpoint(openCtx, cfg)
		}()
		att.resultCh <- oerr
	}()
	return true
}

func (rt *endpointRuntime) handleOpenFailure(err error, dur time.Duration) {
	rt.metrics.SinkOpenFail()
	rt.failures++
	wait := rt.backoff(rt.failures)
	rt.nextTry = rt.now().Add(wait)
	rt.lastErr = fmt.Errorf("dispatch: open sink %q: %w", rt.module, err)
	rt.logger.Warn("sink open failed",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.Int("failures", rt.failures),
		slog.Duration("retry_in", wait),
		slog.Float64("duration_ms", durationMillis(dur)),
		slog.String("err", err.Error()))
	rt.failAllWaiters(rt.lastErr)
}

func (rt *endpointRuntime) handlePrewarmOnlyOpenFailure(err error, dur time.Duration) {
	wrapped := fmt.Errorf("dispatch: open sink %q: %w", rt.module, err)
	if prewarmAborted(err) {
		rt.logger.Info("sink open stopped during shutdown",
			slog.String("endpoint", rt.module),
			slog.String("backend", rt.kind),
			slog.Float64("duration_ms", durationMillis(dur)),
			slog.String("err", err.Error()))
		rt.settlePrewarms(wrapped)
		return
	}
	rt.metrics.SinkOpenFail()
	rt.logger.Warn("sink open failed",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.Float64("duration_ms", durationMillis(dur)),
		slog.Bool("prewarm_only", true),
		slog.String("err", err.Error()))
	rt.settlePrewarms(wrapped)
}

func (rt *endpointRuntime) handleOpenTimeout() {
	att := rt.opening
	if att == nil {
		if rt.openTimer != nil {
			stopTimer(rt.openTimer)
			rt.openTimer = nil
		}
		return
	}
	if rt.state == epClosing || rt.state == epFinal {
		// Close fencing: never return from Close while an OpenEndpoint call is
		// still running. The open context is canceled on shutdown, and the
		// result handler finalizes the close once it returns.
		if rt.openTimer != nil {
			stopTimer(rt.openTimer)
			rt.openTimer = nil
		}
		return
	}
	rt.opening = nil
	if rt.openTimer != nil {
		stopTimer(rt.openTimer)
		rt.openTimer = nil
	}
	rt.metrics.ObserveSinkOpen(rt.openTimeout)
	timeoutErr := fmt.Errorf("open timed out after %s: %w", rt.openTimeout, context.DeadlineExceeded)
	if rt.state == epOpening {
		rt.state = epClosed
	}
	rt.lateOpens++
	rt.lateAt = rt.now()
	if att.prewarmOnly && !rt.hasLiveWaiters() {
		rt.handlePrewarmOnlyOpenFailure(timeoutErr, rt.openTimeout)
	} else {
		rt.handleOpenFailure(timeoutErr, rt.openTimeout)
	}
	rt.launchLateOpen(att)
}

func (rt *endpointRuntime) launchLateOpen(att *endpointOpenAttempt) {
	if att == nil || att.resultCh == nil {
		return
	}
	go func() {
		err := <-att.resultCh
		res := endpointLateOpen{attempt: att, err: err}
		select {
		case rt.lateCh <- res:
		case <-rt.done:
			ep, plugin := rt.lateOpenDiscardTarget(att, err)
			if ep != nil || plugin != nil {
				rt.closeDiscardInline(plugin, ep)
			}
		}
	}()
}

func (rt *endpointRuntime) handleLateOpen(res endpointLateOpen) {
	if rt.lateOpens > 0 {
		rt.lateOpens--
	}
	att := res.attempt
	if att == nil || att.plugin == nil {
		return
	}
	ep, plugin := rt.lateOpenDiscardTarget(att, res.err)
	if ep != nil || plugin != nil {
		rt.discardPluginEndpoint(plugin, ep)
	}
}

// lateOpenDiscardTarget selects the handle to close for a late open. A late
// success must never become active (ADR-0016 §2.4), even on a configured
// plugin instance; failures only close owned handles.
func (rt *endpointRuntime) lateOpenDiscardTarget(att *endpointOpenAttempt, openErr error) (apisink.Endpoint, apisink.Plugin) {
	if att == nil || att.plugin == nil {
		return nil, nil
	}
	if att.endpoint != nil {
		if openErr == nil || att.owned {
			return att.endpoint, att.plugin
		}
		return nil, nil
	}
	if att.owned {
		return nil, att.plugin
	}
	return nil, nil
}

func (rt *endpointRuntime) handleOpenResult(att *endpointOpenAttempt, err error) {
	if att == nil || rt.opening != att {
		return
	}
	if rt.openTimer != nil {
		stopTimer(rt.openTimer)
		rt.openTimer = nil
	}
	rt.opening = nil
	dur := time.Since(att.startedAt)
	if rt.state == epClosing || rt.state == epFinal {
		if err != nil {
			rt.metrics.ObserveSinkOpen(dur)
			rt.metrics.SinkOpenFail()
			if att.owned && att.endpoint != nil {
				rt.discardPluginEndpoint(att.plugin, att.endpoint)
			} else if att.owned {
				rt.discardPlugin(att.plugin)
			}
			rt.finalizeClose(nil)
			return
		}
		rt.metrics.ObserveSinkOpen(dur)
		rt.metrics.SinkOpenOK()
		sess := rt.newSession(att)
		rt.sess = sess
		rt.state = epClosing
		return
	}
	if err != nil {
		rt.metrics.ObserveSinkOpen(dur)
		if att.owned {
			if att.endpoint != nil {
				rt.discardPluginEndpoint(att.plugin, att.endpoint)
			} else {
				rt.discardPlugin(att.plugin)
			}
		}
		if rt.state == epOpening {
			rt.state = epClosed
		}
		if att.prewarmOnly && !rt.hasLiveWaiters() {
			rt.handlePrewarmOnlyOpenFailure(err, dur)
		} else {
			rt.handleOpenFailure(err, dur)
		}
		return
	}
	rt.metrics.ObserveSinkOpen(dur)
	rt.metrics.SinkOpenOK()
	rt.failures = 0
	rt.nextTry = time.Time{}
	rt.lastErr = nil
	rt.resetRate = 0
	sess := rt.newSession(att)
	rt.sess = sess
	rt.state = epReady
	info := att.plugin.Info()
	rt.logger.Info("sink opened",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.String("module", rt.module),
		slog.Int("requested_rate", att.cfg.Format.SampleRate),
		slog.Int("rate", info.Achieved.SampleRate),
		slog.Int("period_frames", info.Achieved.PeriodFrames),
		slog.Int("buffer_frames", info.Achieved.BufferFrames),
		slog.Int("channels", info.Achieved.Channels),
		slog.Bool("stream_configurable", sess.streamConfigurable),
		slog.Bool("backend_resample", info.Achieved.BackendResample),
		slog.Float64("duration_ms", durationMillis(dur)),
	)
	if info.Achieved.SampleRate != 0 && info.Achieved.SampleRate != att.cfg.Format.SampleRate {
		rt.logger.Warn("sink achieved rate differs from requested; backend or sink resampling",
			slog.String("endpoint", rt.module),
			slog.String("backend", rt.kind),
			slog.Int("requested_rate", att.cfg.Format.SampleRate),
			slog.Int("achieved_rate", info.Achieved.SampleRate),
			slog.Bool("backend_resample", info.Achieved.BackendResample),
		)
	}
	rt.settlePrewarms(nil)
}

func (rt *endpointRuntime) newSession(att *endpointOpenAttempt) *endpointSession {
	plugin := att.plugin
	info := plugin.Info()
	caps := info.Caps
	sc := plugin.SupportsStreamConfigurable()
	shared := caps.Concurrency == apisink.ConcurrencyShared && sc && !rt.demoted
	maxStreams := 1
	if shared {
		if caps.MaxStreams < 0 {
			shared = false
			if !rt.demoteWarned {
				rt.demoteWarned = true
				rt.logger.Warn("endpoint reported invalid negative MaxStreams; treating as exclusive",
					slog.String("endpoint", rt.module), slog.String("backend", rt.kind))
			}
		} else if caps.MaxStreams == 0 {
			maxStreams = 0
		} else {
			maxStreams = caps.MaxStreams
		}
	}
	if !sc && !rt.streamCfgWarned {
		rt.streamCfgWarned = true
		rt.logger.Warn("endpoint plugin reports StreamConfigurable=false; sharing disabled and format pinning retained",
			slog.String("endpoint", rt.module), slog.String("backend", rt.kind))
	}
	sess := &endpointSession{
		rt:                 rt,
		plugin:             plugin,
		endpoint:           att.endpoint,
		format:             att.cfg.Format,
		streamConfigurable: sc,
		shared:             shared,
		maxStreams:         maxStreams,
		active:             make(map[*endpointLease]struct{}),
		pending:            make(map[*epWaiter]struct{}),
		done:               make(chan struct{}),
	}
	if es, ok := plugin.(apisink.EventSource); ok {
		if ch := es.Events(); ch != nil {
			sess.events = ch
		}
	}
	return sess
}

func (rt *endpointRuntime) closeDiscardInline(plugin apisink.Plugin, ep apisink.Endpoint) {
	if plugin == nil && ep == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), rt.teardownBudget)
	defer cancel()
	var err error
	if ep != nil {
		err = ep.CloseEndpoint(ctx)
	} else if plugin != nil {
		err = plugin.Close()
	}
	if err != nil {
		rt.logger.Debug("discarded endpoint close",
			slog.String("endpoint", rt.module), slog.String("backend", rt.kind), slog.String("err", err.Error()))
	}
}

func (rt *endpointRuntime) discardPlugin(plugin apisink.Plugin) {
	if plugin == nil {
		return
	}
	go rt.closeDiscardInline(plugin, nil)
}

func (rt *endpointRuntime) discardPluginEndpoint(plugin apisink.Plugin, ep apisink.Endpoint) {
	if plugin == nil && ep == nil {
		return
	}
	go rt.closeDiscardInline(plugin, ep)
}

func (rt *endpointRuntime) liveActiveCount(sess *endpointSession) int {
	n := 0
	for l := range sess.active {
		if !l.isLeaked() {
			n++
		}
	}
	return n
}

func (rt *endpointRuntime) usedSlots(sess *endpointSession) int {
	return len(sess.active) + len(sess.pending)
}

func (rt *endpointRuntime) hasCapacity(sess *endpointSession) bool {
	if sess.shared && sess.maxStreams == 0 {
		return true
	}
	limit := sess.maxStreams
	if limit <= 0 {
		limit = 1
	}
	return rt.usedSlots(sess) < limit
}

func (rt *endpointRuntime) pickBestWaiter() *epWaiter {
	return rt.pickWaiter(nil)
}

// pickPreemptWaiter selects the best waiter eligible to preempt an active
// stream. Waiters requeued by ErrBusy demotion only wait for a slot to free;
// they must never block a later preempt-capable waiter from being considered.
func (rt *endpointRuntime) pickPreemptWaiter() *epWaiter {
	return rt.pickWaiter(func(w *epWaiter) bool { return !w.waitForSlot })
}

func (rt *endpointRuntime) pickWaiter(eligible func(*epWaiter) bool) *epWaiter {
	if len(rt.waiters) == 0 {
		return nil
	}
	now := rt.now()
	best := -1
	bestEff := 0
	for i, w := range rt.waiters {
		if w.cancelled.Load() || w.ctx.Err() != nil {
			continue
		}
		if eligible != nil && !eligible(w) {
			continue
		}
		eff := effectiveLane(w.req.Priority, w.admitTime, now, rt.d.agingStepOrZero())
		if best < 0 || eff < bestEff || (eff == bestEff && w.seq < rt.waiters[best].seq) {
			best = i
			bestEff = eff
		}
	}
	if best < 0 {
		return nil
	}
	return rt.waiters[best]
}

func (rt *endpointRuntime) removeWaiter(w *epWaiter) {
	for i, q := range rt.waiters {
		if q == w {
			rt.waiters = append(rt.waiters[:i], rt.waiters[i+1:]...)
			return
		}
	}
}

func (rt *endpointRuntime) admitReady() bool {
	if rt.state != epReady || rt.sess == nil {
		return false
	}
	sess := rt.sess
	if sess.recovering || sess.closing {
		return false
	}
	progress := false
	for len(rt.waiters) > 0 {
		rt.pruneWaiters()
		if len(rt.waiters) == 0 {
			break
		}
		w := rt.pickBestWaiter()
		if w == nil {
			break
		}
		if !rt.hasCapacity(sess) {
			rt.tryPreempt(sess)
			return progress
		}
		if !sess.shared && !sess.streamConfigurable &&
			!formatCompatible(sess.format, sess.streamConfigurable, w.req.Format) {
			rt.removeWaiter(w)
			w.cancelled.Store(true)
			sendEpAcquire(w.done, epAcquireReply{err: formatMismatchError(rt.module, sess.format, sess.streamConfigurable, w.req.Format)})
			progress = true
			continue
		}
		rt.removeWaiter(w)
		rt.startOpenStream(sess, w)
		progress = true
		if !(sess.shared && sess.maxStreams == 0) && !rt.hasCapacity(sess) {
			return progress
		}
	}
	return progress
}

func (rt *endpointRuntime) tryPreempt(sess *endpointSession) {
	// ADR-0016 §2.5: a waiter requeued after ErrBusy demotion waits for an
	// active stream to free a slot; it never preempts in-flight streams, and
	// its priority cannot block a later preempt-capable waiter.
	w := rt.pickPreemptWaiter()
	if w == nil {
		return
	}
	var victim *endpointLease
	for l := range sess.active {
		if l.isRevoked() {
			// One victim at a time: its slot is released only after the
			// worker finishes the residual Cancel/Close barrier.
			return
		}
		if l.isTerminalDone() || l.isReleased() || l.isLeaked() {
			continue
		}
		if !shouldPreempt(w.req.Priority, l.priority()) {
			continue
		}
		if victim == nil {
			victim = l
			continue
		}
		// Lowest host priority = highest numeric enum; ties earliest admitted.
		vp, lp := victim.priority(), l.priority()
		if lp > vp || (lp == vp && l.admittedAt().Before(victim.admittedAt())) {
			victim = l
		}
	}
	if victim != nil {
		victim.revoke(nil, true)
	}
}

func (rt *endpointRuntime) startOpenStream(sess *endpointSession, w *epWaiter) {
	rt.nextStream++
	id := rt.nextStream
	sc := apisink.StreamConfig{
		StreamID:     id,
		Format:       w.req.Format,
		Priority:     apitypes.Priority(w.req.Priority),
		ClientID:     apitypes.ClientID(uint64(w.req.ClientID)),
		MessageID:    apitypes.MessageID(uint64(w.req.MessageID)),
		PeriodFrames: rt.cfg.PeriodFrames,
		BufferFrames: rt.cfg.BufferFrames,
	}
	openCtx, openCancel := context.WithCancel(w.ctx)
	var stopRoot func() bool
	if rt.rootCtx != nil {
		stopRoot = context.AfterFunc(rt.rootCtx, openCancel)
	}
	w.opening = true
	w.sharedOpen = sess.shared
	w.openCancel = func() {
		openCancel()
		if stopRoot != nil {
			stopRoot()
		}
	}
	sess.pending[w] = struct{}{}
	ep := sess.endpoint
	go func() {
		var stream apisink.Stream
		var err error
		func() {
			defer safego.Recover(rt.logger, "dispatch.endpoint_open_stream", func(v any) {
				err = fmt.Errorf("dispatch: open stream panic: %v", v)
			})
			stream, err = ep.OpenStream(openCtx, sc)
		}()
		res := epStreamResult{waiter: w, session: sess, stream: stream, err: err, streamID: id}
		select {
		case rt.streamCh <- res:
		case <-rt.done:
			if stream != nil {
				rt.closeDiscardStream(stream, id)
			}
		}
	}()
}

func (rt *endpointRuntime) closeDiscardStream(stream apisink.Stream, id uint64) {
	if stream == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), rt.teardownBudget)
	defer cancel()
	if err := stream.Close(ctx); err != nil {
		rt.logger.Debug("discarded stream close failed",
			slog.String("endpoint", rt.module), slog.Uint64("stream", id), slog.String("err", err.Error()))
	}
}

// closeStreamAsync discards a stream whose waiter went away before it could
// own the lease. The close is tracked so close fencing never runs
// CloseEndpoint while a stream Close is still in flight.
func (rt *endpointRuntime) closeStreamAsync(stream apisink.Stream, id uint64) {
	if stream == nil {
		return
	}
	rt.discards.Add(1)
	go func() {
		rt.closeDiscardStream(stream, id)
		select {
		case rt.discardDoneCh <- struct{}{}:
		case <-rt.done:
		}
	}()
}

func (rt *endpointRuntime) handleStreamResult(res epStreamResult) {
	w := res.waiter
	sess := res.session
	if w == nil || sess == nil {
		return
	}
	delete(sess.pending, w)
	if sess.pending == nil {
		sess.pending = make(map[*epWaiter]struct{})
	}
	w.opening = false
	if w.openCancel != nil {
		w.openCancel()
		w.openCancel = nil
	}
	cancelled := w.cancelled.Load() || w.ctx.Err() != nil
	stale := rt.sess != sess || sess.recovering || sess.closing || rt.state == epRecovering || rt.state == epClosing || rt.state == epFinal
	if stale {
		if res.stream != nil {
			rt.closeStreamAsync(res.stream, res.streamID)
		}
		if !cancelled && rt.state != epClosing && rt.state != epFinal {
			// Keep the original admission position across recovery/reopen.
			rt.waiters = append(rt.waiters, w)
		} else if cancelled {
			// no reply; Acquire already returned via its context
		} else if rt.state == epClosing || rt.state == epFinal {
			sendEpAcquire(w.done, epAcquireReply{err: ErrShutdown})
		}
		return
	}
	if res.err != nil {
		if errors.Is(res.err, apisink.ErrEndpointLost) {
			if !cancelled {
				rt.waiters = append(rt.waiters, w)
			}
			rt.beginRecovery(sess, res.err, 0)
			return
		}
		if errors.Is(res.err, apisink.ErrBusy) && (sess.shared || w.sharedOpen) {
			// Concurrent opens may report ErrBusy after the first one already
			// demoted the session; all of them requeue via the exclusive queue.
			rt.demoteEndpoint(sess)
			if !cancelled {
				w.waitForSlot = true
				rt.waiters = append(rt.waiters, w)
			}
			return
		}
		if !cancelled {
			sendEpAcquire(w.done, epAcquireReply{err: res.err})
		}
		return
	}
	if res.stream == nil {
		if !cancelled {
			sendEpAcquire(w.done, epAcquireReply{err: errors.New("dispatch: endpoint returned nil stream")})
		}
		return
	}
	if cancelled {
		rt.closeStreamAsync(res.stream, res.streamID)
		return
	}
	ctx := w.ctx
	leaseCtx, leaseCancel := context.WithCancel(ctx)
	l := &endpointLease{
		rt:        rt,
		sess:      sess,
		stream:    res.stream,
		streamID:  res.streamID,
		req:       w.req,
		seq:       w.seq,
		admitTime: w.admitTime,
		ctx:       leaseCtx,
		cancel:    leaseCancel,
		preempted: make(chan struct{}),
		reqCancel: w.req.cancel,
	}
	w.lease = l
	sess.active[l] = struct{}{}
	sendEpAcquire(w.done, epAcquireReply{lease: l})
}

func (rt *endpointRuntime) demoteEndpoint(sess *endpointSession) {
	if !sess.shared {
		return
	}
	sess.shared = false
	sess.maxStreams = 1
	rt.demoted = true
	if !rt.demoteWarned {
		rt.demoteWarned = true
		rt.logger.Warn("endpoint reported busy for a concurrent stream; demoted to exclusive for this session",
			slog.String("endpoint", rt.module), slog.String("backend", rt.kind))
	}
}

func (rt *endpointRuntime) handleDeviceEvent(ev apisink.Event) {
	sess := rt.sess
	if sess == nil || sess.recovering || sess.closing || rt.state != epReady {
		return
	}
	switch ev.Kind {
	case apisink.EventDeviceLost, apisink.EventDeviceReset:
	case apisink.EventUnknown:
		if !sess.unknownEventLog {
			sess.unknownEventLog = true
			rt.logger.Debug("dispatch: ignoring unknown sink event kind",
				slog.String("endpoint", rt.module), slog.Int("kind", int(ev.Kind)))
		}
		return
	default:
		if !sess.unknownEventLog {
			sess.unknownEventLog = true
			rt.logger.Debug("dispatch: ignoring unknown sink event kind",
				slog.String("endpoint", rt.module), slog.Int("kind", int(ev.Kind)))
		}
		return
	}
	kind := "lost"
	if ev.Kind == apisink.EventDeviceReset {
		kind = "reset"
	}
	cause := fmt.Errorf("dispatch: sink device %s: %s", kind, ev.Reason)
	resetRate := 0
	if ev.Kind == apisink.EventDeviceReset && ev.SampleRate > 0 {
		cause = fmt.Errorf("dispatch: sink device reset: %s (rate=%d)", ev.Reason, ev.SampleRate)
		resetRate = ev.SampleRate
	}
	rt.metrics.SinkDeviceLoss(rt.module, kind)
	rt.logger.Warn("dispatch: sink device event; reopening on next use",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.String("kind", kind),
		slog.String("reason", ev.Reason),
		slog.Int("sample_rate", ev.SampleRate))
	rt.beginRecovery(sess, cause, resetRate)
}

func (rt *endpointRuntime) beginRecovery(sess *endpointSession, cause error, resetRate int) {
	if sess == nil || rt.sess != sess || sess.recovering || sess.closing || rt.state == epClosing || rt.state == epFinal {
		return
	}
	sess.recovering = true
	rt.state = epRecovering
	if resetRate > 0 {
		rt.resetRate = resetRate
	}
	rt.stopSessionEvents(sess)
	for l := range sess.active {
		l.revoke(cause, false)
	}
	for w := range sess.pending {
		if w.openCancel != nil {
			w.openCancel()
		}
	}
}

func (rt *endpointRuntime) stopSessionEvents(sess *endpointSession) {
	if sess == nil || sess.events == nil {
		return
	}
	ch := sess.events
	sess.events = nil
	go func() {
		for {
			select {
			case _, ok := <-ch:
				if !ok {
					return
				}
			case <-sess.done:
				return
			}
		}
	}()
}

func (rt *endpointRuntime) stepRecovery() bool {
	sess := rt.sess
	if sess == nil {
		rt.state = epClosed
		return false
	}
	if sess.closeStarted {
		return false
	}
	if len(sess.pending) > 0 || rt.liveActiveCount(sess) > 0 || rt.discards.Load() > 0 {
		return false
	}
	rt.startSessionClose(sess)
	return false
}

func (rt *endpointRuntime) startSessionClose(sess *endpointSession) {
	if sess == nil || sess.closeStarted {
		return
	}
	sess.closeStarted = true
	sess.closing = true
	rt.stopSessionEvents(sess)
	if rt.fenceTimer != nil {
		stopTimer(rt.fenceTimer)
		rt.fenceTimer = nil
	}
	if rt.closeTimer != nil {
		stopTimer(rt.closeTimer)
		rt.closeTimer = nil
	}
	rt.closeTimer = time.NewTimer(rt.closeWait)
	ep := sess.endpoint
	wait := rt.closeWait
	go func() {
		var err error
		func() {
			defer safego.Recover(rt.logger, "dispatch.endpoint_close", func(v any) {
				err = fmt.Errorf("dispatch: close endpoint panic: %v", v)
			})
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			defer cancel()
			err = ep.CloseEndpoint(ctx)
		}()
		res := epCloseResult{session: sess, err: err}
		select {
		case rt.closeResCh <- res:
		case <-rt.done:
		}
	}()
}

func (rt *endpointRuntime) handleCloseResult(res epCloseResult) {
	sess := res.session
	if sess == nil {
		return
	}
	if rt.sess != sess {
		// A timed-out close completed late; the session was already detached.
		if res.err != nil {
			rt.logger.Warn("dispatch: late endpoint close failed",
				slog.String("endpoint", rt.module),
				slog.String("backend", rt.kind),
				slog.String("err", res.err.Error()))
		}
		sess.finish()
		return
	}
	if rt.closeTimer != nil {
		stopTimer(rt.closeTimer)
		rt.closeTimer = nil
	}
	sess.closeErr = res.err
	rt.sess = nil
	sess.finish()
	if res.err != nil {
		rt.logger.Error("dispatch: sink close",
			slog.String("endpoint", rt.module),
			slog.String("backend", rt.kind),
			slog.String("err", res.err.Error()))
	}
	if rt.state == epClosing || rt.state == epFinal {
		rt.finalizeClose(res.err)
		return
	}
	rt.state = epClosed
}

func (rt *endpointRuntime) handleCloseTimeout() {
	rt.closeTimer = nil
	sess := rt.sess
	if sess == nil || !sess.closeStarted {
		return
	}
	rt.logger.Warn("dispatch: endpoint close did not return before bound; proceeding",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.Duration("bound", rt.closeWait))
	rt.sess = nil
	sess.finish()
	if rt.state == epClosing || rt.state == epFinal {
		rt.finalizeClose(fmt.Errorf("dispatch: close endpoint %q timed out after %s: %w",
			rt.module, rt.closeWait, context.DeadlineExceeded))
		return
	}
	rt.state = epClosed
}

func (rt *endpointRuntime) handleRelease(l *endpointLease) {
	if l == nil || !l.markControllerReleased() {
		return
	}
	sess := l.sess
	if sess != nil && rt.sess == sess {
		if l.retainSlotOnRelease(sess) {
			// Leaked shared slot or a stuck op still running: keep it active.
		} else {
			delete(sess.active, l)
		}
	}
}

func (rt *endpointRuntime) releaseLeaseNow(l *endpointLease) {
	if l == nil || !l.markControllerReleased() {
		return
	}
	sess := l.sess
	if sess != nil && rt.sess == sess {
		if !l.retainSlotOnRelease(sess) {
			delete(sess.active, l)
		}
	}
}

func (rt *endpointRuntime) handleStuckDone(done epStuckDone) {
	l := done.lease
	if l == nil {
		return
	}
	l.completeStuckCleanup(done.cleanupErr)
	if done.cleanupErr != nil {
		rt.logger.Error("dispatch: stream teardown failed after stuck operation",
			slog.String("endpoint", rt.module),
			slog.String("backend", rt.kind),
			slog.Uint64("stream", l.streamID),
			slog.String("err", done.cleanupErr.Error()))
		rt.handleTeardownFailure(l, done.cleanupErr)
		return
	}
	sess := l.sess
	if sess != nil && rt.sess == sess {
		if l.isControllerReleased() {
			delete(sess.active, l)
			if rt.state == epReady || rt.state == epRecovering || rt.state == epClosing {
				// drive() runs after the select and admits/retries.
			}
		}
	}
}

func (rt *endpointRuntime) handleTeardownFailed(l *endpointLease, cause error) {
	if l == nil {
		return
	}
	l.markLeaked()
	rt.logger.Error("dispatch: stream cancel failed during teardown",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.Uint64("stream", l.streamID),
		slog.String("err", cause.Error()))
	rt.handleTeardownFailure(l, cause)
}

func (rt *endpointRuntime) handleTeardownFailure(l *endpointLease, cause error) {
	sess := l.sess
	if sess == nil || rt.sess != sess {
		return
	}
	if !sess.shared {
		rt.beginRecovery(sess, fmt.Errorf("dispatch: stream teardown failed: %w", cause), 0)
		return
	}
	// Shared endpoint: the stream is marked leaked and its slot retained; peers
	// and the endpoint stay healthy.
}

func (rt *endpointRuntime) handleCloseRequest(req epRequest) {
	if req.closeReply == nil {
		req.closeReply = make(chan error, 1)
	}
	switch rt.state {
	case epFinal:
		// Idempotent post-final Close returns nil (legacy arbiter behaviour).
		select {
		case req.closeReply <- nil:
		default:
		}
		return
	case epClosing:
		rt.closeWaiters = append(rt.closeWaiters, req.closeReply)
		return
	}
	rt.closeWaiters = append(rt.closeWaiters, req.closeReply)
	rt.state = epClosing
	if rt.openTimer != nil {
		stopTimer(rt.openTimer)
		rt.openTimer = nil
	}
	if rt.opening != nil && rt.opening.openCancel != nil {
		rt.opening.openCancel()
	}
	for _, w := range rt.waiters {
		w.cancelled.Store(true)
		if w.opening && w.openCancel != nil {
			w.openCancel()
		}
		sendEpAcquire(w.done, epAcquireReply{err: ErrShutdown})
	}
	rt.waiters = nil
	for _, pw := range rt.prewarms {
		pw.cancelled.Store(true)
		rt.settlePrewarm(pw, ErrShutdown)
	}
	rt.prewarms = nil
	if rt.sess != nil {
		sess := rt.sess
		rt.stopSessionEvents(sess)
		for l := range sess.active {
			l.revoke(nil, false)
		}
		for w := range sess.pending {
			if w.openCancel != nil {
				w.openCancel()
			}
		}
	}
	rt.armCloseFence()
}

// closeFenceWork reports whether Close is currently fencing operations that
// have their own no-progress risk: an in-flight OpenEndpoint/OpenStream or a
// discarded-stream Close. Active stream teardown is driven by the owning
// worker within the teardown budget and must not trip this short fence.
func (rt *endpointRuntime) closeFenceWork() bool {
	if rt.opening != nil {
		return true
	}
	if rt.sess != nil && len(rt.sess.pending) > 0 {
		return true
	}
	return rt.discards.Load() > 0
}

// armCloseFence bounds the close fence so a hung OpenEndpoint/OpenStream cannot
// keep Close blocked until the caller's context expires (ADR-0016 §2.1/§2.5).
func (rt *endpointRuntime) armCloseFence() {
	if !rt.closeFenceWork() {
		return
	}
	if rt.fenceTimer != nil {
		stopTimer(rt.fenceTimer)
	}
	rt.fenceTimer = time.NewTimer(rt.closeWait)
}

func (rt *endpointRuntime) handleCloseFenceTimeout() {
	rt.fenceTimer = nil
	if rt.state != epClosing {
		return
	}
	if rt.sess != nil && rt.sess.closeStarted {
		return
	}
	if rt.sess != nil && rt.liveActiveCount(rt.sess) > 0 {
		// Active streams are still draining/cancelling within their bounded
		// teardown budget. Re-arm only if fenced open/discard work remains.
		rt.armCloseFence()
		return
	}
	reason := "in-flight stream teardown"
	if att := rt.opening; att != nil {
		rt.opening = nil
		if att.openCancel != nil {
			att.openCancel()
		}
		rt.lateOpens++
		rt.lateAt = rt.now()
		rt.launchLateOpen(att)
		reason = "in-flight OpenEndpoint"
	} else if rt.sess == nil && rt.discards.Load() > 0 {
		reason = "discarded stream close"
	}
	err := fmt.Errorf("dispatch: close endpoint %q timed out after %s waiting for %s: %w",
		rt.module, rt.closeWait, reason, context.DeadlineExceeded)
	rt.logger.Warn("dispatch: endpoint close fence timed out; abandoning in-flight open/stream teardown",
		slog.String("endpoint", rt.module),
		slog.String("backend", rt.kind),
		slog.Duration("bound", rt.closeWait),
		slog.String("pending", reason),
		slog.String("err", err.Error()))
	rt.finalizeClose(err)
}

func (rt *endpointRuntime) stepClosing() bool {
	if rt.opening != nil {
		return false
	}
	sess := rt.sess
	if sess != nil {
		if sess.closeStarted {
			return false
		}
		if len(sess.pending) == 0 && rt.liveActiveCount(sess) == 0 && rt.discards.Load() == 0 {
			rt.startSessionClose(sess)
		}
		return false
	}
	if rt.discards.Load() > 0 {
		return false
	}
	rt.finalizeClose(nil)
	return false
}

func (rt *endpointRuntime) finalizeClose(err error) {
	if rt.state == epFinal {
		return
	}
	if rt.openTimer != nil {
		stopTimer(rt.openTimer)
		rt.openTimer = nil
	}
	if rt.closeTimer != nil {
		stopTimer(rt.closeTimer)
		rt.closeTimer = nil
	}
	if rt.fenceTimer != nil {
		stopTimer(rt.fenceTimer)
		rt.fenceTimer = nil
	}
	rt.closeErrors = nil
	if err != nil {
		rt.closeErrors = append(rt.closeErrors, err)
	}
	waiters := rt.closeWaiters
	rt.closeWaiters = nil
	rt.state = epFinal
	if rt.sess != nil {
		rt.sess.finish()
		rt.sess = nil
	}
	var cerr error
	if len(rt.closeErrors) > 0 {
		cerr = errors.Join(rt.closeErrors...)
	}
	for _, ch := range waiters {
		select {
		case ch <- cerr:
		default:
		}
	}
	if len(waiters) > 0 {
		close(rt.stopCh)
	}
}

type abandonableLease interface {
	abandonAsync()
}

func abandonLeaseAsync(l Lease) {
	if l == nil {
		return
	}
	if a, ok := l.(abandonableLease); ok {
		a.abandonAsync()
		return
	}
	l.Release()
}

// endpointLease is one admitted stream. All sink stream operations are called
// by the owning triple worker; controller-driven revocation only touches the
// Preempted channel, lease context and host-side flags.
type endpointLease struct {
	rt          *endpointRuntime
	sess        *endpointSession
	stream      apisink.Stream
	streamID    uint64
	req         LeaseRequest
	seq         uint64
	admitTime   time.Time
	ctx         context.Context
	cancel      context.CancelFunc
	reqCancel   context.CancelFunc
	preempted   chan struct{}
	preOnce     sync.Once
	releaseOnce sync.Once
	abandonOnce sync.Once
	closeMu     sync.Mutex

	wrote atomic.Bool

	mu                 sync.Mutex
	revoked            bool
	terminalDone       bool
	cancelStarted      bool
	cancelled          bool
	released           bool
	controllerReleased bool
	paused             bool
	pauseApplied       bool
	writeAttempted     bool
	closed             bool
	stuck              bool
	stuckCleanupOwned  bool
	leaked             bool
	failCause          error
}

func (l *endpointLease) priority() itypes.Priority { return l.req.Priority }

func (l *endpointLease) admittedAt() time.Time { return l.admitTime }

func (l *endpointLease) isRevoked() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.revoked
}

func (l *endpointLease) isTerminalDone() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.terminalDone
}

func (l *endpointLease) isReleased() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.released
}

func (l *endpointLease) isLeaked() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.leaked
}

func (l *endpointLease) isControllerReleased() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.controllerReleased
}

func (l *endpointLease) markControllerReleased() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.controllerReleased {
		return false
	}
	l.controllerReleased = true
	l.released = true
	return true
}

func (l *endpointLease) retainSlotOnRelease(sess *endpointSession) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.leaked {
		return true
	}
	if l.stuck && !l.closed {
		return true
	}
	if l.stuckCleanupOwned {
		return true
	}
	return false
}

func (l *endpointLease) markLeaked() {
	l.mu.Lock()
	l.leaked = true
	l.mu.Unlock()
}

func (l *endpointLease) completeStuckCleanup(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stuck = false
	l.stuckCleanupOwned = false
	l.closed = true
	l.leaked = err != nil
}

func (l *endpointLease) closePreempted() {
	l.preOnce.Do(func() { close(l.preempted) })
}

func (l *endpointLease) revoke(cause error, preempt bool) {
	l.mu.Lock()
	if l.released || l.terminalDone || l.revoked {
		l.mu.Unlock()
		return
	}
	l.revoked = true
	l.paused = false
	l.pauseApplied = false
	if cause != nil {
		l.failCause = cause
	}
	l.mu.Unlock()
	l.closePreempted()
	if l.cancel != nil {
		l.cancel()
	}
	if l.reqCancel != nil {
		l.reqCancel()
	}
	if preempt {
		l.rt.metrics.PreemptionActive()
	}
}

// WorkerTerminalCancel tells the triple worker that preemption leaves the
// terminal Stream.Cancel/Close to the worker (unlike the legacy arbiter, which
// owns the residual Cancel barrier itself).
func (l *endpointLease) WorkerTerminalCancel() bool { return true }

func (l *endpointLease) Preempted() <-chan struct{} { return l.preempted }

func (l *endpointLease) Wrote() bool { return l.wrote.Load() }

func (l *endpointLease) Release() {
	l.releaseOnce.Do(func() {
		// Normal worker teardown has already terminal-closed the stream. A
		// caller that releases without Drain/Cancel still gets the stream
		// closed before the slot is released, preserving close fencing.
		l.closeIfNeeded()
		l.rt.ensureStarted()
		if !l.rt.sendRequest(epRequest{kind: epReqRelease, lease: l}) {
			l.rt.releaseLeaseNow(l)
		}
	})
}

func (l *endpointLease) abandonAsync() {
	l.abandonOnce.Do(func() {
		go func() {
			_ = l.Cancel(context.Background())
			l.Release()
		}()
	})
}

func (l *endpointLease) closeIfNeeded() {
	l.mu.Lock()
	skip := l.closed || l.leaked || l.stuckCleanupOwned
	l.mu.Unlock()
	if skip {
		return
	}
	if err := l.closeStream(); err != nil {
		l.rt.logger.Error("dispatch: stream close failed on release",
			slog.String("endpoint", l.rt.module),
			slog.String("backend", l.rt.kind),
			slog.Uint64("stream", l.streamID),
			slog.String("err", err.Error()))
		l.markLeaked()
		l.notifyTeardownFailed(err)
	}
}

func (l *endpointLease) activeCheck() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.terminalDone || l.cancelled {
		return errLeaseInvalid
	}
	if l.revoked && !l.stuckCleanupOwned {
		if l.failCause != nil {
			return l.failCause
		}
		return errLeaseInvalid
	}
	if l.stuck || l.stuckCleanupOwned {
		return ErrSinkStuck
	}
	return nil
}

func (l *endpointLease) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	if ctx == nil {
		ctx = l.ctx
	}
	if err := l.activeCheck(); err != nil {
		return err
	}
	l.mu.Lock()
	if l.paused {
		l.mu.Unlock()
		return errLeasePaused
	}
	if l.stuck || l.stuckCleanupOwned {
		l.mu.Unlock()
		return ErrSinkStuck
	}
	l.writeAttempted = true
	l.mu.Unlock()
	err := l.runOp(ctx, true, func(opCtx context.Context) error {
		return l.stream.Write(opCtx, chunk)
	})
	if err == nil {
		l.wrote.Store(true)
	}
	return err
}

func (l *endpointLease) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	if err := l.activeCheck(); err != nil {
		return err
	}
	l.mu.Lock()
	if l.paused {
		l.mu.Unlock()
		return errLeasePaused
	}
	l.mu.Unlock()
	err := l.runOp(ctx, true, func(opCtx context.Context) error {
		return l.stream.Drain(opCtx)
	})
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.terminalDone = true
	l.mu.Unlock()
	if cerr := l.closeStream(); cerr != nil {
		l.rt.logger.Error("dispatch: stream close failed after drain",
			slog.String("endpoint", l.rt.module),
			slog.String("backend", l.rt.kind),
			slog.Uint64("stream", l.streamID),
			slog.String("err", cerr.Error()))
		l.markLeaked()
		l.notifyTeardownFailed(cerr)
	}
	return nil
}

func (l *endpointLease) closeStream() error {
	l.closeMu.Lock()
	defer l.closeMu.Unlock()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), l.rt.teardownBudget)
	defer cancel()
	err := l.stream.Close(ctx)
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	return err
}

func (l *endpointLease) Cancel(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), residualCancelTimeout)
		defer cancel()
	}
	l.mu.Lock()
	if l.terminalDone || l.closed {
		l.mu.Unlock()
		return nil
	}
	if l.cancelStarted {
		l.mu.Unlock()
		return nil
	}
	if l.stuck || l.stuckCleanupOwned {
		l.cancelStarted = true
		l.terminalDone = true
		l.mu.Unlock()
		return nil
	}
	l.cancelStarted = true
	l.cancelled = true
	residual := l.revoked && l.writeAttempted
	l.paused = false
	l.pauseApplied = false
	l.mu.Unlock()

	err := l.runTerminalCancel(ctx)
	if residual {
		l.rt.metrics.SinkResidualCancel()
	}
	l.mu.Lock()
	l.terminalDone = true
	l.mu.Unlock()
	if err != nil {
		l.markLeaked()
		l.rt.logger.Error("dispatch: stream cancel failed",
			slog.String("endpoint", l.rt.module),
			slog.String("backend", l.rt.kind),
			slog.Uint64("stream", l.streamID),
			slog.String("err", err.Error()))
		l.notifyTeardownFailed(err)
		return err
	}
	if cerr := l.closeStream(); cerr != nil {
		l.rt.logger.Error("dispatch: stream close failed during teardown",
			slog.String("endpoint", l.rt.module),
			slog.String("backend", l.rt.kind),
			slog.Uint64("stream", l.streamID),
			slog.String("err", cerr.Error()))
		l.markLeaked()
		l.notifyTeardownFailed(cerr)
	}
	return nil
}

func (l *endpointLease) notifyTeardownFailed(cause error) {
	if cause == nil {
		return
	}
	l.rt.ensureStarted()
	l.rt.ensureSendSync(epRequest{kind: epReqTeardownFailed, lease: l, cause: cause})
}

func (rt *endpointRuntime) ensureSendSync(req epRequest) bool {
	ack := make(chan struct{})
	req.ack = ack
	if !rt.sendRequest(req) {
		return false
	}
	select {
	case <-ack:
		return true
	case <-rt.done:
		return false
	}
}

func (l *endpointLease) runTerminalCancel(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, l.rt.teardownBudget)
	defer cancel()
	resCh := make(chan error, 1)
	go func() {
		var err error
		func() {
			defer safego.Recover(l.rt.logger, "dispatch.endpoint_stream_cancel", func(v any) {
				err = fmt.Errorf("dispatch: stream cancel panic: %v", v)
			})
			err = l.stream.Cancel(cctx)
		}()
		resCh <- err
	}()
	select {
	case err := <-resCh:
		return err
	case <-cctx.Done():
		// The timed-out Cancel still owns the single background Close. Track it
		// through the leaked quarantine path so recovery/Close are not blocked
		// forever by a backend that never returns (ADR-0016 §2.5).
		go l.finishCancelCleanup(resCh)
		return cctx.Err()
	}
}

// finishCancelCleanup waits for a timed-out backend Cancel to return, then
// performs the required terminal Close and reports completion so a leaked slot
// is reclaimed only when cleanup actually succeeds.
func (l *endpointLease) finishCancelCleanup(resCh chan error) {
	cancelErr := <-resCh
	if cancelErr != nil {
		l.reportIfLost(cancelErr)
	}
	rt := l.rt
	ctx, cancel := context.WithTimeout(context.Background(), rt.teardownBudget)
	defer cancel()
	var closeErr error
	func() {
		defer safego.Recover(rt.logger, "dispatch.endpoint_cancel_cleanup", func(v any) {
			closeErr = fmt.Errorf("dispatch: stream cancel cleanup panic: %v", v)
		})
		closeErr = l.stream.Close(ctx)
	}()
	cleanupErr := closeErr
	if cleanupErr == nil && cancelErr != nil {
		cleanupErr = fmt.Errorf("dispatch: late stream cancel failed: %w", cancelErr)
	}
	select {
	case rt.opDoneCh <- epStuckDone{lease: l, cleanupErr: cleanupErr}:
	case <-rt.done:
	}
}

func (l *endpointLease) Pause(ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	if err := l.activeCheck(); err != nil {
		return err
	}
	l.mu.Lock()
	if l.paused {
		l.mu.Unlock()
		return nil
	}
	ps, ok := l.stream.(apisink.PausableStream)
	if !ok {
		l.paused = true
		l.pauseApplied = false
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()
	opCtx, cancel := mergeContexts(ctx, l.ctx)
	defer cancel()
	err := l.runPauseResume(opCtx, cancel, ps.Pause)
	if err == nil {
		l.mu.Lock()
		l.paused = true
		l.pauseApplied = true
		l.mu.Unlock()
	}
	return err
}

func (l *endpointLease) Resume(ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	if err := l.activeCheck(); err != nil {
		return err
	}
	l.mu.Lock()
	if !l.paused {
		l.mu.Unlock()
		return nil
	}
	applied := l.pauseApplied
	if !applied {
		l.paused = false
		l.mu.Unlock()
		return nil
	}
	ps, ok := l.stream.(apisink.PausableStream)
	if !ok {
		l.paused = false
		l.pauseApplied = false
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()
	opCtx, cancel := mergeContexts(ctx, l.ctx)
	defer cancel()
	err := l.runPauseResume(opCtx, cancel, ps.Resume)
	if err == nil {
		l.mu.Lock()
		l.paused = false
		l.pauseApplied = false
		l.mu.Unlock()
	}
	return err
}

func (l *endpointLease) runPauseResume(ctx context.Context, cancel context.CancelFunc, call func(context.Context) error) error {
	resCh := make(chan error, 1)
	go func() {
		var err error
		func() {
			defer safego.Recover(l.rt.logger, "dispatch.endpoint_pause", func(v any) {
				err = fmt.Errorf("dispatch: stream pause/resume panic: %v", v)
			})
			err = call(ctx)
		}()
		resCh <- err
	}()
	select {
	case err := <-resCh:
		return err
	case <-ctx.Done():
		cancel()
		return l.awaitPauseResume(ctx.Err(), resCh)
	case <-l.rt.done:
		cancel()
		return l.awaitPauseResume(ErrShutdown, resCh)
	}
}

// awaitPauseResume joins an in-flight Pause/Resume before returning. If the
// backend ignores cancellation past the stuck budget, the lease is quarantined
// as leaked and cleanup is serialized after the backend call returns, so a
// later Cancel/Close can never overlap it (pkg/api/sink/endpoint.go:74-79).
func (l *endpointLease) awaitPauseResume(cause error, resCh chan error) error {
	timer := time.NewTimer(l.rt.teardownBudget)
	defer stopTimer(timer)
	select {
	case err := <-resCh:
		if err != nil {
			return err
		}
		return cause
	case <-timer.C:
		l.markStuckForCleanup()
		l.rt.metrics.SinkStuck()
		l.notifyStuck()
		go l.finishStuckOp(resCh)
		return ErrSinkStuck
	}
}

func mergeContexts(caller, lease context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(caller)
	stop := context.AfterFunc(lease, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (l *endpointLease) runOp(ctx context.Context, withLeaseCtx bool, call func(context.Context) error) error {
	opCtx := ctx
	var cancel context.CancelFunc
	var stopLease func() bool
	if withLeaseCtx {
		opCtx, cancel = context.WithCancel(ctx)
		stopLease = context.AfterFunc(l.ctx, cancel)
	} else {
		opCtx, cancel = context.WithCancel(ctx)
	}
	stopAll := func() {
		if stopLease != nil {
			stopLease()
		}
		cancel()
	}
	resCh := make(chan error, 1)
	go func() {
		var err error
		func() {
			defer safego.Recover(l.rt.logger, "dispatch.endpoint_stream_op", func(v any) {
				err = fmt.Errorf("dispatch: stream op panic: %v", v)
			})
			err = call(opCtx)
		}()
		resCh <- err
	}()
	select {
	case err := <-resCh:
		stopAll()
		l.reportIfLost(err)
		return err
	case <-opCtx.Done():
		stopAll()
		timer := time.NewTimer(l.rt.teardownBudget)
		select {
		case err := <-resCh:
			stopTimer(timer)
			l.reportIfLost(err)
			if err != nil {
				return err
			}
			if cerr := opCtx.Err(); cerr != nil {
				return cerr
			}
			return context.Canceled
		case <-timer.C:
			l.markStuckForCleanup()
			l.rt.metrics.SinkStuck()
			l.notifyStuck()
			go l.finishStuckOp(resCh)
			return ErrSinkStuck
		}
	case <-l.rt.done:
		stopAll()
		return ErrShutdown
	}
}

func (l *endpointLease) markStuckForCleanup() {
	l.mu.Lock()
	l.stuck = true
	l.stuckCleanupOwned = true
	l.terminalDone = true
	// ADR-0016 §2.5: quarantine the stuck stream as leaked immediately so
	// recovery and close fencing do not wait for a never-returning op.
	l.leaked = true
	l.mu.Unlock()
}

func (l *endpointLease) notifyStuck() {
	ack := make(chan struct{})
	req := epRequest{kind: epReqStuck, lease: l, ack: ack}
	if !l.rt.sendRequest(req) {
		return
	}
	select {
	case <-ack:
	case <-l.rt.done:
	}
}

func (l *endpointLease) finishStuckOp(resCh chan error) {
	opErr := <-resCh
	l.reportIfLost(opErr)
	rt := l.rt
	ctx, cancel := context.WithTimeout(context.Background(), rt.teardownBudget)
	defer cancel()
	var cleanupErr error
	func() {
		defer safego.Recover(rt.logger, "dispatch.endpoint_stuck_cleanup", func(v any) {
			cleanupErr = fmt.Errorf("dispatch: stream stuck cleanup panic: %v", v)
		})
		_ = l.stream.Cancel(ctx)
		cleanupErr = l.stream.Close(ctx)
	}()
	select {
	case rt.opDoneCh <- epStuckDone{lease: l, cleanupErr: cleanupErr}:
	case <-rt.done:
	}
}

func (l *endpointLease) reportIfLost(err error) {
	if err == nil || !errors.Is(err, apisink.ErrEndpointLost) {
		return
	}
	rt := l.rt
	ack := make(chan struct{})
	req := epRequest{kind: epReqLost, sess: l.sess, lease: l, cause: err, ack: ack}
	if !rt.sendRequest(req) {
		return
	}
	select {
	case <-ack:
	case <-rt.done:
	}
}
