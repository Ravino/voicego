package engine

import (
	"context"
	"errors"
	"strings"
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

// --- v1.3 CGoExecutor contract tests (ADR-0014 §2.4) ----------------------

func TestCGoExecutor_DoubleStartErrors(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	err := e.Start()
	if !errors.Is(err, ErrExecutorStopped) {
		t.Fatalf("second Start err = %v, want errors.Is(ErrExecutorStopped)", err)
	}
	// The executor remains usable after the rejected second Start.
	v, err := e.SubmitValue(context.Background(), func() (any, error) { return "ok", nil })
	if err != nil || v != "ok" {
		t.Fatalf("SubmitValue after double Start = (%v, %v), want (ok, nil)", v, err)
	}

	if err := e.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := e.Start(); !errors.Is(err, ErrExecutorStopped) {
		t.Fatalf("Start after Stop err = %v, want errors.Is(ErrExecutorStopped)", err)
	}
}

func TestCGoExecutor_PanicRecoverySameThread(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = e.Stop() })

	var tidBefore, tidAfter int
	_, err := e.SubmitValue(context.Background(), func() (any, error) {
		tidBefore = syscall.Gettid()
		panic("boom value")
	})
	if err == nil || !strings.Contains(err.Error(), "cgo executor: panic: boom value") {
		t.Fatalf("SubmitValue panic err = %v, want cgo executor panic error", err)
	}
	v, err := e.SubmitValue(context.Background(), func() (any, error) {
		tidAfter = syscall.Gettid()
		return 7, nil
	})
	if err != nil || v != 7 {
		t.Fatalf("post-panic SubmitValue = (%v, %v), want (7, nil)", v, err)
	}
	if tidAfter != tidBefore {
		t.Fatalf("worker thread drifted after panic: before=%d after=%d", tidBefore, tidAfter)
	}

	// Submit maps panics to a non-nil error too and keeps the worker alive.
	err = e.Submit(context.Background(), func() error {
		if got := syscall.Gettid(); got != tidBefore {
			t.Errorf("Submit panic fn ran on tid %d, want %d", got, tidBefore)
		}
		panic(errors.New("submit boom"))
	})
	if err == nil || !strings.Contains(err.Error(), "cgo executor: panic: submit boom") {
		t.Fatalf("Submit panic err = %v, want cgo executor panic error", err)
	}
	if err := e.Submit(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("Submit after panic: %v", err)
	}

	// Panic text is bounded.
	_, err = e.SubmitValue(context.Background(), func() (any, error) {
		panic(strings.Repeat("x", 8*1024))
	})
	if err == nil {
		t.Fatal("oversized panic returned nil error")
	}
	maxLen := len("cgo executor: panic: ") + maxCGoPanicMessageBytes + len("...")
	if len(err.Error()) > maxLen {
		t.Fatalf("panic error length = %d, want <= %d", len(err.Error()), maxLen)
	}
}

func TestCGoExecutor_PanicDuringStopDrain(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	park := make(chan struct{})
	parked := make(chan struct{})
	inFlightDone := make(chan error, 1)
	go func() {
		inFlightDone <- e.Submit(context.Background(), func() error {
			close(parked)
			<-park
			return nil
		})
	}()
	<-parked

	resultCh := make(chan cgoWorkItemResult, 1)
	e.work <- cgoWorkItem{
		fn:       func() (any, error) { panic("drain boom") },
		resultCh: resultCh,
		claim:    &cgoWorkItemClaim{},
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- e.Stop() }()
	deadline := time.Now().Add(time.Second)
	for {
		e.mu.Lock()
		stopped := e.stopped
		e.mu.Unlock()
		if stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Stop did not mark the executor stopped")
		}
		time.Sleep(time.Millisecond)
	}

	close(park)
	select {
	case err := <-inFlightDone:
		if err != nil {
			t.Fatalf("in-flight Submit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Submit did not return")
	}
	select {
	case res := <-resultCh:
		if res.err == nil || !strings.Contains(res.err.Error(), "cgo executor: panic: drain boom") {
			t.Fatalf("stop-drain panic result = %v, want cgo executor panic error", res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop-drain item did not receive a result")
	}
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return")
	}
}

func waitWorkLen(t *testing.T, e *CGoExecutor, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if len(e.work) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("work channel len = %d, want %d", len(e.work), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCGoExecutor_StopContextTimeoutAbandonsQueue(t *testing.T) {
	e := NewCGoExecutor()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	release := make(chan struct{})
	started := make(chan struct{})
	hungDone := make(chan error, 1)
	go func() {
		hungDone <- e.Submit(context.Background(), func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	var queuedRan atomic.Bool
	queuedDone := make(chan error, 1)
	go func() {
		queuedDone <- e.Submit(context.Background(), func() error {
			queuedRan.Store(true)
			return nil
		})
	}()
	waitWorkLen(t, e, 1)

	// Fill the remaining buffer so a further Submit blocks on enqueue.
	var fillerChs []chan cgoWorkItemResult
	for range cgoExecutorWorkChanCap - 1 {
		ch := make(chan cgoWorkItemResult, 1)
		fillerChs = append(fillerChs, ch)
		e.work <- cgoWorkItem{
			fn:       func() (any, error) { return nil, nil },
			resultCh: ch,
		}
	}
	waitWorkLen(t, e, cgoExecutorWorkChanCap)

	blockedDone := make(chan error, 1)
	go func() {
		blockedDone <- e.Submit(context.Background(), func() error {
			t.Error("blocked submitter's fn must never run")
			return nil
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := e.StopContext(ctx)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrExecutorStopTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StopContext timeout err = %v, want wrapping ErrExecutorStopTimeout and context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("StopContext took %v, want prompt bounded return", elapsed)
	}

	select {
	case qerr := <-queuedDone:
		if !errors.Is(qerr, ErrExecutorStopped) {
			t.Fatalf("queued Submit err = %v, want ErrExecutorStopped", qerr)
		}
	case <-time.After(time.Second):
		t.Fatal("queued Submit did not unblock after abandonment")
	}
	if queuedRan.Load() {
		t.Fatal("queued fn ran despite StopContext abandonment")
	}
	select {
	case berr := <-blockedDone:
		if !errors.Is(berr, ErrExecutorStopped) {
			t.Fatalf("blocked Submit err = %v, want ErrExecutorStopped", berr)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked Submit did not unblock after StopContext")
	}
	// Buffered items abandoned by StopContext receive ErrExecutorStopped on
	// their result channels promptly, without waiting for the hung fn.
	for i, ch := range fillerChs {
		select {
		case res := <-ch:
			if !errors.Is(res.err, ErrExecutorStopped) {
				t.Fatalf("filler[%d] result err = %v, want ErrExecutorStopped", i, res.err)
			}
		case <-time.After(time.Second):
			t.Fatalf("filler[%d] did not receive ErrExecutorStopped after abandonment", i)
		}
	}

	// A repeated StopContext while still hung is also bounded/idempotent.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if err := e.StopContext(ctx2); !errors.Is(err, ErrExecutorStopTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second StopContext err = %v, want timeout wrapping", err)
	}

	// Unblocking the in-flight fn lets the worker finish and a retry Stop
	// return nil once the worker exits.
	close(release)
	select {
	case herr := <-hungDone:
		if herr != nil {
			t.Fatalf("in-flight Submit after release: %v", herr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Submit did not return after fn released")
	}
	if err := e.Stop(); err != nil {
		t.Fatalf("retry Stop after worker exit = %v, want nil", err)
	}
}

func TestCGoExecutor_ConfiguredStopTimeoutAndNeverStarted(t *testing.T) {
	t.Run("configured timeout bounds Stop", func(t *testing.T) {
		e := NewCGoExecutorWithStopTimeout(20 * time.Millisecond)
		if err := e.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		release := make(chan struct{})
		started := make(chan struct{})
		submitDone := make(chan error, 1)
		go func() {
			submitDone <- e.Submit(context.Background(), func() error {
				close(started)
				<-release
				return nil
			})
		}()
		<-started
		start := time.Now()
		err := e.Stop()
		elapsed := time.Since(start)
		if !errors.Is(err, ErrExecutorStopTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop err = %v, want timeout wrapping ErrExecutorStopTimeout + DeadlineExceeded", err)
		}
		if elapsed < 10*time.Millisecond || elapsed > time.Second {
			t.Fatalf("configured Stop elapsed = %v, want bounded around 20ms", elapsed)
		}
		close(release)
		select {
		case err := <-submitDone:
			if err != nil {
				t.Fatalf("in-flight Submit: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight Submit did not return")
		}
		if err := e.Stop(); err != nil {
			t.Fatalf("retry Stop: %v", err)
		}
	})

	t.Run("never started Stop and StopContext are nil", func(t *testing.T) {
		e := NewCGoExecutor()
		if err := e.Stop(); err != nil {
			t.Fatalf("Stop before Start: %v", err)
		}
		if err := e.Start(); !errors.Is(err, ErrExecutorStopped) {
			t.Fatalf("Start after Stop-before-Start = %v, want ErrExecutorStopped", err)
		}

		e2 := NewCGoExecutorWithStopTimeout(10 * time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := e2.StopContext(ctx); err != nil {
			t.Fatalf("StopContext before Start = %v, want nil", err)
		}
	})

	t.Run("normal StopContext drain is idempotent", func(t *testing.T) {
		e := NewCGoExecutor()
		if err := e.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := e.Submit(context.Background(), func() error { return nil }); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := e.StopContext(ctx); err != nil {
			t.Fatalf("StopContext: %v", err)
		}
		if err := e.StopContext(ctx); err != nil {
			t.Fatalf("second StopContext: %v", err)
		}
	})
}
