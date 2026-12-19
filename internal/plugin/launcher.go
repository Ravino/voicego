package enginehost

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
)

// errLauncherClosed is returned when a start task is submitted after the
// supervisor has stopped its launcher thread.
var errLauncherClosed = errors.New("enginehost: process launcher closed")

// procLauncher is the supervisor-owned, pinned OS thread that starts every
// engine subprocess. Linux delivers PR_SET_PDEATHSIG when the THREAD that
// created the child terminates, so locking one long-lived goroutine to an OS
// thread and executing every cmd.Start() there ensures a child's death signal
// stays armed for the supervisor's lifetime. One locked thread for all engines
// (not one per engine).
type procLauncher struct {
	tasks chan func()
	stop  chan struct{}
	done  chan struct{}

	closeOnce sync.Once
}

func newProcLauncher() *procLauncher {
	l := &procLauncher{
		tasks: make(chan func()),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	// Goroutine/thread: the pinned launcher. Owner: Supervisor (created in
	// New, closed at the end of Shutdown). Stop: close(stop); the loop exits
	// when no task is running and close() joins done.
	go l.loop()
	return l
}

func (l *procLauncher) loop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(l.done)
	for {
		select {
		case fn := <-l.tasks:
			fn()
		case <-l.stop:
			return
		}
	}
}

// run executes fn on the pinned launcher thread and waits for it to complete.
// Before the task is handed to the launcher it honours ctx/stop; once submitted
// the task always runs to completion and run does not return early while fn is
// still executing (cmd.Start cannot be half-undone safely, and abandoning it
// would let a child start unseen after Shutdown returned).
func (l *procLauncher) run(ctx context.Context, fn func()) error {
	if l == nil {
		fn()
		return nil
	}
	select {
	case <-l.stop:
		return errLauncherClosed
	default:
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type outcome struct{ err error }
	res := make(chan outcome, 1)
	task := func() {
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("launcher task panic: %v", r)
				}
			}()
			fn()
		}()
		res <- outcome{err: err}
	}
	select {
	case l.tasks <- task:
	case <-ctx.Done():
		return ctx.Err()
	case <-l.stop:
		return errLauncherClosed
	}
	// Submitted: wait for completion unconditionally. stop only rejects new
	// submissions.
	return (<-res).err
}

// close stops the launcher thread and waits for it to exit. Idempotent.
func (l *procLauncher) close() {
	_ = l.closeContext(context.Background())
}

// closeContext stops the launcher thread and waits for it to exit, bounded by
// ctx. A launcher task already executing on the pinned thread cannot be
// interrupted, so when ctx expires closeContext returns ctx.Err() and leaves
// the thread to exit once that task finishes.
func (l *procLauncher) closeContext(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.requestStop()
	if ctx == nil {
		<-l.done
		return nil
	}
	select {
	case <-l.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// requestStop closes the stop channel without waiting for the launcher thread
// to exit. Used on the shutdown-timeout path so Shutdown never blocks past its
// own deadline.
func (l *procLauncher) requestStop() {
	if l == nil {
		return
	}
	l.closeOnce.Do(func() {
		close(l.stop)
	})
}
