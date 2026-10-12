// Package safego contains the panic-containment helpers used at every
// goroutine boundary of the daemon. A panic in one session, worker or sink
// writer must degrade only that actor; it must never take the process down.
package safego

import (
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
)

var panics atomic.Uint64

// Panics returns the number of panics contained so far in this process.
func Panics() uint64 { return panics.Load() }

// Recover contains a panic. It must be deferred directly:
//
//	defer safego.Recover(log, "session.run", func(v any) { ... })
//
// The panic value and the stack of the panicking goroutine are logged at ERROR
// level. onPanic (optional) runs afterwards, itself protected, so callers can
// convert the failure into an error for the affected request or session.
func Recover(log *slog.Logger, where string, onPanic func(v any)) {
	v := recover()
	if v == nil {
		return
	}
	Report(log, where, v)
	if onPanic == nil {
		return
	}
	defer func() {
		if v2 := recover(); v2 != nil {
			Report(log, where+" (panic handler)", v2)
		}
	}()
	onPanic(v)
}

// Report counts and logs an already recovered panic value together with the
// current stack. Call it from the deferred function that did the recover(),
// so the stack still shows the panicking frames.
func Report(log *slog.Logger, where string, v any) {
	panics.Add(1)
	if log == nil {
		log = slog.Default()
	}
	log.Error("panic contained",
		slog.String("where", where),
		slog.String("panic", fmt.Sprint(v)),
		slog.String("stack", string(debug.Stack())))
}

// Go runs fn on a new goroutine with panic containment.
func Go(log *slog.Logger, where string, fn func()) {
	go func() {
		defer Recover(log, where, nil)
		fn()
	}()
}
