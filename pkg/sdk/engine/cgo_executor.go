package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
)

// CGoExecutor confines an arbitrary number of C-API calls onto a single
// long-lived OS thread. The thread is created with runtime.LockOSThread at
// Start and held until Stop. This is the canonical pattern for CGO plugins
// whose underlying C library keeps state in thread-local storage
// (libespeak-ng 1.52 confirmed; libespeak 1.48 probably; librhvoice
// suspected; sherpa-onnx's OfflineTts unknown).
//
// Concurrency contract:
//   - Submit / SubmitValue are safe to call from any goroutine. fn
//     invocations are serialised on the executor thread in submission order.
//   - ctx cancellation aborts the Submit RPC; it does NOT interrupt fn once
//     fn has started. fn that wants to be interruptible must check ctx
//     itself or arrange a sidecar signal observed from within fn.
//   - The buffered work channel has small capacity (per-engine serialiser;
//     contention is bounded by the engine's own mutex). Backpressure on
//     submit is by design — submitters block waiting for the worker.
//
// Lifecycle:
//   - NewCGoExecutor returns a stopped executor.
//   - Start spawns the worker goroutine, pins it via LockOSThread, returns.
//     Calling Start twice (or after Stop) returns an error wrapping
//     ErrExecutorStopped; the executor cannot be restarted.
//   - Stop / StopContext close the work channel, wait (bounded for
//     StopContext / Stop) for the worker to drain + exit, and fail any
//     concurrent Submit attempts with ErrExecutorStopped. Both are idempotent.
//   - If StopContext's context expires before the worker exits, it returns an
//     error wrapping ErrExecutorStopTimeout and ctx.Err(), and abandons any
//     queued-but-not-started items so their submitters unblock with
//     ErrExecutorStopped without running fn. An already-running fn is not
//     interrupted: Go cannot safely kill the pinned thread. A C call that
//     never returns therefore leaks the worker goroutine until the process
//     exits; the plugin host's bounded Shutdown RPC/Kill is the process-level
//     remedy. Stop no longer hangs the engine shutdown on such a call.
type CGoExecutor struct {
	mu      sync.Mutex
	started bool
	stopped bool

	// abandonedClosed records that a StopContext timeout closed abandoned;
	// protected by mu.
	abandonedClosed bool

	stopTimeout time.Duration

	work      chan cgoWorkItem
	stopping  chan struct{} // closed by Stop* to signal the worker to exit after draining
	abandoned chan struct{} // closed on StopContext timeout to abandon queued work
	done      chan struct{} // closed by the worker after exit
}

// ErrExecutorStopped is returned by Submit / SubmitValue when the executor
// has been stopped before the work item could be dispatched, and by Start when
// the executor was already started or already stopped.
var ErrExecutorStopped = errors.New("cgo executor: stopped")

// ErrExecutorNotStarted is returned by Submit / SubmitValue when the
// executor has not yet been Started (or has already been Stopped).
var ErrExecutorNotStarted = errors.New("cgo executor: not started")

// ErrExecutorStopTimeout is returned (wrapped together with ctx.Err()) by
// StopContext / Stop when the worker does not drain and exit before the stop
// deadline. Queued-but-not-started items are abandoned with ErrExecutorStopped;
// an in-flight fn may still complete later on the pinned thread.
var ErrExecutorStopTimeout = errors.New("cgo executor: stop timed out")

// DefaultExecutorStopTimeout is the bounded join timeout used by Stop() for
// executors constructed without NewCGoExecutorWithStopTimeout.
const DefaultExecutorStopTimeout = 2 * time.Second

// cgoWorkItemResult carries the return values of an executed fn back to the
// caller of Submit / SubmitValue. resultCh is buffered-1 so the executor
// never blocks publishing the result even if the submitter has gone away
// via ctx cancellation.
type cgoWorkItemResult struct {
	value any
	err   error
}

// cgoWorkItemClaim is shared between the submitter's copy of a work item and
// the copy received by the worker goroutine. state is protected by the
// executor mutex so claiming (run) and abandoning (timeout) are linearizable:
// a queued item either starts running before abandonment or is abandoned and
// never runs.
type cgoWorkItemClaim struct {
	state cgoWorkItemState
}

type cgoWorkItemState uint8

const (
	cgoItemQueued cgoWorkItemState = iota
	cgoItemRunning
	cgoItemAbandoned
)

type cgoWorkItem struct {
	fn       func() (any, error)
	resultCh chan cgoWorkItemResult
	claim    *cgoWorkItemClaim // nil only for internal/synthetic test items
}

// cgoExecutorWorkChanCap sizes the buffered work channel. The executor is
// a per-engine serialiser; contention is bounded by the engine's own mutex
// upstream, so a small buffer suffices. The buffer absorbs the brief lag
// between Submit's send and the worker's receive without forcing the
// submitter to park on every call.
const cgoExecutorWorkChanCap = 8

// maxCGoPanicMessageBytes bounds the panic text delivered to callers of a
// panicking work function so an oversized panic value cannot bloat results.
const maxCGoPanicMessageBytes = 512

// NewCGoExecutor returns a stopped executor. Call Start before Submit.
func NewCGoExecutor() *CGoExecutor {
	return &CGoExecutor{}
}

// NewCGoExecutorWithStopTimeout returns a stopped executor whose Stop() join
// timeout is d. A non-positive d selects DefaultExecutorStopTimeout.
func NewCGoExecutorWithStopTimeout(d time.Duration) *CGoExecutor {
	if d <= 0 {
		d = DefaultExecutorStopTimeout
	}
	return &CGoExecutor{stopTimeout: d}
}

// Start spawns the worker goroutine and pins it via runtime.LockOSThread.
// Returns an error wrapping ErrExecutorStopped if the executor has already
// been Stopped or was already Started (a second Start never spawns another
// worker and leaves the executor usable; it cannot be restarted).
func (e *CGoExecutor) Start() error {
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return ErrExecutorStopped
	}
	if e.started {
		e.mu.Unlock()
		return fmt.Errorf("%w: already started", ErrExecutorStopped)
	}
	e.work = make(chan cgoWorkItem, cgoExecutorWorkChanCap)
	e.stopping = make(chan struct{})
	e.abandoned = make(chan struct{})
	e.done = make(chan struct{})
	e.started = true
	work := e.work
	stopping := e.stopping
	done := e.done
	e.mu.Unlock()

	ready := make(chan struct{})
	// Worker goroutine. Owner: this executor. Stop: Stop* closes e.stopping;
	// the worker drains any buffered items then exits, closing e.done.
	// LockOSThread is the load-bearing line: every fn runs on this exact OS
	// thread, so any thread-local state the underlying C library keeps stays
	// coherent for the executor's entire lifetime. Panics inside fn are
	// recovered on this same goroutine, so the thread stays pinned and the
	// worker survives to run subsequent items.
	//
	// Drain-on-stop semantics: items already in the buffered work channel
	// when Stop fires DO run unless StopContext timed out and closed
	// e.abandoned; abandoned not-yet-started items receive ErrExecutorStopped
	// without running. Submitters parked on `case work <- item` observe
	// stopping and unblock with ErrExecutorStopped — they do NOT enqueue.
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		close(ready)
		for {
			select {
			case item := <-work:
				e.executeItem(&item)
			case <-stopping:
				// Drain any items already buffered, then exit.
				for {
					select {
					case item := <-work:
						e.executeItem(&item)
					default:
						return
					}
				}
			}
		}
	}()
	<-ready
	return nil
}

// executeItem runs one work item on the pinned worker unless it has been
// abandoned. Every item with a result channel receives exactly one result.
func (e *CGoExecutor) executeItem(item *cgoWorkItem) {
	if !e.claimItem(item) {
		return
	}
	value, err := runCGoItem(item.fn)
	sendItemResult(item, cgoWorkItemResult{value: value, err: err})
}

// claimItem linearises "start running" against abandonment. It returns true
// only when the item transitioned from queued to running; an abandoned queued
// item receives ErrExecutorStopped instead of running.
func (e *CGoExecutor) claimItem(item *cgoWorkItem) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if item.claim == nil {
		if e.abandonedClosed {
			sendItemResult(item, cgoWorkItemResult{err: ErrExecutorStopped})
			return false
		}
		return true
	}
	if e.abandonedClosed || item.claim.state != cgoItemQueued {
		if item.claim.state == cgoItemQueued {
			item.claim.state = cgoItemAbandoned
			sendItemResult(item, cgoWorkItemResult{err: ErrExecutorStopped})
		}
		return false
	}
	item.claim.state = cgoItemRunning
	return true
}

// abandonQueued abandons a queued item from the submitter's abandonment path.
// It returns true when the item was still queued and has now been delivered
// ErrExecutorStopped on its result channel; false when the worker already
// claimed (or abandoned) the item.
func (e *CGoExecutor) abandonQueued(item *cgoWorkItem) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if item.claim == nil {
		return true
	}
	if item.claim.state == cgoItemQueued {
		item.claim.state = cgoItemAbandoned
		sendItemResult(item, cgoWorkItemResult{err: ErrExecutorStopped})
		return true
	}
	return false
}

func sendItemResult(item *cgoWorkItem, res cgoWorkItemResult) {
	if item.resultCh != nil {
		item.resultCh <- res
	}
}

// runCGoItem invokes fn with panic recovery. The recover runs on the worker's
// pinned goroutine so LockOSThread remains in effect for subsequent items; a
// panic is converted to a bounded non-nil error.
func runCGoItem(fn func() (any, error)) (value any, err error) {
	defer func() {
		if r := recover(); r != nil {
			value = nil
			err = formatCGoPanic(r)
		}
	}()
	return fn()
}

func formatCGoPanic(v any) error {
	msg := fmt.Sprint(v)
	if len(msg) > maxCGoPanicMessageBytes {
		msg = msg[:maxCGoPanicMessageBytes] + "..."
	}
	return fmt.Errorf("cgo executor: panic: %s", msg)
}

// Stop signals the worker, drains pending Submits (running buffered items
// unless abandoned), and joins the goroutine bounded by the configured stop
// timeout (DefaultExecutorStopTimeout unless set by
// NewCGoExecutorWithStopTimeout). Idempotent.
func (e *CGoExecutor) Stop() error {
	e.mu.Lock()
	d := e.stopTimeout
	e.mu.Unlock()
	if d <= 0 {
		d = DefaultExecutorStopTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return e.StopContext(ctx)
}

// StopContext signals the worker once (no new Submit is admitted), waits for
// it to drain + exit or for ctx to finish, and is idempotent. On ctx
// expiration it abandons queued-but-not-started items with ErrExecutorStopped
// (without running them) and returns an error wrapping both
// ErrExecutorStopTimeout and ctx.Err(). An in-flight fn is not interrupted;
// a later Stop/StopContext may return nil once the worker exits.
func (e *CGoExecutor) StopContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	if !e.started {
		e.stopped = true
		e.mu.Unlock()
		return nil
	}
	if !e.stopped {
		e.stopped = true
		close(e.stopping)
	}
	done := e.done
	abandoned := e.abandoned
	work := e.work
	e.mu.Unlock()

	// Prefer a clean nil result when the worker is already gone.
	select {
	case <-done:
		return nil
	default:
	}

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		select {
		case <-done:
			return nil
		default:
		}
	}

	e.mu.Lock()
	if !e.abandonedClosed {
		e.abandonedClosed = true
		close(abandoned)
	}
	e.mu.Unlock()
	// Deliver ErrExecutorStopped to queued items immediately so callers (and
	// their result channels) never wait for a hung in-flight fn to return.
	e.abandonBuffered(work)
	return fmt.Errorf("%w: %w", ErrExecutorStopTimeout, ctx.Err())
}

// abandonBuffered drains the buffered work channel without running anything,
// delivering ErrExecutorStopped to every item whose claim is still queued.
// Items already claimed by the worker are left to complete.
func (e *CGoExecutor) abandonBuffered(work chan cgoWorkItem) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		select {
		case item := <-work:
			if item.claim == nil {
				sendItemResult(&item, cgoWorkItemResult{err: ErrExecutorStopped})
				continue
			}
			if item.claim.state == cgoItemQueued {
				item.claim.state = cgoItemAbandoned
				sendItemResult(&item, cgoWorkItemResult{err: ErrExecutorStopped})
			}
		default:
			return
		}
	}
}

// Submit dispatches fn onto the executor's pinned thread, blocks until fn
// returns, and returns fn's error. ctx cancellation aborts the Submit RPC
// and returns ctx.Err(); it does NOT interrupt fn once fn has started.
func (e *CGoExecutor) Submit(ctx context.Context, fn func() error) error {
	if fn == nil {
		return errors.New("cgo executor: nil fn")
	}
	_, err := e.SubmitValue(ctx, func() (any, error) {
		return nil, fn()
	})
	return err
}

// SubmitValue is Submit with a return value. Useful for C calls that
// return a status code or a handle the caller needs.
func (e *CGoExecutor) SubmitValue(ctx context.Context, fn func() (any, error)) (any, error) {
	if fn == nil {
		return nil, errors.New("cgo executor: nil fn")
	}

	e.mu.Lock()
	if !e.started {
		e.mu.Unlock()
		return nil, ErrExecutorNotStarted
	}
	if e.stopped {
		e.mu.Unlock()
		return nil, ErrExecutorStopped
	}
	work := e.work
	stopping := e.stopping
	abandoned := e.abandoned
	done := e.done
	e.mu.Unlock()

	// Buffered-1 so the worker can always publish without blocking, even
	// if this Submit caller has gone away via ctx cancel.
	resultCh := make(chan cgoWorkItemResult, 1)
	item := cgoWorkItem{fn: fn, resultCh: resultCh, claim: &cgoWorkItemClaim{}}

	// Enqueue, respecting ctx + a stop-race. The work channel is NEVER
	// closed (Stop signals via the stopping channel instead) so we cannot
	// hit "send on closed channel". A concurrent Stop closes stopping,
	// and Submit observes it through select; if we lose the select race
	// and enqueue first, the worker drains the buffered item per the
	// drain-on-stop semantics — fn runs exactly once unless abandoned.
	select {
	case work <- item:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-stopping:
		return nil, ErrExecutorStopped
	}

	select {
	case res := <-resultCh:
		return res.value, res.err
	case <-ctx.Done():
		// fn may still run on the executor thread; that is documented.
		return nil, ctx.Err()
	case <-abandoned:
		if e.abandonQueued(&item) {
			return nil, ErrExecutorStopped
		}
		// The worker already claimed (started) the item before abandonment;
		// its in-flight fn may complete later. Do not spin on the closed
		// abandoned channel.
		select {
		case res := <-resultCh:
			return res.value, res.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case <-done:
		// Worker exited. If our item was left queued (lost the enqueue-vs-
		// drain race), abandon it and deliver ErrExecutorStopped to its
		// result channel; otherwise fn already ran and its result is ready.
		e.abandonQueued(&item)
		select {
		case res := <-resultCh:
			return res.value, res.err
		default:
			return nil, ErrExecutorStopped
		}
	}
}
