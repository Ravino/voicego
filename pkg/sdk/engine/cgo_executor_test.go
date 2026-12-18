package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestCGoExecutor_ConcurrentSubmittersSameThread is the load-bearing test for
// the whole exercise: regardless of how many submitters call in parallel,
// every fn must run on the SAME OS thread (the worker's pinned thread).
// libespeak-ng 1.52 keeps voice/parameter state in OS-thread TLS, so any
// fn that drifts across threads silently corrupts the engine.
func TestCGoExecutor_ConcurrentSubmittersSameThread(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	const submitters = 50
	const perSubmitter = 20

	var (
		mu   sync.Mutex
		tids []int
	)
	var wg sync.WaitGroup
	wg.Add(submitters)
	for range submitters {
		go func() {
			defer wg.Done()
			for range perSubmitter {
				if err := e.Submit(context.Background(), func() error {
					tid := syscall.Gettid()
					mu.Lock()
					tids = append(tids, tid)
					mu.Unlock()
					return nil
				}); err != nil {
					t.Errorf("Submit: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	if len(tids) != submitters*perSubmitter {
		t.Fatalf("got %d tid samples, want %d", len(tids), submitters*perSubmitter)
	}
	first := tids[0]
	for i, tid := range tids {
		if tid != first {
			t.Fatalf("tid drift at sample %d: got %d, want %d (worker not pinned)", i, tid, first)
		}
	}
}

// TestCGoExecutor_SubmitReturnsValue checks SubmitValue surfaces fn's
// (value, error) tuple unchanged.
func TestCGoExecutor_SubmitReturnsValue(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	v, err := e.SubmitValue(context.Background(), func() (any, error) {
		return 42, nil
	})
	if err != nil {
		t.Fatalf("SubmitValue err: %v", err)
	}
	if iv, ok := v.(int); !ok || iv != 42 {
		t.Fatalf("SubmitValue value: got %v, want 42", v)
	}

	sentinel := errors.New("sentinel")
	_, err = e.SubmitValue(context.Background(), func() (any, error) {
		return nil, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("SubmitValue err: got %v, want sentinel", err)
	}
}

// TestCGoExecutor_CtxCancelBeforeRun verifies a ctx cancelled before its
// Submit dispatches returns ctx.Err() promptly.
func TestCGoExecutor_CtxCancelBeforeRun(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	// Park the worker so the next submit cannot be dispatched.
	park := make(chan struct{})
	released := make(chan struct{})
	go func() {
		_ = e.Submit(context.Background(), func() error {
			close(released)
			<-park
			return nil
		})
	}()
	<-released

	// Fill the work buffer deterministically (same package: no need to race
	// goroutines against a sleep) so the next Submit cannot enqueue.
	saturateWork(t, e)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := e.Submit(ctx, func() error {
		t.Errorf("fn must not run when ctx is already cancelled")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Submit err: got %v, want context.Canceled", err)
	}

	close(park)
}

// saturateWork fills the executor's buffered work channel while the worker is
// parked. The dummy items run (as no-ops) once the worker resumes; their
// buffered-1 result channels mean the worker never blocks publishing results.
func saturateWork(t *testing.T, e *CGoExecutor) {
	t.Helper()
	for range cgoExecutorWorkChanCap {
		e.work <- cgoWorkItem{
			fn:       func() (any, error) { return nil, nil },
			resultCh: make(chan cgoWorkItemResult, 1),
		}
	}
}

// TestCGoExecutor_CtxCancelDuringInFlightFn verifies a ctx cancelled while
// its own fn is running returns ctx.Err() to the submitter; fn finishes in
// the background and its result is dropped (but logged via the buffered
// resultCh — no goroutine leak).
func TestCGoExecutor_CtxCancelDuringInFlightFn(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})

	submitErr := make(chan error, 1)
	go func() {
		submitErr <- e.Submit(ctx, func() error {
			close(started)
			<-release
			close(finished)
			return nil
		})
	}()

	<-started
	cancel()

	select {
	case err := <-submitErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Submit err: got %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Submit did not return after ctx cancel while fn was running")
	}

	close(release)
	<-finished
}

// TestCGoExecutor_CtxCancelWhileQueued verifies that a ctx cancelled while
// the Submit is blocked on enqueue (work channel full) unblocks with
// ctx.Err() and the fn never runs.
func TestCGoExecutor_CtxCancelWhileQueued(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	// Park the worker so nothing dispatches until we say so.
	park := make(chan struct{})
	parked := make(chan struct{})
	go func() {
		_ = e.Submit(context.Background(), func() error {
			close(parked)
			<-park
			return nil
		})
	}()
	<-parked

	// Fill the work-channel buffer deterministically so Submit cannot enqueue
	// until the worker resumes.
	saturateWork(t, e)

	ctx, cancel := context.WithCancel(context.Background())
	var ran atomic.Bool
	submitErr := make(chan error, 1)
	go func() {
		submitErr <- e.Submit(ctx, func() error {
			ran.Store(true)
			return nil
		})
	}()
	// Once cancelled, Submit's select has only ctx.Done ready (work is full),
	// regardless of whether the goroutine reached the select before cancel.
	cancel()

	select {
	case err := <-submitErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Submit err: got %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Submit did not return after ctx cancel while queued")
	}
	if ran.Load() {
		t.Fatal("fn ran despite ctx cancel before dispatch")
	}

	close(park)
}

// TestCGoExecutor_StopDrainsPending verifies pending submits unblock with
// ErrExecutorStopped when the executor stops.
func TestCGoExecutor_StopDrainsPending(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	park := make(chan struct{})
	parked := make(chan struct{})
	go func() {
		_ = e.Submit(context.Background(), func() error {
			close(parked)
			<-park
			return nil
		})
	}()
	<-parked

	// Fill the channel buffer deterministically so subsequent submits block
	// on the send (or observe Stop once it closes the stopping channel).
	saturateWork(t, e)

	results := make(chan error, 4)
	for range 4 {
		go func() {
			results <- e.Submit(context.Background(), func() error { return nil })
		}()
	}

	close(park) // let the in-flight fn finish so Stop can join

	stopErr := make(chan error, 1)
	go func() { stopErr <- e.Stop() }()

	if err := <-stopErr; err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// At least some queued submits should have observed ErrExecutorStopped.
	// We accept either ErrExecutorStopped or nil (race: the fn dispatched
	// before stop) — the invariant is that no Submit hangs forever.
	deadline := time.After(2 * time.Second)
	for range 4 {
		select {
		case err := <-results:
			if err != nil && !errors.Is(err, ErrExecutorStopped) {
				t.Fatalf("Submit err: got %v, want nil or ErrExecutorStopped", err)
			}
		case <-deadline:
			t.Fatal("Submit did not unblock after Stop")
		}
	}
}

// TestCGoExecutor_StopIdempotent verifies Stop can be called repeatedly.
func TestCGoExecutor_StopIdempotent(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop1: %v", err)
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop2: %v", err)
	}
}

// TestCGoExecutor_SubmitBeforeStart returns ErrExecutorNotStarted.
func TestCGoExecutor_SubmitBeforeStart(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Submit(context.Background(), func() error { return nil }); !errors.Is(err, ErrExecutorNotStarted) {
		t.Fatalf("Submit err: got %v, want ErrExecutorNotStarted", err)
	}
}

// TestCGoExecutor_SubmitAfterStop returns ErrExecutorStopped.
func TestCGoExecutor_SubmitAfterStop(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := e.Submit(context.Background(), func() error { return nil }); !errors.Is(err, ErrExecutorStopped) {
		t.Fatalf("Submit err: got %v, want ErrExecutorStopped", err)
	}
}

// TestCGoExecutor_StressRaceClean is a high-iteration race-test harness
// (run with -race). It exercises Start/Submit/Stop concurrently.
func TestCGoExecutor_StressRaceClean(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test; -short")
	}
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	const N = 10000
	var counter atomic.Int64
	var wg sync.WaitGroup
	wg.Add(N)
	for range N {
		go func() {
			defer wg.Done()
			_ = e.Submit(context.Background(), func() error {
				counter.Add(1)
				return nil
			})
		}()
	}
	wg.Wait()
	if got := counter.Load(); got != N {
		t.Fatalf("counter: got %d, want %d", got, N)
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
