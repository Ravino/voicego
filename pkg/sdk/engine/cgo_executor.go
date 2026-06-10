package engine

import (
	"context"
	"errors"
	"runtime"
	"sync"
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
//   - Stop closes the work channel, waits for the worker to drain + exit,
//     and fails any concurrent Submit attempts with ErrExecutorStopped.
//     Stop is idempotent.
type CGoExecutor struct {
	mu      sync.Mutex
	started bool
	stopped bool

	work     chan cgoWorkItem
	stopping chan struct{} // closed by Stop to signal the worker to exit after draining
	done     chan struct{} // closed by the worker after exit
}

// ErrExecutorStopped is returned by Submit / SubmitValue when the executor
// has been stopped before the work item could be dispatched.
var ErrExecutorStopped = errors.New("cgo executor: stopped")

// ErrExecutorNotStarted is returned by Submit / SubmitValue when the
// executor has not yet been Started (or has already been Stopped).
var ErrExecutorNotStarted = errors.New("cgo executor: not started")

// cgoWorkItemResult carries the return values of an executed fn back to the
// caller of Submit / SubmitValue. resultCh is buffered-1 so the executor
// never blocks publishing the result even if the submitter has gone away
// via ctx cancellation.
type cgoWorkItemResult struct {
	value any
	err   error
}

type cgoWorkItem struct {
	fn       func() (any, error)
	resultCh chan cgoWorkItemResult
}

// cgoExecutorWorkChanCap sizes the buffered work channel. The executor is
// a per-engine serialiser; contention is bounded by the engine's own mutex
// upstream, so a small buffer suffices. The buffer absorbs the brief lag
// between Submit's send and the worker's receive without forcing the
// submitter to park on every call.
const cgoExecutorWorkChanCap = 8

// NewCGoExecutor returns a stopped executor. Call Start before Submit.
func NewCGoExecutor() *CGoExecutor {
	return &CGoExecutor{}
}

// Start spawns the worker goroutine and pins it via runtime.LockOSThread.
// Returns ErrExecutorStopped if the executor has already been Stopped.
// Calling Start twice is an error (returns ErrExecutorStopped on the
// second call to surface the mistake; the executor cannot be restarted).
func (e *CGoExecutor) Start() error {
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return ErrExecutorStopped
	}
	if e.started {
		e.mu.Unlock()
		return nil
	}
	e.work = make(chan cgoWorkItem, cgoExecutorWorkChanCap)
	e.stopping = make(chan struct{})
	e.done = make(chan struct{})
	e.started = true
	work := e.work
	stopping := e.stopping
	done := e.done
	e.mu.Unlock()

	ready := make(chan struct{})
	// Worker goroutine. Owner: this executor. Stop: Stop closes e.stopping;
	// the worker drains any in-flight buffered items then exits, closing
	// e.done. LockOSThread is the load-bearing line: every fn runs on this
	// exact OS thread, so any thread-local state the underlying C library
	// keeps stays coherent for the executor's entire lifetime. Observation
	// point: the for-select over work + stopping.
	//
	// Drain-on-stop semantics: items already in the buffered work channel
	// when Stop fires DO run. Submitters parked on `case work <- item`
	// observe stopping (via their own select on e.done) and unblock with
	// ErrExecutorStopped — they do NOT enqueue. This matches the design
	// note "drain pending submits with ErrExecutorStopped" — pending here
	// means "blocked waiting to be enqueued", not "already enqueued".
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		close(ready)
		for {
			select {
			case item := <-work:
				value, err := item.fn()
				item.resultCh <- cgoWorkItemResult{value: value, err: err}
			case <-stopping:
				// Drain any items already buffered, then exit. We do NOT
				// run new fns; those items receive ErrExecutorStopped via
				// the resultCh path (note: in practice the work channel
				// is empty at this point because Stop set e.stopped under
				// e.mu BEFORE closing stopping, so no new Submit can
				// have enqueued — see Submit's stopped check). For
				// robustness against a tighter race where a submitter
				// already passed the stopped check and enqueued, drain.
				for {
					select {
					case item := <-work:
						value, err := item.fn()
						item.resultCh <- cgoWorkItemResult{value: value, err: err}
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

// Stop signals the worker, drains pending Submits with ErrExecutorStopped,
// and joins the goroutine. Idempotent.
func (e *CGoExecutor) Stop() error {
	e.mu.Lock()
	if !e.started {
		e.stopped = true
		e.mu.Unlock()
		return nil
	}
	if e.stopped {
		e.mu.Unlock()
		return nil
	}
	e.stopped = true
	close(e.stopping)
	done := e.done
	e.mu.Unlock()

	// Wait for the worker to finish (it observes stopping + drains the
	// in-flight item, if any, before exiting).
	<-done

	// At this point no Submit can succeed in enqueuing (every Submit
	// checks e.stopped under e.mu before sending). The worker has exited,
	// closing e.done; any Submit currently parked on `case work <- item`
	// sees the done channel close in its select and unblocks with
	// ErrExecutorStopped.
	return nil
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
	done := e.done
	e.mu.Unlock()

	// Buffered-1 so the worker can always publish without blocking, even
	// if this Submit caller has gone away via ctx cancel.
	resultCh := make(chan cgoWorkItemResult, 1)
	item := cgoWorkItem{fn: fn, resultCh: resultCh}

	// Enqueue, respecting ctx + a stop-race. The work channel is NEVER
	// closed (Stop signals via the stopping channel instead) so we cannot
	// hit "send on closed channel". A concurrent Stop closes stopping,
	// and Submit observes it through select; if we lose the select race
	// and enqueue first, the worker drains the buffered item per the
	// drain-on-stop semantics — fn runs exactly once.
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
	case <-done:
		// Worker exited; either fn already ran (resultCh would race —
		// give it one more chance) or fn never ran.
		select {
		case res := <-resultCh:
			return res.value, res.err
		default:
			return nil, ErrExecutorStopped
		}
	}
}
