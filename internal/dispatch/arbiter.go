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

// ErrSinkStuck is returned by Acquire when a previous device operation ignored
// cancellation beyond the teardown budget. The module refuses new leases until
// the stuck operation returns; the condition is retriable. The worker reports
// it through EventSink.OnError: text-framed sessions receive the 7xx-safe
// terminal 703 CANCELED event, while binary-framed sessions receive the
// id-carrying 502 ERR INTERNAL reply (see internal/server session.OnError).
var ErrSinkStuck = errors.New("dispatch: output sink operation stuck")

// errFormatMismatchInternal flags a cache hit where the requested PCMFormat is
// incompatible with the format the sink was first opened with. Channel count
// and sample encoding must always match. The sample RATE must match too UNLESS
// the opened sink is StreamConfigurable (Variant C: such a sink resamples per
// stream, so a differing input rate is accepted). Wrapped into ErrFormatMismatch
// at the worker.
var errFormatMismatchInternal = errors.New("dispatch: sink cache format pinned")

var errLeaseInvalid = errors.New("dispatch: sink lease is no longer active")

// errLeasePaused is returned by Write/Drain when called on a lease that is
// currently paused at the sink. The worker contract never does this (it
// resumes before writing/draining); direct callers get an explicit error.
var errLeasePaused = errors.New("dispatch: sink lease is paused")

// LeaseRequest describes one utterance's request for the shared output device.
type LeaseRequest struct {
	Module    string
	ClientID  itypes.ClientID
	MessageID itypes.MessageID
	Priority  itypes.Priority
	Format    apitypes.PCMFormat

	// cancel is an optional request-owned cancel func. When set, the arbiter
	// uses the caller's context directly as the lease context and calls cancel
	// to revoke the lease (preemption/abandon) instead of allocating a child
	// context per lease. Internal to package dispatch (the triple worker sets
	// it to the stream cancel); direct Acquire callers leave it nil and keep
	// the historical derived-context behaviour.
	cancel context.CancelFunc
}

// Lease is held by one triple worker for one utterance. Exactly one terminal
// call (Drain or Cancel) is made for a lease that performed a Write; Release is
// idempotent and returns the device to the arbiter.
//
// Pause/Resume are valid only on the active lease after at least one Write has
// been issued and before Drain/Cancel, and are called synchronously with the
// worker's streaming loop (no Write/Drain between them). Pause returns nil
// once the sink has paused or the host fallback holds the lease; a context
// cancellation returns the context error and does not mark the device broken;
// any other error is a device error (the handle is marked broken). Pause is
// idempotent and Resume when not paused returns nil. Terminal operations are
// never blocked by a paused lease; Cancel is accepted while paused and clears
// the pause state.
type Lease interface {
	Write(ctx context.Context, chunk apisink.AudioChunk) error
	Drain(ctx context.Context) error
	Cancel(ctx context.Context) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	Release()
	Preempted() <-chan struct{}
	Wrote() bool
}

// OutputArbiter is the per-output-module owner of the single sink handle.
// Acquire returns a lease, Prewarm opens the device ahead of first use, and
// Close stops the arbiter after no call is live.
type OutputArbiter interface {
	Acquire(ctx context.Context, req LeaseRequest) (Lease, error)
	Prewarm(ctx context.Context, module string, format apitypes.PCMFormat) error
	Close(ctx context.Context) error
}

const (
	defaultSinkOpenTimeout = 1500 * time.Millisecond // see Config.SinkOpenTimeout
	sinkBackoffBase        = 100 * time.Millisecond
	sinkBackoffMax         = 2 * time.Second
	maxLateOpens           = 2 // cap on abandoned Opens in flight per module
	lateOpenGrace          = 30 * time.Second
	sinkCloseWait          = 500 * time.Millisecond // max wait for a dropped handle to close before reopening
	residualCancelTimeout  = 2 * time.Second
	defaultTeardownBudget  = 2 * time.Second
	defaultAgingStep       = 5 * time.Second
	underrunPollInterval   = time.Second // optional Diagnostics poll cadence
)

// defaultSinkBackoff doubles from 100 ms up to 2 s.
func defaultSinkBackoff(failures int) time.Duration {
	d := sinkBackoffBase
	for i := 1; i < failures && d < sinkBackoffMax; i++ {
		d *= 2
	}
	return min(d, sinkBackoffMax)
}

type arbReqKind int

const (
	arbReqAcquire arbReqKind = iota
	arbReqAbandonAcquire
	arbReqPrewarm
	arbReqAbandonPrewarm
	arbReqWrite
	arbReqDrain
	arbReqCancel
	arbReqPause
	arbReqResume
	arbReqRelease
	arbReqClose
	arbReqWaiters        // internal inspection: reply carries the current lease-waiter count
	arbReqPrewarmWaiters // internal inspection: reply carries the queued prewarm count
)

type arbReply struct {
	lease *sinkLease
	err   error
	count int
}

type arbRequest struct {
	kind    arbReqKind
	ctx     context.Context
	req     LeaseRequest
	format  apitypes.PCMFormat
	lease   *sinkLease
	chunk   apisink.AudioChunk
	reply   chan arbReply
	waiter  *leaseWaiter
	prewarm *prewarmWaiter
	closeCh chan arbReply
}

type leaseWaiter struct {
	req        LeaseRequest
	seq        uint64
	admittedAt time.Time
	ctx        context.Context
	done       chan arbReply
	abandonAck chan struct{}
	cancelled  atomic.Bool
	granted    bool
	lease      *sinkLease // control-owned; set when granted
}

type prewarmWaiter struct {
	format     apitypes.PCMFormat
	seq        uint64
	admittedAt time.Time
	ctx        context.Context
	done       chan error
	abandonAck chan struct{}
	cancelled  atomic.Bool
}

type sinkLease struct {
	arb       *outputArbiter
	req       LeaseRequest
	ctx       context.Context
	cancel    context.CancelFunc
	preempted chan struct{}
	preOnce   sync.Once

	wrote          atomic.Bool
	writeAttempted bool
	terminalDone   bool
	cancelled      bool
	cancelStarted  bool
	cancelQueued   bool
	revoked        bool
	released       bool
	paused         bool
	pauseApplied   bool
	releaseOnce    sync.Once
}

func (l *sinkLease) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	if ctx == nil {
		ctx = l.ctx
	}
	return l.arb.leaseOp(l, arbReqWrite, chunk, ctx)
}

func (l *sinkLease) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	return l.arb.leaseOp(l, arbReqDrain, apisink.AudioChunk{}, ctx)
}

func (l *sinkLease) Cancel(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), residualCancelTimeout)
		defer cancel()
	}
	return l.arb.leaseOp(l, arbReqCancel, apisink.AudioChunk{}, ctx)
}

func (l *sinkLease) Pause(ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	return l.arb.leaseOp(l, arbReqPause, apisink.AudioChunk{}, ctx)
}

func (l *sinkLease) Resume(ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	return l.arb.leaseOp(l, arbReqResume, apisink.AudioChunk{}, ctx)
}

func (l *sinkLease) Release() {
	l.releaseOnce.Do(func() {
		a := l.arb
		req := arbRequest{kind: arbReqRelease, lease: l}
		select {
		case a.reqCh <- req:
		case <-a.done:
		}
	})
}

func (l *sinkLease) Preempted() <-chan struct{} { return l.preempted }

func (l *sinkLease) Wrote() bool { return l.wrote.Load() }

func (l *sinkLease) closePreempted() {
	l.preOnce.Do(func() { close(l.preempted) })
}

type execKind int

const (
	execWrite execKind = iota
	execDrain
	execCancel
	execPause
	execResume
	execClose
)

type execCmd struct {
	kind   execKind
	handle apisink.Plugin
	ctx    context.Context
	chunk  apisink.AudioChunk
	done   chan error
	op     *deviceOp // supplied for lease ops so the executor can reply directly on success
}

type deviceOp struct {
	kind      execKind
	handle    apisink.Plugin
	ctx       context.Context
	chunk     apisink.AudioChunk
	lease     *sinkLease
	internal  bool
	replied   int32 // atomic: 1 when this op's caller has been answered exactly once
	reply     chan arbReply
	ctxCancel context.CancelFunc
	onClose   func(error)
}

type sinkOpenAttempt struct {
	id      uint64
	plugin  apisink.Plugin
	pcm     apitypes.PCMFormat
	openCfg apisink.Config
	// owned reports whether the attempt's plugin instance came from the
	// configured SinkFactory (or is the disposable first instance when a
	// factory is configured). When false the instance is the caller-supplied
	// configed plugin reused for every open because no factory exists; a
	// failed Open must NOT close it (the next retry reuses the same instance).
	owned bool
	// startedAt is the monotonic wall-clock time the Open attempt began; used
	// for the sink_open duration histogram and open log lines.
	startedAt time.Time
	// prewarmOnly reports that the attempt started with no live lease waiter
	// (it was initiated solely for a prewarm). Its failure must not arm the
	// lazy-open backoff unless a live SPEAK waiter joined during the attempt.
	prewarmOnly bool
	resultCh    chan error
}

type lateOpenResult struct {
	attempt *sinkOpenAttempt
	err     error
}

// outputArbiter owns one output module's single sink handle. Two goroutines
// serve each module: the control goroutine owns the state machine (handle,
// lease wait queue, open/backoff/invalidate/close policy) and never calls a
// sink Plugin method; the executor goroutine is the sole caller of Write,
// Drain, Cancel and Close (Open runs in a helper goroutine so a hung backend
// can be abandoned with the existing 1.5 s timeout and late-open cap). The
// executor is also the only goroutine that may block on a device call; the
// control loop remains responsive and contains a hung Close (wedge timer,
// ErrSinkStuck to waiters/ops, no new Open until the call returns).
type outputArbiter struct {
	d        *Dispatcher
	module   string
	kind     string // backend kind for metric labels (cfg.Name, falling back to module)
	cfg      apisink.Config
	configed apisink.Plugin
	logger   *slog.Logger
	metrics  *metrics.Registry
	ctx      context.Context

	factory        func(string) (apisink.Plugin, error)
	openTimeout    time.Duration
	backoff        func(int) time.Duration
	lateGrace      time.Duration
	teardownBudget time.Duration
	clock          func() time.Time
	agingStep      time.Duration

	reqCh       chan arbRequest
	execCh      chan execCmd
	lateCh      chan lateOpenResult
	controlStop chan struct{}
	execDone    chan struct{}
	done        chan struct{}
	startOnce   sync.Once

	// control-owned state
	handle             apisink.Plugin
	format             apitypes.PCMFormat
	streamConfigurable bool
	// prewarmedUnused marks a handle opened by a prewarm-only attempt that has
	// not been leased yet. A live request whose channel count/encoding cannot
	// use it discards it and opens lazily at its own format, preserving the
	// lazy-open behavior for non-mono/non-S16LE engines.
	prewarmedUnused bool
	achieved        apisink.AchievedParams
	used            bool
	failures        int
	nextTry         time.Time
	lastErr         error
	opening         *sinkOpenAttempt
	openTimer       *time.Timer
	lateOpens       int
	lateAt          time.Time
	waiters         []*leaseWaiter
	prewarms        []*prewarmWaiter
	active          *sinkLease
	barrier         *sinkLease
	broken          bool
	brokenCause     error
	handleClosing   bool
	closeDeadline   time.Time
	closeTimer      *time.Timer
	closing         bool
	closed          bool
	closeWaiters    []chan arbReply
	closeErrors     []error
	closeGen        uint64
	stuck           bool
	opStuck         bool
	opQueue         []*deviceOp
	opFree          []*deviceOp // control-goroutine-owned deviceOp reuse list
	curOp           *deviceOp
	curDone         chan error
	execResult      chan error // single reusable exec-result channel (one op in flight)
	curCtxDone      <-chan struct{}
	wedgeTimer      *time.Timer
	wedgeArmed      bool
	nextSeq         uint64
	nextAttempt     uint64
	healthTicker    *time.Ticker
	lastUnderruns   uint64
	eventCh         <-chan apisink.Event // optional EventSource channel of the live handle
	unknownEventLog bool                 // debug-logged one unknown event kind
}

func newOutputArbiter(d *Dispatcher, module string, cfg apisink.Config, plugin apisink.Plugin, logger *slog.Logger, ctx context.Context) *outputArbiter {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	clock := d.clock
	if clock == nil {
		clock = time.Now
	}
	aging := d.agingStep
	if aging == 0 {
		aging = defaultAgingStep
	}
	openTimeout := d.cfg.SinkOpenTimeout
	if openTimeout <= 0 {
		openTimeout = defaultSinkOpenTimeout
	}
	return &outputArbiter{
		d:              d,
		module:         module,
		kind:           outputBackendKind(module, cfg),
		cfg:            cfg,
		configed:       plugin,
		logger:         logger,
		metrics:        d.metrics,
		ctx:            ctx,
		factory:        d.cfg.SinkFactory,
		openTimeout:    openTimeout,
		backoff:        defaultSinkBackoff,
		lateGrace:      lateOpenGrace,
		teardownBudget: defaultTeardownBudget,
		clock:          clock,
		agingStep:      aging,
		reqCh:          make(chan arbRequest),
		execCh:         make(chan execCmd, 1),
		execResult:     make(chan error, 1),
		opQueue:        make([]*deviceOp, 0, 4),
		lateCh:         make(chan lateOpenResult),
		controlStop:    make(chan struct{}),
		execDone:       make(chan struct{}),
		done:           make(chan struct{}),
	}
}

func (a *outputArbiter) now() time.Time { return a.clock() }

func (a *outputArbiter) ensureStarted() {
	a.startOnce.Do(func() {
		go a.execLoop()
		go a.run()
	})
}

func (a *outputArbiter) execLoop() {
	defer close(a.execDone)
	defer safego.Recover(a.logger, "dispatch.sink_executor", nil)
	for cmd := range a.execCh {
		var err error
		func() {
			defer safego.Recover(a.logger, "dispatch.sink_op", func(v any) {
				err = fmt.Errorf("dispatch: sink panic: %v", v)
			})
			switch cmd.kind {
			case execWrite:
				err = cmd.handle.Write(cmd.ctx, apisink.AudioChunk{PCM: cmd.chunk.PCM, Format: cmd.chunk.Format})
			case execDrain:
				err = cmd.handle.Drain(cmd.ctx)
			case execCancel:
				err = cmd.handle.Cancel(cmd.ctx)
			case execPause:
				if pc, ok := cmd.handle.(apisink.PauseController); ok {
					err = pc.Pause(cmd.ctx)
				}
			case execResume:
				if pc, ok := cmd.handle.(apisink.PauseController); ok {
					err = pc.Resume(cmd.ctx)
				}
			case execClose:
				err = cmd.handle.Close()
			}
		}()
		// On success, answer the waiting lease op straight from the executor so
		// the worker wakes without waiting for a control-goroutine handoff.
		// The atomic replied flag guarantees exactly one reply even if a wedge
		// timeout already answered the caller; errors stay on the control path.
		// Pause/Resume replies are deferred to the control goroutine so the
		// lease's paused/pauseApplied state is updated before the caller wakes
		// (a worker may immediately issue Resume after Pause returns).
		if cmd.op != nil && err == nil && cmd.op.reply != nil &&
			cmd.kind != execPause && cmd.kind != execResume {
			if atomic.CompareAndSwapInt32(&cmd.op.replied, 0, 1) {
				sendReply(cmd.op.reply, arbReply{})
			}
		}
		cmd.done <- err
	}
}

func (a *outputArbiter) Acquire(ctx context.Context, req LeaseRequest) (Lease, error) {
	if ctx == nil {
		return nil, errors.New("dispatch: Acquire: nil ctx")
	}
	if req.Module == "" {
		req.Module = a.module
	}
	a.ensureStarted()
	w := &leaseWaiter{
		req:  req,
		ctx:  ctx,
		done: make(chan arbReply, 1),
	}
	msg := arbRequest{kind: arbReqAcquire, ctx: ctx, req: req, waiter: w}
	select {
	case a.reqCh <- msg:
	case <-a.done:
		return nil, ErrShutdown
	}
	select {
	case r := <-w.done:
		if r.err != nil {
			return nil, r.err
		}
		if err := ctx.Err(); err != nil {
			if r.lease != nil {
				r.lease.Release()
			}
			return nil, err
		}
		return r.lease, nil
	case <-ctx.Done():
		w.cancelled.Store(true)
		// The abandon acknowledgement is only needed on this rare cancellation
		// path; assigning it before the channel send publishes it to the
		// control goroutine (channel send happens-before receive).
		ack := make(chan struct{})
		w.abandonAck = ack
		select {
		case a.reqCh <- arbRequest{kind: arbReqAbandonAcquire, waiter: w}:
			select {
			case <-ack:
			case <-a.done:
			}
		case <-a.done:
		}
		// Drain a racing grant reply (the abandon request owns releasing it).
		select {
		case r := <-w.done:
			if r.lease != nil {
				r.lease.Release()
			}
		default:
		}
		return nil, ctx.Err()
	case <-a.done:
		return nil, ErrShutdown
	}
}

func (a *outputArbiter) Prewarm(ctx context.Context, module string, format apitypes.PCMFormat) error {
	if ctx == nil {
		return errors.New("dispatch: Prewarm: nil ctx")
	}
	a.ensureStarted()
	pw := &prewarmWaiter{
		format:     format,
		ctx:        ctx,
		done:       make(chan error, 1),
		abandonAck: make(chan struct{}),
	}
	select {
	case a.reqCh <- arbRequest{kind: arbReqPrewarm, ctx: ctx, format: format, prewarm: pw}:
	case <-ctx.Done():
		return ctx.Err()
	case <-a.done:
		return ErrShutdown
	}
	select {
	case err := <-pw.done:
		return err
	case <-ctx.Done():
		pw.cancelled.Store(true)
		// Tell the control goroutine to drop the waiter now rather than
		// leaving a stale entry until the next open/close event.
		select {
		case a.reqCh <- arbRequest{kind: arbReqAbandonPrewarm, prewarm: pw}:
			select {
			case <-pw.abandonAck:
			case <-a.done:
			}
		case <-a.done:
		}
		return ctx.Err()
	case <-a.done:
		return ErrShutdown
	}
}

func (a *outputArbiter) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.ensureStarted()
	reply := make(chan arbReply, 1)
	select {
	case a.reqCh <- arbRequest{kind: arbReqClose, ctx: ctx, closeCh: reply}:
	case <-a.done:
		return nil
	}
	select {
	case r := <-reply:
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	case <-a.done:
		// The control goroutine sends the close result before closing done;
		// when both become ready the select may pick done, so drain reply
		// first instead of discarding a recorded close error.
		select {
		case r := <-reply:
			return r.err
		default:
			return nil
		}
	}
}

// waitersCount returns the number of leases currently queued on the arbiter.
// It is an internal inspection helper used by tests to synchronise with the
// control goroutine without racing on its state.
func (a *outputArbiter) waitersCount() int {
	a.ensureStarted()
	reply := make(chan arbReply, 1)
	select {
	case a.reqCh <- arbRequest{kind: arbReqWaiters, reply: reply}:
	case <-a.done:
		return -1
	}
	select {
	case r := <-reply:
		return r.count
	case <-a.done:
		return -1
	}
}

// prewarmsCount returns the number of queued prewarm waiters. Internal test
// inspection helper; synchronises through the control goroutine.
func (a *outputArbiter) prewarmsCount() int {
	a.ensureStarted()
	reply := make(chan arbReply, 1)
	select {
	case a.reqCh <- arbRequest{kind: arbReqPrewarmWaiters, reply: reply}:
	case <-a.done:
		return -1
	}
	select {
	case r := <-reply:
		return r.count
	case <-a.done:
		return -1
	}
}

// arbReplyPool recycles the one-shot reply channels used by lease Write/Drain/
// Cancel operations. Each operation receives exactly one reply; the wedged-op
// path marks deviceOp.replied so a late executor result never double-sends into
// a recycled channel.
var arbReplyPool = sync.Pool{
	New: func() any { return make(chan arbReply, 1) },
}

func (a *outputArbiter) leaseOp(l *sinkLease, kind arbReqKind, chunk apisink.AudioChunk, ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	reply := arbReplyPool.Get().(chan arbReply)
	req := arbRequest{kind: kind, lease: l, chunk: chunk, ctx: ctx, reply: reply}
	// Write and Drain observe both the caller context and the lease context
	// (cancelled on preemption/cancel/shutdown); Cancel must still reach the
	// device after the lease ctx is cancelled, so it observes only its own
	// bounded context. Every op also unblocks when the arbiter exits.
	if kind == arbReqCancel {
		select {
		case a.reqCh <- req:
		case <-ctx.Done():
			return ctx.Err()
		case <-a.done:
			return ErrShutdown
		}
		select {
		case r := <-reply:
			arbReplyPool.Put(reply)
			return r.err
		case <-ctx.Done():
			return ctx.Err()
		case <-a.done:
			return ErrShutdown
		}
	}
	select {
	case a.reqCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-l.ctx.Done():
		return l.ctx.Err()
	case <-a.done:
		return ErrShutdown
	}
	select {
	case r := <-reply:
		arbReplyPool.Put(reply)
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	case <-l.ctx.Done():
		return l.ctx.Err()
	case <-a.done:
		return ErrShutdown
	}
}

// allocDeviceOp returns a zeroed deviceOp from the arbiter's control-owned
// reuse list (or a fresh one when empty). Only the control goroutine may call
// it. releaseDeviceOp clears references and returns op to the list.
func (a *outputArbiter) allocDeviceOp() *deviceOp {
	if n := len(a.opFree); n > 0 {
		op := a.opFree[n-1]
		a.opFree[n-1] = nil
		a.opFree = a.opFree[:n-1]
		*op = deviceOp{}
		return op
	}
	return new(deviceOp)
}

func (a *outputArbiter) releaseDeviceOp(op *deviceOp) {
	if op == nil {
		return
	}
	*op = deviceOp{}
	if len(a.opFree) < 16 {
		a.opFree = append(a.opFree, op)
	}
}

func (a *outputArbiter) popQueuedDeviceOp() *deviceOp {
	op := a.opQueue[0]
	copy(a.opQueue, a.opQueue[1:])
	a.opQueue[len(a.opQueue)-1] = nil
	a.opQueue = a.opQueue[:len(a.opQueue)-1]
	return op
}

func sendReply(ch chan arbReply, r arbReply) {
	if ch == nil {
		return
	}
	select {
	case ch <- r:
	default:
	}
}

func sendErr(ch chan error, err error) {
	if ch == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
}

func stopTimer(t *time.Timer) {
	if t != nil {
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
	}
}
