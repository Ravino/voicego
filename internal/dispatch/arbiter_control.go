package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"voicego/internal/safego"
	itypes "voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

func (a *outputArbiter) run() {
	defer close(a.done)
	defer safego.Recover(a.logger, "dispatch.sink_control", nil)
	for {
		// Hot path: with no open/close/wedge/health/device op armed the only
		// live event source is reqCh; receive directly instead of paying
		// selectgo's multi-channel lock/unlock on every lease request.
		if a.opening == nil && a.lateOpens == 0 && a.openTimer == nil &&
			a.closeTimer == nil && a.wedgeTimer == nil && a.healthTicker == nil &&
			a.curOp == nil && a.curCtxDone == nil && a.eventCh == nil {
			req := <-a.reqCh
			a.handleRequest(req)
			a.settle()
			if a.closed {
				return
			}
			continue
		}
		var openCh <-chan error
		if a.opening != nil {
			openCh = a.opening.resultCh
		}
		var openTimerC <-chan time.Time
		if a.openTimer != nil {
			openTimerC = a.openTimer.C
		}
		var closeTimerC <-chan time.Time
		if a.closeTimer != nil {
			closeTimerC = a.closeTimer.C
		}
		var wedgeC <-chan time.Time
		if a.wedgeTimer != nil {
			wedgeC = a.wedgeTimer.C
		}
		var healthC <-chan time.Time
		if a.healthTicker != nil {
			healthC = a.healthTicker.C
		}
		var lateCh <-chan lateOpenResult
		if a.lateOpens > 0 {
			lateCh = a.lateCh
		}
		var eventsC <-chan apisink.Event
		if a.eventCh != nil {
			eventsC = a.eventCh
		}
		select {
		case req := <-a.reqCh:
			a.handleRequest(req)
		case err := <-openCh:
			att := a.opening
			a.finishOpen(att, err)
		case res := <-lateCh:
			a.handleLateOpen(res)
		case <-openTimerC:
			a.handleOpenTimeout()
		case <-closeTimerC:
			a.handleCloseDeadline()
		case err := <-a.curDone:
			a.handleDeviceResult(err)
		case <-a.curCtxDone:
			a.handleOpCtxDone()
		case <-wedgeC:
			a.handleWedgeTimeout()
		case <-healthC:
			a.sampleUnderrunsLocked()
		case ev, ok := <-eventsC:
			if !ok {
				// Sink closed its event channel (or never had one): disable
				// the arm; a closed channel is not a device loss.
				a.eventCh = nil
			} else {
				a.handleDeviceEvent(ev)
			}
		}
		a.settle()
		if a.closed {
			return
		}
	}
}

func (a *outputArbiter) handleRequest(req arbRequest) {
	switch req.kind {
	case arbReqAcquire:
		a.handleAcquire(req)
	case arbReqAbandonAcquire:
		a.handleAbandonAcquire(req)
	case arbReqPrewarm:
		a.handlePrewarm(req)
	case arbReqAbandonPrewarm:
		a.handleAbandonPrewarm(req)
	case arbReqWrite:
		a.handleWrite(req)
	case arbReqDrain:
		a.handleDrain(req)
	case arbReqCancel:
		a.handleCancel(req)
	case arbReqPause:
		a.handlePause(req)
	case arbReqResume:
		a.handleResume(req)
	case arbReqRelease:
		a.handleRelease(req)
	case arbReqClose:
		a.handleClose(req)
	case arbReqWaiters:
		sendReply(req.reply, arbReply{count: len(a.waiters)})
	case arbReqPrewarmWaiters:
		a.prunePrewarmsLocked()
		sendReply(req.reply, arbReply{count: len(a.prewarms)})
	}
}

// handleDeviceEvent processes one asynchronous EventSource notification
// (device lost or reset) on the control goroutine. It marks the current handle
// broken, revokes the active lease (without a priority-preemption metric) and
// lets progressOnce close the handle and reopen a fresh one for queued waiters.
func (a *outputArbiter) handleDeviceEvent(ev apisink.Event) {
	switch ev.Kind {
	case apisink.EventDeviceLost, apisink.EventDeviceReset:
	case apisink.EventUnknown:
		if !a.unknownEventLog {
			a.unknownEventLog = true
			a.logger.Debug("dispatch: ignoring unknown sink event kind",
				slog.String("module", a.module), slog.Int("kind", int(ev.Kind)))
		}
		return
	default:
		if !a.unknownEventLog {
			a.unknownEventLog = true
			a.logger.Debug("dispatch: ignoring unknown sink event kind",
				slog.String("module", a.module), slog.Int("kind", int(ev.Kind)))
		}
		return
	}
	if a.closed || a.handle == nil || a.handleClosing {
		// Stale event from a handle already being closed/absent.
		a.eventCh = nil
		return
	}
	kind := "lost"
	if ev.Kind == apisink.EventDeviceReset {
		kind = "reset"
	}
	cause := fmt.Errorf("dispatch: sink device %s: %s", kind, ev.Reason)
	if ev.Kind == apisink.EventDeviceReset && ev.SampleRate > 0 {
		cause = fmt.Errorf("dispatch: sink device reset: %s (rate=%d)", ev.Reason, ev.SampleRate)
	}
	a.metrics.SinkDeviceLoss(a.module, kind)
	a.logger.Warn("dispatch: sink device event; will reopen on next use",
		slog.String("module", a.module),
		slog.String("kind", kind),
		slog.String("reason", ev.Reason),
		slog.Int("sample_rate", ev.SampleRate))
	a.markHandleBrokenLocked(cause)
	if a.active != nil && !a.active.terminalDone && !a.active.released {
		l := a.active
		l.revoked = true
		l.paused = false
		l.pauseApplied = false
		l.closePreempted()
		if l.cancel != nil {
			l.cancel()
		}
		a.rejectQueuedLeaseOps(l)
		if a.barrier == nil {
			a.barrier = l
		}
	}
	// Stop reading the doomed handle's channel; it is closed by the sink
	// during Close after the consumer (us) has stopped listening.
	a.eventCh = nil
}

func (a *outputArbiter) handleAcquire(req arbRequest) {
	w := req.waiter
	if a.closed || a.closing {
		sendReply(w.done, arbReply{err: ErrShutdown})
		return
	}
	if w.ctx.Err() != nil {
		sendReply(w.done, arbReply{err: w.ctx.Err()})
		return
	}
	if a.stuck {
		sendReply(w.done, arbReply{err: ErrSinkStuck})
		return
	}
	now := a.now()
	if a.handle != nil && !a.broken {
		if !formatCompatible(a.format, a.streamConfigurable, req.req.Format) {
			if !a.shouldDropPrewarmFor(req.req.Format) {
				sendReply(w.done, arbReply{err: formatMismatchError(a.module, a.format, a.streamConfigurable, req.req.Format)})
				return
			}
			if err := a.openBlockedError(now); err != nil {
				sendReply(w.done, arbReply{err: err})
				return
			}
			a.dropPrewarmedHandleLocked()
		} else if a.active != nil && !a.active.terminalDone && !a.active.revoked &&
			shouldPreempt(req.req.Priority, a.active.req.Priority) {
			a.initiatePreempt(a.active)
		}
	} else if a.opening == nil {
		if err := a.openBlockedError(now); err != nil {
			sendReply(w.done, arbReply{err: err})
			return
		}
	}
	w.seq = a.nextSeq
	w.admittedAt = now
	a.nextSeq++
	a.waiters = append(a.waiters, w)
}

func (a *outputArbiter) handleAbandonAcquire(req arbRequest) {
	w := req.waiter
	w.cancelled.Store(true)
	removed := false
	for i, q := range a.waiters {
		if q == w {
			a.waiters = append(a.waiters[:i], a.waiters[i+1:]...)
			removed = true
			break
		}
	}
	if !removed && w.lease != nil {
		l := w.lease
		w.lease = nil
		if l == a.active {
			l.revoked = true
			l.closePreempted()
			l.cancel()
			a.active = nil
			if a.barrier == nil {
				a.barrier = l
			}
		}
	}
	if w.abandonAck != nil {
		close(w.abandonAck)
	}
}

func (a *outputArbiter) handlePrewarm(req arbRequest) {
	pw := req.prewarm
	a.prunePrewarmsLocked()
	if a.closed || a.closing {
		a.replyPrewarm(pw, ErrShutdown)
		return
	}
	if a.stuck {
		a.replyPrewarm(pw, ErrSinkStuck)
		return
	}
	if pw.ctx.Err() != nil {
		sendErr(pw.done, pw.ctx.Err())
		return
	}
	now := a.now()
	if a.handle != nil && !a.broken {
		if !formatCompatible(a.format, a.streamConfigurable, req.format) {
			a.replyPrewarm(pw, formatMismatchError(a.module, a.format, a.streamConfigurable, req.format))
			return
		}
		// Reusing an already-open compatible handle is a successful explicit
		// prewarm call: count it so the outcome is visible.
		a.replyPrewarm(pw, nil)
		return
	}
	if a.handle == nil && a.opening == nil {
		if err := a.openBlockedError(now); err != nil {
			a.replyPrewarm(pw, err)
			return
		}
	}
	pw.seq = a.nextSeq
	pw.admittedAt = now
	a.nextSeq++
	a.prewarms = append(a.prewarms, pw)
}

func (a *outputArbiter) handleAbandonPrewarm(req arbRequest) {
	pw := req.prewarm
	if pw == nil {
		return
	}
	pw.cancelled.Store(true)
	for i, q := range a.prewarms {
		if q == pw {
			copy(a.prewarms[i:], a.prewarms[i+1:])
			a.prewarms[len(a.prewarms)-1] = nil
			a.prewarms = a.prewarms[:len(a.prewarms)-1]
			break
		}
	}
	if pw.abandonAck != nil {
		close(pw.abandonAck)
	}
}

func (a *outputArbiter) handleWrite(req arbRequest) {
	l := req.lease
	if l == nil || l.released || l.revoked || l != a.active || l.terminalDone {
		sendReply(req.reply, arbReply{err: context.Canceled})
		return
	}
	if l.paused {
		sendReply(req.reply, arbReply{err: errLeasePaused})
		return
	}
	if a.stuck {
		sendReply(req.reply, arbReply{err: ErrSinkStuck})
		return
	}
	if err := l.ctx.Err(); err != nil {
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if a.broken {
		err := a.brokenCause
		if err == nil {
			err = errors.New("dispatch: sink handle broken")
		}
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if a.handle == nil {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	op := a.allocDeviceOp()
	op.kind = execWrite
	op.handle = a.handle
	op.ctx = l.ctx
	op.chunk = req.chunk
	op.lease = l
	op.reply = req.reply
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) handleDrain(req arbRequest) {
	l := req.lease
	if l == nil || l.released || l.revoked || l != a.active || l.terminalDone {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	if l.paused {
		sendReply(req.reply, arbReply{err: errLeasePaused})
		return
	}
	if a.stuck {
		sendReply(req.reply, arbReply{err: ErrSinkStuck})
		return
	}
	if err := l.ctx.Err(); err != nil {
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if a.broken {
		err := a.brokenCause
		if err == nil {
			err = errors.New("dispatch: sink handle broken")
		}
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if a.handle == nil {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	op := a.allocDeviceOp()
	op.kind = execDrain
	op.handle = a.handle
	op.ctx = l.ctx
	op.lease = l
	op.reply = req.reply
	a.opQueue = append(a.opQueue, op)
}

// handlePause implements Lease.Pause on the control goroutine (ADR-0008 §2.5).
// A sink implementing PauseController gets an executor operation; any other
// sink takes the host fallback (lease held, no sink call, reply nil). The
// lease's paused flag is set immediately so a racing Write/Drain is rejected;
// on context cancellation/revocation it is cleared without marking the handle
// broken, while a genuine device error marks the handle broken.
func (a *outputArbiter) handlePause(req arbRequest) {
	l := req.lease
	if l == nil || l.released || l.revoked || l != a.active || l.terminalDone || l.cancelled {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	if l.paused {
		sendReply(req.reply, arbReply{err: nil})
		return
	}
	if a.stuck {
		sendReply(req.reply, arbReply{err: ErrSinkStuck})
		return
	}
	if err := l.ctx.Err(); err != nil {
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if a.broken {
		err := a.brokenCause
		if err == nil {
			err = errors.New("dispatch: sink handle broken")
		}
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if a.handle == nil {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	if _, ok := a.handle.(apisink.PauseController); !ok {
		// Host fallback: hold the lease, stop writing, no sink call.
		l.paused = true
		l.pauseApplied = false
		sendReply(req.reply, arbReply{err: nil})
		return
	}
	l.paused = true
	l.pauseApplied = false
	op := a.allocDeviceOp()
	op.kind = execPause
	op.handle = a.handle
	op.lease = l
	op.reply = req.reply
	setLeaseOpCtx(op, req.ctx, l)
	a.opQueue = append(a.opQueue, op)
}

// handleResume implements Lease.Resume (ADR-0008 §2.5). It validates the
// active lease, clears l.paused, and only reaches the sink when a sink-level
// pause was actually applied (host fallback resumes by clearing the flag).
func (a *outputArbiter) handleResume(req arbRequest) {
	l := req.lease
	if l == nil || l.released || l.revoked || l != a.active || l.terminalDone || l.cancelled {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	if !l.paused {
		sendReply(req.reply, arbReply{err: nil})
		return
	}
	if a.stuck {
		sendReply(req.reply, arbReply{err: ErrSinkStuck})
		return
	}
	if err := l.ctx.Err(); err != nil {
		l.paused = false
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if !l.pauseApplied {
		l.paused = false
		l.pauseApplied = false
		sendReply(req.reply, arbReply{err: nil})
		return
	}
	if a.broken {
		l.paused = false
		l.pauseApplied = false
		err := a.brokenCause
		if err == nil {
			err = errors.New("dispatch: sink handle broken")
		}
		sendReply(req.reply, arbReply{err: err})
		return
	}
	if a.handle == nil {
		l.paused = false
		l.pauseApplied = false
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	l.paused = false
	op := a.allocDeviceOp()
	op.kind = execResume
	op.handle = a.handle
	op.lease = l
	op.reply = req.reply
	setLeaseOpCtx(op, req.ctx, l)
	a.opQueue = append(a.opQueue, op)
}

// setLeaseOpCtx builds the executor context for a Pause/Resume op: it honours
// the caller context (fallback lease ctx) and also cancels when the lease ctx
// itself is cancelled (preemption/STOP/shutdown), so the device-op wedge timer
// observes both edges. Both are the same context on the worker path, in which
// case no child context is allocated.
func setLeaseOpCtx(op *deviceOp, caller context.Context, l *sinkLease) {
	base := caller
	if base == nil {
		base = l.ctx
	}
	if l.ctx == nil || base == l.ctx {
		op.ctx = base
		return
	}
	ctx, cancel := context.WithCancel(base)
	stopAfter := context.AfterFunc(l.ctx, cancel)
	op.ctx = ctx
	op.ctxCancel = func() {
		if stopAfter != nil {
			stopAfter()
		}
		cancel()
	}
}

func (a *outputArbiter) handleCancel(req arbRequest) {
	l := req.lease
	if l == nil {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	if l.cancelled || l.revoked || l.cancelStarted {
		// Cancel is idempotent: once an explicit Cancel has been accepted (or
		// the lease was revoked/cleared by a residual Cancel), duplicates
		// return success without queueing a second sink Cancel. In particular
		// a racing or wedged first Cancel must not double the terminal call or
		// its teardown budget.
		l.paused = false
		l.pauseApplied = false
		sendReply(req.reply, arbReply{err: nil})
		return
	}
	if a.stuck {
		sendReply(req.reply, arbReply{err: ErrSinkStuck})
		return
	}
	if l.released || l != a.active {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	// Cancel is always accepted while paused and clears the lease's pause
	// state; the execCancel op is queued in FIFO order after any in-flight
	// Pause, so the sink's Cancel clears its paused state too.
	l.paused = false
	l.pauseApplied = false
	if a.handle == nil {
		sendReply(req.reply, arbReply{err: nil})
		return
	}
	ctx := req.ctx
	var cancel context.CancelFunc
	if ctx == nil {
		ctx, cancel = context.WithTimeout(context.Background(), residualCancelTimeout)
	}
	l.cancelStarted = true
	l.terminalDone = true
	op := a.allocDeviceOp()
	op.kind = execCancel
	op.handle = a.handle
	op.ctx = ctx
	op.lease = l
	op.reply = req.reply
	op.ctxCancel = cancel
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) handleRelease(req arbRequest) {
	l := req.lease
	if l == nil {
		return
	}
	// Sample optional device health off the hot Write path on lease release.
	a.sampleUnderrunsLocked()
	l.released = true
	l.paused = false
	l.pauseApplied = false
	if l.revoked {
		return
	}
	if a.active != l {
		return
	}
	a.active = nil
	if l.writeAttempted && !l.terminalDone && !l.cancelled {
		a.barrier = l
		return
	}
	if a.broken {
		a.scheduleHandleClose()
	}
}

func (a *outputArbiter) handleClose(req arbRequest) {
	a.closeWaiters = append(a.closeWaiters, req.closeCh)
	a.closing = true
	if len(a.waiters) > 0 {
		for _, w := range a.waiters {
			sendReply(w.done, arbReply{err: ErrShutdown})
		}
		a.waiters = nil
	}
	a.settlePrewarms(ErrShutdown)
}

func (a *outputArbiter) handleOpCtxDone() {
	a.curCtxDone = nil
	if a.curOp == nil || a.wedgeArmed {
		return
	}
	a.wedgeArmed = true
	if a.wedgeTimer == nil {
		a.wedgeTimer = time.NewTimer(a.teardownBudget)
	}
}

func (a *outputArbiter) handleWedgeTimeout() {
	if a.wedgeTimer != nil {
		a.wedgeTimer = nil
	}
	if a.curOp == nil {
		return
	}
	a.wedgeArmed = false
	if a.curOp != nil && a.curOp.lease != nil &&
		(a.curOp.kind == execPause || a.curOp.kind == execResume) {
		a.curOp.lease.paused = false
		a.curOp.lease.pauseApplied = false
	}
	if !a.stuck {
		a.stuck = true
		a.opStuck = true
		a.logger.Error("dispatch: sink operation ignored cancellation; module marked stuck",
			slog.String("module", a.module),
			slog.Duration("teardown_budget", a.teardownBudget))
		a.metrics.SinkStuck()
	}
	// Unblock the in-flight op's caller (if any) and discard queued ops: the
	// executor cannot run them until the stuck call returns (or never), and
	// every caller should fail fast with ErrSinkStuck instead of blocking on
	// STOP/root-context cancellation or Shutdown.
	if a.curOp != nil && a.curOp.reply != nil &&
		atomic.CompareAndSwapInt32(&a.curOp.replied, 0, 1) {
		sendReply(a.curOp.reply, arbReply{err: ErrSinkStuck})
	}
	for _, op := range a.opQueue {
		if op.reply != nil && atomic.CompareAndSwapInt32(&op.replied, 0, 1) {
			sendReply(op.reply, arbReply{err: ErrSinkStuck})
		}
		if op.lease != nil && (op.kind == execPause || op.kind == execResume) {
			op.lease.paused = false
			op.lease.pauseApplied = false
		}
		if op.kind == execClose && op.onClose != nil {
			// The executor is wedged; this queued discarded-close can no
			// longer run. Surface the failure to its logger callback instead
			// of dropping it silently.
			op.onClose(ErrSinkStuck)
		}
		if op.ctxCancel != nil {
			op.ctxCancel()
		}
		if op.lease != nil && op.internal {
			op.lease.cancelled = true
			op.lease.terminalDone = true
			op.lease.cancelQueued = false
		}
		a.releaseDeviceOp(op)
	}
	a.opQueue = a.opQueue[:0]
	for _, w := range a.waiters {
		sendReply(w.done, arbReply{err: ErrSinkStuck})
	}
	a.waiters = nil
	a.settlePrewarms(ErrSinkStuck)
}

func (a *outputArbiter) handleDeviceResult(err error) {
	op := a.curOp
	if op == nil {
		return
	}
	if a.wedgeTimer != nil {
		stopTimer(a.wedgeTimer)
		a.wedgeTimer = nil
	}
	a.wedgeArmed = false
	a.curDone = nil
	a.curCtxDone = nil
	wasStuck := a.opStuck
	if wasStuck {
		a.opStuck = false
		a.stuck = false
		if op.kind == execClose {
			// Close has no handle left to invalidate; its completion simply
			// releases the executor and clears handleClosing via onClose.
			a.logger.Info("dispatch: stuck sink close returned; module recovered", slog.String("module", a.module))
		} else {
			if err == nil {
				err = context.Canceled
			}
			a.markHandleBrokenLocked(ErrSinkStuck)
			a.logger.Info("dispatch: stuck sink operation returned; module recovered", slog.String("module", a.module))
		}
	}
	a.completeDeviceOp(op, err)
}

func (a *outputArbiter) completeDeviceOp(op *deviceOp, err error) {
	a.curOp = nil
	if op.ctxCancel != nil {
		op.ctxCancel()
	}
	replyIfUnanswered := func() {
		if op.reply != nil && atomic.CompareAndSwapInt32(&op.replied, 0, 1) {
			sendReply(op.reply, arbReply{err: err})
		}
	}
	switch op.kind {
	case execWrite:
		if l := op.lease; l != nil {
			if err == nil {
				l.wrote.Store(true)
			} else if !isCtxCancel(err) {
				// A real device error invalidates the handle even when the
				// lease was revoked (preempted): revocation says nothing about
				// device health.
				a.markHandleBrokenLocked(err)
			}
		}
		replyIfUnanswered()
	case execDrain:
		if l := op.lease; l != nil {
			l.terminalDone = true
			if err != nil && !isCtxCancel(err) {
				a.markHandleBrokenLocked(err)
			}
		}
		replyIfUnanswered()
	case execCancel:
		if l := op.lease; l != nil {
			l.terminalDone = true
			l.cancelled = true
			l.paused = false
			l.pauseApplied = false
			if op.internal {
				l.cancelQueued = false
				a.metrics.SinkResidualCancel()
			}
			if err != nil {
				a.markHandleBrokenLocked(err)
			}
		}
		replyIfUnanswered()
	case execPause:
		if l := op.lease; l != nil {
			if err == nil && !l.revoked && !l.cancelled {
				l.paused = true
				l.pauseApplied = true
			} else {
				l.paused = false
				l.pauseApplied = false
				if err == nil {
					err = context.Canceled
				}
				if !isCtxCancel(err) && !l.revoked && !l.cancelled {
					a.markHandleBrokenLocked(err)
				}
			}
		}
		replyIfUnanswered()
	case execResume:
		if l := op.lease; l != nil {
			l.pauseApplied = false
			if err != nil && !isCtxCancel(err) && !l.revoked && !l.cancelled {
				a.markHandleBrokenLocked(err)
			}
		}
		replyIfUnanswered()
	case execClose:
		if op.onClose != nil {
			op.onClose(err)
		}
	}
	a.releaseDeviceOp(op)
}

func isCtxCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (a *outputArbiter) pumpDeviceOps() {
	for a.curOp == nil && len(a.opQueue) > 0 {
		op := a.popQueuedDeviceOp()
		if op.lease != nil && !op.internal {
			terminalConflict := op.lease.terminalDone && op.kind != execCancel
			// An explicit Cancel accepted by handleCancel must still reach the
			// device even if Release raced the queue: it is the lease's single
			// terminal call and may carry the only clear of a sink pause.
			releaseConflict := op.lease.released && op.kind != execCancel
			if op.lease.revoked || releaseConflict || terminalConflict {
				err := context.Canceled
				if !op.lease.revoked {
					err = errLeaseInvalid
				}
				if op.lease.paused && (op.kind == execPause || op.kind == execResume) {
					op.lease.paused = false
					op.lease.pauseApplied = false
				}
				if op.reply != nil && atomic.CompareAndSwapInt32(&op.replied, 0, 1) {
					sendReply(op.reply, arbReply{err: err})
				}
				if op.ctxCancel != nil {
					op.ctxCancel()
				}
				a.releaseDeviceOp(op)
				continue
			}
			if (op.kind == execWrite || op.kind == execDrain || op.kind == execPause || op.kind == execResume) &&
				op.ctx != nil && op.ctx.Err() != nil {
				if op.kind == execPause || op.kind == execResume {
					op.lease.paused = false
					op.lease.pauseApplied = false
				}
				if op.reply != nil && atomic.CompareAndSwapInt32(&op.replied, 0, 1) {
					sendReply(op.reply, arbReply{err: op.ctx.Err()})
				}
				if op.ctxCancel != nil {
					op.ctxCancel()
				}
				a.releaseDeviceOp(op)
				continue
			}
		}
		if op.lease != nil && op.kind == execWrite {
			op.lease.writeAttempted = true
		}
		a.curOp = op
		done := a.execResult
		a.curDone = done
		if op.kind == execClose {
			// Close() takes no context; bound it with the same teardown budget
			// as a wedged device op so a hung backend Close marks the module
			// stuck instead of blocking the control loop's wedge detection.
			a.curCtxDone = nil
			a.wedgeArmed = true
			if a.wedgeTimer == nil {
				a.wedgeTimer = time.NewTimer(a.teardownBudget)
			}
		} else if op.ctx != nil {
			a.curCtxDone = op.ctx.Done()
		} else {
			a.curCtxDone = nil
		}
		a.execCh <- execCmd{kind: op.kind, handle: op.handle, ctx: op.ctx, chunk: op.chunk, done: done, op: op}
		return
	}
}

func (a *outputArbiter) opReferencesLease(l *sinkLease) bool {
	if a.curOp != nil && a.curOp.lease == l {
		return true
	}
	for _, op := range a.opQueue {
		if op.lease == l {
			return true
		}
	}
	return false
}

func (a *outputArbiter) advanceBarrier() bool {
	l := a.barrier
	if l == nil {
		return false
	}
	if l.cancelQueued || a.opReferencesLease(l) {
		return false
	}
	if l.writeAttempted && !l.cancelled && !l.terminalDone {
		l.cancelQueued = true
		a.queueResidualCancel(l)
		return true
	}
	if a.active == l {
		a.active = nil
	}
	a.barrier = nil
	return true
}

func (a *outputArbiter) queueResidualCancel(l *sinkLease) {
	l.paused = false
	l.pauseApplied = false
	h := a.handle
	if h == nil || a.broken {
		// Device already gone/broken: never call into the dead backend; let
		// the barrier clear and the reopen path proceed.
		l.cancelled = true
		l.terminalDone = true
		l.cancelQueued = false
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), residualCancelTimeout)
	op := a.allocDeviceOp()
	op.kind = execCancel
	op.handle = h
	op.ctx = ctx
	op.lease = l
	op.internal = true
	op.ctxCancel = cancel
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) rejectQueuedLeaseOps(l *sinkLease) {
	if len(a.opQueue) == 0 {
		return
	}
	kept := a.opQueue[:0]
	for _, op := range a.opQueue {
		if op.lease == l && !op.internal &&
			(op.kind == execWrite || op.kind == execDrain || op.kind == execPause || op.kind == execResume) {
			if op.ctxCancel != nil {
				op.ctxCancel()
			}
			if op.reply != nil && atomic.CompareAndSwapInt32(&op.replied, 0, 1) {
				sendReply(op.reply, arbReply{err: context.Canceled})
			}
			a.releaseDeviceOp(op)
			continue
		}
		kept = append(kept, op)
	}
	for i := len(kept); i < len(a.opQueue); i++ {
		a.opQueue[i] = nil
	}
	a.opQueue = kept
}

func (a *outputArbiter) initiatePreempt(l *sinkLease) {
	if l == nil || l.revoked || l.terminalDone || l.released {
		return
	}
	l.revoked = true
	l.paused = false
	l.pauseApplied = false
	l.closePreempted()
	l.cancel()
	a.metrics.PreemptionActive()
	a.rejectQueuedLeaseOps(l)
	if a.barrier == nil {
		a.barrier = l
	} else if a.barrier != l {
		// Already draining another lease; the active stays until its barrier
		// clears, so put this lease behind it only if it is the active one.
		if a.active == l {
			a.barrier = l
		}
	}
}

func (a *outputArbiter) settle() {
	a.prunePrewarmsLocked()
	for i := 0; i < 64; i++ {
		if a.closed {
			return
		}
		a.pumpDeviceOps()
		if !a.progressOnce() {
			return
		}
	}
}

func (a *outputArbiter) progressOnce() bool {
	if a.advanceBarrier() {
		return true
	}
	if a.barrier != nil {
		return false
	}
	if a.active != nil {
		return false
	}
	if a.closing {
		if a.opening != nil || a.curOp != nil || len(a.opQueue) > 0 || a.handleClosing {
			return false
		}
		if a.broken && a.handle != nil {
			a.scheduleHandleClose()
			return true
		}
		if a.handle != nil {
			a.scheduleHandleClose()
			return true
		}
		a.finalizeClose()
		return false
	}
	if a.stuck {
		return false
	}
	if a.broken && a.handle != nil {
		a.scheduleHandleClose()
		return true
	}
	if a.handle != nil && !a.broken {
		if a.grantNext() {
			return true
		}
		return false
	}
	if a.opening != nil {
		return false
	}
	if !a.hasWaitersOrPrewarms() {
		return false
	}
	if a.startOpenIfPossible() {
		return true
	}
	return false
}

func (a *outputArbiter) hasWaitersOrPrewarms() bool {
	a.prunePrewarmsLocked()
	return len(a.waiters) > 0 || len(a.prewarms) > 0
}

func (a *outputArbiter) grantNext() bool {
	now := a.now()
	kept := a.waiters[:0]
	for _, w := range a.waiters {
		if w.cancelled.Load() || w.ctx.Err() != nil {
			err := w.ctx.Err()
			if err == nil {
				err = context.Canceled
			}
			sendReply(w.done, arbReply{err: err})
			continue
		}
		kept = append(kept, w)
	}
	// Clear tail references for GC.
	for i := len(kept); i < len(a.waiters); i++ {
		a.waiters[i] = nil
	}
	a.waiters = kept
	if len(a.waiters) == 0 {
		return false
	}
	// An unused prewarmed handle that cannot serve a live waiter's channel
	// count/encoding is discarded; the waiter stays queued for a normal lazy
	// open at its own format (matching pre-prewarm behavior).
	if a.prewarmedUnused {
		for _, w := range a.waiters {
			if a.shouldDropPrewarmFor(w.req.Format) {
				a.dropPrewarmedHandleLocked()
				// Report progress so settle pumps the queued Close op.
				return true
			}
		}
	}
	kept = a.waiters[:0]
	for _, w := range a.waiters {
		if !formatCompatible(a.format, a.streamConfigurable, w.req.Format) {
			sendReply(w.done, arbReply{err: formatMismatchError(a.module, a.format, a.streamConfigurable, w.req.Format)})
			continue
		}
		kept = append(kept, w)
	}
	for i := len(kept); i < len(a.waiters); i++ {
		a.waiters[i] = nil
	}
	a.waiters = kept
	if len(a.waiters) == 0 {
		return false
	}
	best := 0
	bestEff := effectiveLane(a.waiters[0].req.Priority, a.waiters[0].admittedAt, now, a.agingStep)
	for i := 1; i < len(a.waiters); i++ {
		w := a.waiters[i]
		eff := effectiveLane(w.req.Priority, w.admittedAt, now, a.agingStep)
		if eff < bestEff || (eff == bestEff && w.seq < a.waiters[best].seq) {
			best = i
			bestEff = eff
		}
	}
	w := a.waiters[best]
	a.waiters = append(a.waiters[:best], a.waiters[best+1:]...)
	a.prewarmedUnused = false
	w.granted = true
	ctx := w.ctx
	cancel := w.req.cancel
	if cancel == nil {
		ctx, cancel = context.WithCancel(w.ctx)
	}
	l := &sinkLease{
		arb:       a,
		req:       w.req,
		ctx:       ctx,
		cancel:    cancel,
		preempted: make(chan struct{}),
	}
	w.lease = l
	a.active = l
	sendReply(w.done, arbReply{lease: l})
	return true
}

func (a *outputArbiter) openBlockedError(now time.Time) error {
	if a.stuck {
		return ErrSinkStuck
	}
	if a.lateOpens >= maxLateOpens || (a.lateOpens > 0 && now.Sub(a.lateAt) < a.lateGrace) {
		if a.lastErr != nil {
			return fmt.Errorf("%w (previous open attempt still pending)", a.lastErr)
		}
		return fmt.Errorf("dispatch: open sink %q: previous open attempt still pending", a.module)
	}
	if now.Before(a.nextTry) {
		wait := a.nextTry.Sub(now)
		if a.lastErr != nil {
			return fmt.Errorf("%w (next open attempt in %s)", a.lastErr, wait.Round(time.Millisecond))
		}
		return fmt.Errorf("dispatch: open sink %q: next open attempt in %s", a.module, wait.Round(time.Millisecond))
	}
	return nil
}

func (a *outputArbiter) startOpenIfPossible() bool {
	if a.curOp != nil {
		// A device op (notably a slow/hung Close) is still running on the
		// executor; opening another handle now would only produce leases
		// whose calls queue behind it. Wait for the op to finish.
		return false
	}
	now := a.now()
	if a.handleClosing && now.Before(a.closeDeadline) {
		if a.closeTimer == nil {
			a.closeTimer = time.NewTimer(a.closeDeadline.Sub(now))
		}
		return false
	}
	if err := a.openBlockedError(now); err != nil {
		a.failAllWaiters(err)
		return true
	}
	pcm, ok := a.nextOpenFormat()
	if !ok {
		return false
	}
	var plugin apisink.Plugin
	var err error
	if !a.used || a.factory == nil {
		a.used = true
		plugin = a.configed
	} else {
		plugin, err = a.factory(a.module)
		if err != nil {
			ferr := fmt.Errorf("dispatch: rebuild sink %q: %w", a.module, err)
			if !a.hasLiveWaiters() {
				// Prewarm-only rebuild failure must not arm lazy backoff.
				a.handlePrewarmOnlyOpenFailure(ferr, 0)
			} else {
				a.handleOpenFailure(ferr, 0)
			}
			return true
		}
	}
	cfg := a.cfg
	if cfg.Format.SampleRate <= 0 {
		cfg.Format = pcm
	}
	if cfg.Name == "" {
		cfg.Name = a.module
	}
	a.nextAttempt++
	att := &sinkOpenAttempt{
		id:      a.nextAttempt,
		plugin:  plugin,
		pcm:     pcm,
		openCfg: cfg,
		// With a factory configured, every instance is single-use: the first
		// configed instance (never reused because a.used is now true) and
		// every later factory instance may be closed after a failed Open.
		// Without a factory, configed is reused across attempts, so a failed
		// Open must leave it open for the retry.
		owned:       a.factory != nil,
		startedAt:   time.Now(),
		prewarmOnly: !a.hasLiveWaiters(),
		resultCh:    make(chan error, 1),
	}
	a.opening = att
	a.openTimer = time.NewTimer(a.openTimeout)
	timeout := a.openTimeout
	root := a.ctx
	a.logger.Debug("dispatch: sink open starting", slog.String("module", a.module), slog.Int("rate", cfg.Format.SampleRate))
	go func() {
		defer safego.Recover(a.logger, "dispatch.sink_open", func(v any) {
			att.resultCh <- fmt.Errorf("panic: %v", v)
		})
		openCtx, cancel := context.WithTimeout(root, timeout)
		defer cancel()
		att.resultCh <- plugin.Open(openCtx, cfg)
	}()
	return true
}

func (a *outputArbiter) nextOpenFormat() (apitypes.PCMFormat, bool) {
	a.prunePrewarmsLocked()
	// A live SPEAK waiter always outranks prewarm for open-format selection;
	// only fall back to a prewarm format when no live lease waiter exists.
	var bestSeq uint64 = ^uint64(0)
	var pcm apitypes.PCMFormat
	found := false
	for _, w := range a.waiters {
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
	for _, pw := range a.prewarms {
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

func (a *outputArbiter) hasLiveWaiters() bool {
	for _, w := range a.waiters {
		if !w.cancelled.Load() && w.ctx.Err() == nil {
			return true
		}
	}
	return false
}

// prunePrewarmsLocked drops cancelled or expired prewarm waiters so they do
// not keep the arbiter from settling or trigger an Open for a dead caller.
func (a *outputArbiter) prunePrewarmsLocked() {
	if len(a.prewarms) == 0 {
		return
	}
	kept := a.prewarms[:0]
	for _, pw := range a.prewarms {
		if pw.cancelled.Load() || pw.ctx.Err() != nil {
			err := pw.ctx.Err()
			if err == nil {
				err = context.Canceled
			}
			sendErr(pw.done, err)
			continue
		}
		kept = append(kept, pw)
	}
	for i := len(kept); i < len(a.prewarms); i++ {
		a.prewarms[i] = nil
	}
	a.prewarms = kept
}

// prewarmAborted reports an error that means the prewarm was stopped by
// shutdown/cancellation rather than by a real device/open/format outcome.
// Aborted prewarms return the error to the caller but are not recorded as
// result="fail" so a clean operational shutdown does not report a failure.
func prewarmAborted(err error) bool {
	return errors.Is(err, ErrShutdown) || errors.Is(err, context.Canceled)
}

// replyPrewarm finishes a prewarm request that was answered immediately
// (resolved without waiting for an Open) and records its outcome.
func (a *outputArbiter) replyPrewarm(pw *prewarmWaiter, err error) {
	if pw == nil {
		return
	}
	if pw.cancelled.Load() || pw.ctx.Err() != nil {
		sendErr(pw.done, err)
		return
	}
	if err == nil {
		a.metrics.SinkPrewarmOK()
	} else if !prewarmAborted(err) {
		a.metrics.SinkPrewarmFail()
	}
	sendErr(pw.done, err)
}

// settlePrewarm finishes one queued prewarm waiter and records its outcome.
func (a *outputArbiter) settlePrewarm(pw *prewarmWaiter, err error) {
	if pw == nil || pw.cancelled.Load() || pw.ctx.Err() != nil {
		return
	}
	if err == nil {
		a.metrics.SinkPrewarmOK()
	} else if !prewarmAborted(err) {
		a.metrics.SinkPrewarmFail()
	}
	sendErr(pw.done, err)
}

func (a *outputArbiter) settlePrewarms(err error) {
	if len(a.prewarms) == 0 {
		return
	}
	for _, pw := range a.prewarms {
		a.settlePrewarm(pw, err)
	}
	for i := range a.prewarms {
		a.prewarms[i] = nil
	}
	a.prewarms = nil
}

func (a *outputArbiter) failAllWaiters(err error) {
	for _, w := range a.waiters {
		sendReply(w.done, arbReply{err: err})
	}
	a.waiters = nil
	a.settlePrewarms(err)
}

func (a *outputArbiter) handleOpenFailure(err error, dur time.Duration) {
	a.metrics.SinkOpenFail()
	a.failures++
	wait := a.backoff(a.failures)
	a.nextTry = a.now().Add(wait)
	a.lastErr = fmt.Errorf("dispatch: open sink %q: %w", a.module, err)
	a.logger.Warn("sink open failed",
		slog.String("module", a.module),
		slog.Int("failures", a.failures),
		slog.Duration("retry_in", wait),
		slog.Float64("duration_ms", durationMillis(dur)),
		slog.String("err", err.Error()))
	a.failAllWaiters(a.lastErr)
}

// handlePrewarmOnlyOpenFailure handles an Open failure/timeout for an attempt
// that had no live lease waiter. It counts the failed open and prewarm, logs
// a WARN and fails pending prewarm waiters, but deliberately leaves the lazy
// open backoff state (failures/nextTry/lastErr) untouched so the next SPEAK
// starts its own Open immediately.
func (a *outputArbiter) handlePrewarmOnlyOpenFailure(err error, dur time.Duration) {
	wrapped := fmt.Errorf("dispatch: open sink %q: %w", a.module, err)
	if prewarmAborted(err) {
		// Shutdown/cancellation aborted the attempt; it is not a device/open
		// failure, so do not raise sink_opens_fail_total or a WARN.
		a.logger.Info("sink open stopped during shutdown",
			slog.String("module", a.module),
			slog.Float64("duration_ms", durationMillis(dur)),
			slog.String("err", err.Error()))
		a.settlePrewarms(wrapped)
		return
	}
	a.metrics.SinkOpenFail()
	a.logger.Warn("sink open failed",
		slog.String("module", a.module),
		slog.Float64("duration_ms", durationMillis(dur)),
		slog.Bool("prewarm_only", true),
		slog.String("err", err.Error()))
	a.settlePrewarms(wrapped)
}

func durationMillis(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func (a *outputArbiter) finishOpen(att *sinkOpenAttempt, err error) {
	if att == nil {
		return
	}
	a.opening = nil
	if a.openTimer != nil {
		stopTimer(a.openTimer)
		a.openTimer = nil
	}
	dur := time.Since(att.startedAt)
	a.metrics.ObserveSinkOpen(dur)
	if err != nil {
		// Open has returned and no other call can be live on this instance.
		// Queue the discard Close on the executor (not a detached goroutine)
		// so a backend that allocated a device or client before failing is
		// closed, and a hanging Close is contained by the executor's wedge
		// timer instead of leaking untracked. Only close instances owned by
		// the sink factory path; a nil-factory configed instance is reused by
		// the next Open attempt.
		if att.plugin != nil && att.owned {
			a.enqueueDiscardClose(att.plugin)
		}
		if a.closing || (att.prewarmOnly && !a.hasLiveWaiters()) {
			// A prewarm-only (or shutdown) failure must not poison the lazy
			// first-open path with backoff state.
			a.handlePrewarmOnlyOpenFailure(err, dur)
			return
		}
		a.handleOpenFailure(err, dur)
		return
	}
	a.metrics.SinkOpenOK()
	a.failures = 0
	a.nextTry = time.Time{}
	a.lastErr = nil
	a.handle = att.plugin
	a.eventCh = nil
	a.unknownEventLog = false
	if es, ok := att.plugin.(apisink.EventSource); ok {
		if ch := es.Events(); ch != nil {
			a.eventCh = ch
		}
	}
	a.format = att.pcm
	a.streamConfigurable = att.plugin.SupportsStreamConfigurable()
	a.prewarmedUnused = att.prewarmOnly
	a.achieved = att.plugin.Info().Achieved
	a.lastUnderruns = 0
	a.startHealthTickerLocked()
	sc := a.streamConfigurable
	achieved := a.achieved
	a.logger.Info("sink opened",
		slog.String("module", a.module),
		slog.Int("requested_rate", att.openCfg.Format.SampleRate),
		slog.Int("rate", achieved.SampleRate),
		slog.Int("period_frames", achieved.PeriodFrames),
		slog.Int("buffer_frames", achieved.BufferFrames),
		slog.Int("channels", achieved.Channels),
		slog.Bool("stream_configurable", sc),
		slog.Bool("backend_resample", achieved.BackendResample),
		slog.Float64("duration_ms", durationMillis(dur)),
	)
	if achieved.SampleRate != 0 && achieved.SampleRate != att.openCfg.Format.SampleRate {
		a.logger.Warn("sink achieved rate differs from requested; backend or sink resampling",
			slog.String("module", a.module),
			slog.Int("requested_rate", att.openCfg.Format.SampleRate),
			slog.Int("achieved_rate", achieved.SampleRate),
			slog.Bool("backend_resample", achieved.BackendResample),
		)
	}
	for _, pw := range a.prewarms {
		if pw.cancelled.Load() || pw.ctx.Err() != nil {
			continue
		}
		if !formatCompatible(a.format, a.streamConfigurable, pw.format) {
			a.settlePrewarm(pw, formatMismatchError(a.module, a.format, a.streamConfigurable, pw.format))
			continue
		}
		a.settlePrewarm(pw, nil)
	}
	a.prewarms = nil
}

func (a *outputArbiter) handleOpenTimeout() {
	att := a.opening
	if att == nil {
		if a.openTimer != nil {
			stopTimer(a.openTimer)
			a.openTimer = nil
		}
		return
	}
	a.opening = nil
	if a.openTimer != nil {
		stopTimer(a.openTimer)
		a.openTimer = nil
	}
	// Observe the timed-out attempt once; a late completion is not observed.
	a.metrics.ObserveSinkOpen(a.openTimeout)
	a.lateOpens++
	a.lateAt = a.now()
	timeoutErr := fmt.Errorf("open timed out after %s: %w", a.openTimeout, context.DeadlineExceeded)
	if a.closing || (att.prewarmOnly && !a.hasLiveWaiters()) {
		a.handlePrewarmOnlyOpenFailure(timeoutErr, a.openTimeout)
	} else {
		a.handleOpenFailure(timeoutErr, a.openTimeout)
	}
	go func(att *sinkOpenAttempt) {
		err := <-att.resultCh
		res := lateOpenResult{attempt: att, err: err}
		select {
		case a.lateCh <- res:
		case <-a.done:
			// The arbiter has already exited, so there is no control loop
			// left to supervise a Close. Close the owned plugin inline from
			// this goroutine (no additional untracked helper goroutine) and
			// leave the reused nil-factory configed instance open.
			if att.plugin != nil && att.owned {
				closeQuietly(a.logger, a.module, att.plugin)
			}
		}
	}(att)
}

func (a *outputArbiter) handleLateOpen(res lateOpenResult) {
	if a.lateOpens > 0 {
		a.lateOpens--
	}
	if res.attempt == nil || res.attempt.plugin == nil {
		return
	}
	plugin := res.attempt.plugin
	if res.err != nil {
		// The late Open failed after abandonment (or timed out and then
		// returned an error): close the failed instance via the executor so
		// the bound is supervised and a hung Close is contained. A reused
		// nil-factory configed instance is left open for the next attempt.
		if res.attempt.owned {
			a.enqueueDiscardClose(plugin)
		}
		return
	}
	// A late Open succeeded after the attempt was abandoned: a factory-owned
	// instance is not tracked by the arbiter state, so queue a close to
	// release backend resources (executor-supervised). A reused nil-factory
	// configed instance is left open: it may be the arbiter's live handle
	// after a retry succeeded (or the only instance future Opens reuse).
	if res.attempt.owned {
		a.enqueueDiscardClose(plugin)
	}
}

// enqueueDiscardClose queues a Close for a sink instance that is not (or no
// longer) the arbiter's active handle. Running it on the single executor keeps
// Close ordered against all other device calls and puts a hung Close under the
// existing wedge-timer/stuck-op containment (no untracked goroutine leak).
func (a *outputArbiter) enqueueDiscardClose(plugin apisink.Plugin) {
	if plugin == nil {
		return
	}
	op := a.allocDeviceOp()
	op.kind = execClose
	op.handle = plugin
	op.ctx = context.Background()
	op.onClose = func(err error) {
		if err != nil {
			a.logger.Debug("discarded sink close", slog.String("module", a.module), slog.String("err", err.Error()))
		}
	}
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) handleCloseDeadline() {
	if a.closeTimer != nil {
		a.closeTimer = nil
	}
}

func (a *outputArbiter) scheduleHandleClose() {
	if a.handle == nil {
		return
	}
	// Flush the final optional device-health delta before detaching the handle
	// so shutdown/close snapshots include the last sampled underruns.
	a.sampleUnderrunsLocked()
	prevUnderruns := a.lastUnderruns
	var diag apisink.Diagnostics
	if d, ok := a.handle.(apisink.Diagnostics); ok {
		diag = d
	}
	a.stopHealthTickerLocked()
	a.lastUnderruns = 0
	h := a.handle
	a.handle = nil
	a.eventCh = nil
	a.unknownEventLog = false
	a.format = apitypes.PCMFormat{}
	a.streamConfigurable = false
	a.prewarmedUnused = false
	a.broken = false
	a.brokenCause = nil
	a.handleClosing = true
	a.closeDeadline = a.now().Add(sinkCloseWait)
	a.closeGen++
	gen := a.closeGen
	if a.closeTimer != nil {
		stopTimer(a.closeTimer)
	}
	a.closeTimer = time.NewTimer(a.closeDeadline.Sub(a.now()))
	module := a.module
	op := a.allocDeviceOp()
	op.kind = execClose
	op.handle = h
	op.ctx = context.Background()
	op.onClose = func(err error) {
		// Some sinks (notably JACK's monitor) drain their final device
		// xrun counter inside Close; sample once after Close so the final
		// shutdown/close delta is not lost from sink_underruns_total.
		if diag != nil {
			if cur := diag.Underruns(); cur > prevUnderruns {
				a.metrics.SinkUnderrunsAddFor(a.module, a.kind, cur-prevUnderruns)
			}
		}
		if a.closeGen == gen {
			a.handleClosing = false
			if a.closeTimer != nil {
				stopTimer(a.closeTimer)
				a.closeTimer = nil
			}
		}
		if err != nil {
			a.closeErrors = append(a.closeErrors, fmt.Errorf("dispatch: close sink %q: %w", module, err))
			a.logger.Error("dispatch: sink close", slog.String("module", module), slog.String("err", err.Error()))
		}
	}
	a.opQueue = append(a.opQueue, op)
}

// shouldDropPrewarmFor reports whether the current handle is an unused
// prewarmed handle whose channel count or sample encoding cannot serve req.
// A mismatching rate on a non-stream-configurable handle keeps its existing
// format-mismatch error (explicit PrewarmSink semantics).
func (a *outputArbiter) shouldDropPrewarmFor(req apitypes.PCMFormat) bool {
	if !a.prewarmedUnused || a.handle == nil {
		return false
	}
	return a.format.Channels != req.Channels || a.format.SampleFormat != req.SampleFormat
}

// dropPrewarmedHandleLocked discards an unused prewarmed handle so the next
// live request opens lazily at its own format.
func (a *outputArbiter) dropPrewarmedHandleLocked() {
	if a.handle == nil || !a.prewarmedUnused {
		return
	}
	a.logger.Info("dispatch: discarding prewarmed sink handle incompatible with request format",
		slog.String("module", a.module),
		slog.String("opened_format", a.format.String()),
		slog.Bool("stream_configurable", a.streamConfigurable))
	a.scheduleHandleClose()
}

func (a *outputArbiter) markHandleBrokenLocked(cause error) {
	if a.broken {
		return
	}
	a.broken = true
	a.brokenCause = cause
	errStr := ""
	if cause != nil {
		errStr = cause.Error()
	}
	a.logger.Warn("sink failed; will reopen on next use",
		slog.String("module", a.module), slog.String("err", errStr))
}

func (a *outputArbiter) startHealthTickerLocked() {
	if a.healthTicker != nil {
		return
	}
	// Only sinks implementing the optional Diagnostics extension need the
	// periodic underrun poll; keeping the ticker nil for all other sinks
	// removes an always-live channel/timer from the control select loop and a
	// per-second wakeup.
	if _, ok := a.handle.(apisink.Diagnostics); !ok {
		return
	}
	a.healthTicker = time.NewTicker(underrunPollInterval)
}

func (a *outputArbiter) stopHealthTickerLocked() {
	if a.healthTicker != nil {
		a.healthTicker.Stop()
		a.healthTicker = nil
	}
}

// sampleUnderrunsLocked polls the active handle's optional Diagnostics
// interface off the hot Write path and records only positive deltas against
// the per-handle baseline. lastUnderruns is reset on every new handle.
func (a *outputArbiter) sampleUnderrunsLocked() {
	if a.handle == nil {
		return
	}
	d, ok := a.handle.(apisink.Diagnostics)
	if !ok {
		return
	}
	cur := d.Underruns()
	if cur > a.lastUnderruns {
		a.metrics.SinkUnderrunsAddFor(a.module, a.kind, cur-a.lastUnderruns)
	}
	a.lastUnderruns = cur
}

func (a *outputArbiter) finalizeClose() {
	if a.closed {
		return
	}
	a.sampleUnderrunsLocked()
	a.stopHealthTickerLocked()
	a.lastUnderruns = 0
	if a.openTimer != nil {
		stopTimer(a.openTimer)
		a.openTimer = nil
	}
	if a.closeTimer != nil {
		stopTimer(a.closeTimer)
		a.closeTimer = nil
	}
	if a.wedgeTimer != nil {
		stopTimer(a.wedgeTimer)
		a.wedgeTimer = nil
	}
	a.closed = true
	close(a.execCh)
	select {
	case <-a.execDone:
	case <-time.After(a.teardownBudget):
		a.logger.Error("dispatch: sink executor did not exit during close", slog.String("module", a.module))
	}
	err := errors.Join(a.closeErrors...)
	a.closeErrors = nil
	for _, ch := range a.closeWaiters {
		sendReply(ch, arbReply{err: err})
	}
	a.closeWaiters = nil
	close(a.controlStop)
}

func formatCompatible(openFormat apitypes.PCMFormat, streamConfigurable bool, req apitypes.PCMFormat) bool {
	return openFormat.Channels == req.Channels &&
		openFormat.SampleFormat == req.SampleFormat &&
		(openFormat.SampleRate == req.SampleRate || streamConfigurable)
}

func formatMismatchError(module string, openFormat apitypes.PCMFormat, streamConfigurable bool, req apitypes.PCMFormat) error {
	return fmt.Errorf("%w: %q opened as %+v, requested %+v (stream_configurable=%t)",
		errFormatMismatchInternal, module, openFormat, req, streamConfigurable)
}

func effectiveLane(p itypes.Priority, admittedAt, now time.Time, agingStep time.Duration) int {
	lane := int(p) - 1
	// Out-of-range priorities (including the zero value) map to the lowest
	// lane, matching laneIndex: an invalid priority must never outrank
	// IMPORTANT.
	if lane < 0 || lane >= laneCount {
		lane = laneCount - 1
	}
	if agingStep > 0 {
		residence := now.Sub(admittedAt)
		if residence > 0 {
			lane -= int(residence / agingStep)
			if lane < 0 {
				lane = 0
			}
		}
	}
	return lane
}

func closeQuietly(logger *slog.Logger, module string, s apisink.Plugin) {
	if s == nil {
		return
	}
	defer safego.Recover(logger, "dispatch.sink_close", nil)
	if err := s.Close(); err != nil && logger != nil {
		logger.Debug("discarded sink close", slog.String("module", module), slog.String("err", err.Error()))
	}
}
