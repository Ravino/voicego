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

// LeaseRequest describes one utterance's request for the shared output device.
type LeaseRequest struct {
	Module    string
	ClientID  itypes.ClientID
	MessageID itypes.MessageID
	Priority  itypes.Priority
	Format    apitypes.PCMFormat
}

// Lease is held by one triple worker for one utterance. Exactly one terminal
// call (Drain or Cancel) is made for a lease that performed a Write; Release is
// idempotent and returns the device to the arbiter.
type Lease interface {
	Write(ctx context.Context, chunk apisink.AudioChunk) error
	Drain(ctx context.Context) error
	Cancel(ctx context.Context) error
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
	arbReqWrite
	arbReqDrain
	arbReqCancel
	arbReqRelease
	arbReqClose
	arbReqWaiters // internal inspection: reply carries the current lease-waiter count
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
	cancelQueued   bool
	revoked        bool
	released       bool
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
	execClose
)

type execCmd struct {
	kind   execKind
	handle apisink.Plugin
	ctx    context.Context
	chunk  apisink.AudioChunk
	done   chan error
}

type deviceOp struct {
	kind      execKind
	handle    apisink.Plugin
	ctx       context.Context
	chunk     apisink.AudioChunk
	lease     *sinkLease
	internal  bool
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
	owned    bool
	resultCh chan error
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
	achieved           apisink.AchievedParams
	used               bool
	failures           int
	nextTry            time.Time
	lastErr            error
	opening            *sinkOpenAttempt
	openTimer          *time.Timer
	lateOpens          int
	lateAt             time.Time
	waiters            []*leaseWaiter
	prewarms           []*prewarmWaiter
	active             *sinkLease
	barrier            *sinkLease
	broken             bool
	brokenCause        error
	handleClosing      bool
	closeDeadline      time.Time
	closeTimer         *time.Timer
	closing            bool
	closed             bool
	closeWaiters       []chan arbReply
	closeErrors        []error
	closeGen           uint64
	stuck              bool
	opStuck            bool
	opQueue            []*deviceOp
	curOp              *deviceOp
	curDone            chan error
	curCtxDone         <-chan struct{}
	wedgeTimer         *time.Timer
	wedgeArmed         bool
	nextSeq            uint64
	nextAttempt        uint64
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
			case execClose:
				err = cmd.handle.Close()
			}
		}()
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
		req:        req,
		ctx:        ctx,
		done:       make(chan arbReply, 1),
		abandonAck: make(chan struct{}),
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
		select {
		case a.reqCh <- arbRequest{kind: arbReqAbandonAcquire, waiter: w}:
			select {
			case <-w.abandonAck:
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
		format: format,
		ctx:    ctx,
		done:   make(chan error, 1),
	}
	select {
	case a.reqCh <- arbRequest{kind: arbReqPrewarm, ctx: ctx, format: format, prewarm: pw}:
	case <-a.done:
		return ErrShutdown
	}
	select {
	case err := <-pw.done:
		return err
	case <-ctx.Done():
		pw.cancelled.Store(true)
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
		return nil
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

func (a *outputArbiter) leaseOp(l *sinkLease, kind arbReqKind, chunk apisink.AudioChunk, ctx context.Context) error {
	if ctx == nil {
		ctx = l.ctx
	}
	reply := make(chan arbReply, 1)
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
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	case <-l.ctx.Done():
		return l.ctx.Err()
	case <-a.done:
		return ErrShutdown
	}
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
