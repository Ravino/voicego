package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
		select {
		case req := <-a.reqCh:
			a.handleRequest(req)
		case err := <-openCh:
			att := a.opening
			a.finishOpen(att, err)
		case res := <-a.lateCh:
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
	case arbReqWrite:
		a.handleWrite(req)
	case arbReqDrain:
		a.handleDrain(req)
	case arbReqCancel:
		a.handleCancel(req)
	case arbReqRelease:
		a.handleRelease(req)
	case arbReqClose:
		a.handleClose(req)
	case arbReqWaiters:
		sendReply(req.reply, arbReply{count: len(a.waiters)})
	}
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
			sendReply(w.done, arbReply{err: formatMismatchError(a.module, a.format, a.streamConfigurable, req.req.Format)})
			return
		}
		if a.active != nil && !a.active.terminalDone && !a.active.revoked &&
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
	if a.closed || a.closing {
		sendErr(pw.done, ErrShutdown)
		return
	}
	if a.stuck {
		sendErr(pw.done, ErrSinkStuck)
		return
	}
	if pw.ctx.Err() != nil {
		sendErr(pw.done, pw.ctx.Err())
		return
	}
	now := a.now()
	if a.handle != nil && !a.broken {
		if !formatCompatible(a.format, a.streamConfigurable, req.format) {
			sendErr(pw.done, formatMismatchError(a.module, a.format, a.streamConfigurable, req.format))
			return
		}
		sendErr(pw.done, nil)
		return
	}
	if a.handle == nil && a.opening == nil {
		if err := a.openBlockedError(now); err != nil {
			sendErr(pw.done, err)
			return
		}
	}
	pw.seq = a.nextSeq
	pw.admittedAt = now
	a.nextSeq++
	a.prewarms = append(a.prewarms, pw)
}

func (a *outputArbiter) handleWrite(req arbRequest) {
	l := req.lease
	if l == nil || l.released || l.revoked || l != a.active || l.terminalDone {
		sendReply(req.reply, arbReply{err: context.Canceled})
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
	op := &deviceOp{
		kind:   execWrite,
		handle: a.handle,
		ctx:    l.ctx,
		chunk:  req.chunk,
		lease:  l,
		reply:  req.reply,
	}
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) handleDrain(req arbRequest) {
	l := req.lease
	if l == nil || l.released || l.revoked || l != a.active || l.terminalDone {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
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
	op := &deviceOp{
		kind:   execDrain,
		handle: a.handle,
		ctx:    l.ctx,
		lease:  l,
		reply:  req.reply,
	}
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) handleCancel(req arbRequest) {
	l := req.lease
	if l == nil {
		sendReply(req.reply, arbReply{err: errLeaseInvalid})
		return
	}
	if l.cancelled || l.revoked {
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
	if a.handle == nil {
		sendReply(req.reply, arbReply{err: nil})
		return
	}
	ctx := req.ctx
	var cancel context.CancelFunc
	if ctx == nil {
		ctx, cancel = context.WithTimeout(context.Background(), residualCancelTimeout)
	}
	l.terminalDone = true
	op := &deviceOp{
		kind:      execCancel,
		handle:    a.handle,
		ctx:       ctx,
		lease:     l,
		reply:     req.reply,
		ctxCancel: cancel,
	}
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) handleRelease(req arbRequest) {
	l := req.lease
	if l == nil {
		return
	}
	l.released = true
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
	if len(a.prewarms) > 0 {
		for _, pw := range a.prewarms {
			sendErr(pw.done, ErrShutdown)
		}
		a.prewarms = nil
	}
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
	if a.curOp != nil && a.curOp.reply != nil {
		sendReply(a.curOp.reply, arbReply{err: ErrSinkStuck})
	}
	for _, op := range a.opQueue {
		if op.reply != nil {
			sendReply(op.reply, arbReply{err: ErrSinkStuck})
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
	}
	a.opQueue = nil
	for _, w := range a.waiters {
		sendReply(w.done, arbReply{err: ErrSinkStuck})
	}
	a.waiters = nil
	for _, pw := range a.prewarms {
		sendErr(pw.done, ErrSinkStuck)
	}
	a.prewarms = nil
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
		sendReply(op.reply, arbReply{err: err})
	case execDrain:
		if l := op.lease; l != nil {
			l.terminalDone = true
			if err != nil && !isCtxCancel(err) {
				a.markHandleBrokenLocked(err)
			}
		}
		sendReply(op.reply, arbReply{err: err})
	case execCancel:
		if l := op.lease; l != nil {
			l.terminalDone = true
			l.cancelled = true
			if op.internal {
				l.cancelQueued = false
				a.metrics.SinkResidualCancel()
			}
			if err != nil {
				a.markHandleBrokenLocked(err)
			}
		}
		sendReply(op.reply, arbReply{err: err})
	case execClose:
		if op.onClose != nil {
			op.onClose(err)
		}
	}
}

func isCtxCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (a *outputArbiter) pumpDeviceOps() {
	for a.curOp == nil && len(a.opQueue) > 0 {
		op := a.opQueue[0]
		a.opQueue = a.opQueue[1:]
		if op.lease != nil && !op.internal {
			terminalConflict := op.lease.terminalDone && op.kind != execCancel
			if op.lease.revoked || op.lease.released || terminalConflict {
				err := context.Canceled
				if !op.lease.revoked {
					err = errLeaseInvalid
				}
				sendReply(op.reply, arbReply{err: err})
				if op.ctxCancel != nil {
					op.ctxCancel()
				}
				continue
			}
			if (op.kind == execWrite || op.kind == execDrain) && op.ctx != nil && op.ctx.Err() != nil {
				sendReply(op.reply, arbReply{err: op.ctx.Err()})
				if op.ctxCancel != nil {
					op.ctxCancel()
				}
				continue
			}
		}
		if op.lease != nil && op.kind == execWrite {
			op.lease.writeAttempted = true
		}
		a.curOp = op
		done := make(chan error, 1)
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
		a.execCh <- execCmd{kind: op.kind, handle: op.handle, ctx: op.ctx, chunk: op.chunk, done: done}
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
	h := a.handle
	if h == nil {
		l.cancelled = true
		l.terminalDone = true
		l.cancelQueued = false
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), residualCancelTimeout)
	op := &deviceOp{
		kind:      execCancel,
		handle:    h,
		ctx:       ctx,
		lease:     l,
		internal:  true,
		ctxCancel: cancel,
	}
	a.opQueue = append(a.opQueue, op)
}

func (a *outputArbiter) rejectQueuedLeaseOps(l *sinkLease) {
	if len(a.opQueue) == 0 {
		return
	}
	kept := a.opQueue[:0]
	for _, op := range a.opQueue {
		if op.lease == l && !op.internal && (op.kind == execWrite || op.kind == execDrain) {
			if op.ctxCancel != nil {
				op.ctxCancel()
			}
			sendReply(op.reply, arbReply{err: context.Canceled})
			continue
		}
		kept = append(kept, op)
	}
	a.opQueue = kept
}

func (a *outputArbiter) initiatePreempt(l *sinkLease) {
	if l == nil || l.revoked || l.terminalDone || l.released {
		return
	}
	l.revoked = true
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

func (a *outputArbiter) hasWaitersOrPrewarms() bool { return len(a.waiters) > 0 || len(a.prewarms) > 0 }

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
		if !formatCompatible(a.format, a.streamConfigurable, w.req.Format) {
			sendReply(w.done, arbReply{err: formatMismatchError(a.module, a.format, a.streamConfigurable, w.req.Format)})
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
	w.granted = true
	ctx, cancel := context.WithCancel(w.ctx)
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
			a.handleOpenFailure(fmt.Errorf("dispatch: rebuild sink %q: %w", a.module, err))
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
		owned:    a.factory != nil,
		resultCh: make(chan error, 1),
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

func (a *outputArbiter) failAllWaiters(err error) {
	for _, w := range a.waiters {
		sendReply(w.done, arbReply{err: err})
	}
	a.waiters = nil
	for _, pw := range a.prewarms {
		sendErr(pw.done, err)
	}
	a.prewarms = nil
}

func (a *outputArbiter) handleOpenFailure(err error) {
	a.metrics.SinkOpenFail()
	a.failures++
	wait := a.backoff(a.failures)
	a.nextTry = a.now().Add(wait)
	a.lastErr = fmt.Errorf("dispatch: open sink %q: %w", a.module, err)
	a.logger.Warn("sink open failed",
		slog.String("module", a.module),
		slog.Int("failures", a.failures),
		slog.Duration("retry_in", wait),
		slog.String("err", err.Error()))
	a.failAllWaiters(a.lastErr)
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
		a.handleOpenFailure(err)
		return
	}
	a.metrics.SinkOpenOK()
	a.failures = 0
	a.nextTry = time.Time{}
	a.lastErr = nil
	a.handle = att.plugin
	a.format = att.pcm
	a.streamConfigurable = att.plugin.SupportsStreamConfigurable()
	a.achieved = att.plugin.Info().Achieved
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
			sendErr(pw.done, formatMismatchError(a.module, a.format, a.streamConfigurable, pw.format))
			continue
		}
		sendErr(pw.done, nil)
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
	a.lateOpens++
	a.lateAt = a.now()
	a.handleOpenFailure(fmt.Errorf("open timed out after %s: %w", a.openTimeout, context.DeadlineExceeded))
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
	a.opQueue = append(a.opQueue, &deviceOp{
		kind:   execClose,
		handle: plugin,
		ctx:    context.Background(),
		onClose: func(err error) {
			if err != nil {
				a.logger.Debug("discarded sink close", slog.String("module", a.module), slog.String("err", err.Error()))
			}
		},
	})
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
	h := a.handle
	a.handle = nil
	a.format = apitypes.PCMFormat{}
	a.streamConfigurable = false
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
	a.opQueue = append(a.opQueue, &deviceOp{
		kind:   execClose,
		handle: h,
		ctx:    context.Background(),
		onClose: func(err error) {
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
		},
	})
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

func (a *outputArbiter) finalizeClose() {
	if a.closed {
		return
	}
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
